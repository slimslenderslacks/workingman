package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"
)

// Every sandbox is created with `sbx create -t <Image> --pull missing`, so
// the first create after a new image tag (or a wiped sbx image store, e.g.
// after an sbx upgrade) pulls the image inside the launch: minutes instead of
// seconds, while the user watches a tab say "Creating sandbox…". PrewarmImage
// moves that pull to orch's startup, in the background: when `sbx template
// ls` does not list the image, a throwaway sandbox is created from it (which
// pulls it into sbx's store) and removed again.

// prewarmTimeout bounds one prewarm, pull included.
const prewarmTimeout = 20 * time.Minute

// prewarmSandboxPrefix starts the throwaway sandbox's name.
const prewarmSandboxPrefix = "orch-prewarm-"

// PrewarmImage makes sure sbx holds the image sandboxes are created from
// (Runner.Image) before the first launch needs it, and reports what it did:
// "cached", "pulled", "" when there is no image or the check could not run.
// Failures are only logged: a launch that needs the image pulls it then, as
// before. See prewarmImage.
func (r *Runner) PrewarmImage(ctx context.Context) (string, error) {
	return r.prewarmImage(ctx, r.Image, AgentClaude)
}

// prewarmImage pulls img into sbx's store unless `sbx template ls` lists it,
// with a throwaway `sbx create <agent>` that is removed again, and reports
// "cached", "pulled", or "" when img is empty or the check could not run.
// The steps are logged as a `sandbox lifecycle:` trace of kind prewarm
// (template_check, prewarm_create, prewarm_remove).
func (r *Runner) prewarmImage(ctx context.Context, img, agent string) (string, error) {
	img = strings.TrimSpace(img)
	if img == "" {
		return "", nil
	}
	if agent == "" {
		agent = AgentClaude
	}
	ctx, cancel := context.WithTimeout(ctx, prewarmTimeout)
	defer cancel()
	name := prewarmSandboxName(img)
	ctx, tr := r.lifecycleTrace(ctx, "prewarm", name)
	var err error
	defer func() { tr.End(err) }()
	run, bin := r.tracedSbxRun(ctx), r.sbxBin()

	span := tr.Begin("template_check")
	out, lerr := run(ctx, bin, "template", "ls")
	span.End(lerr)
	if lerr != nil {
		// sbx itself is not answering; a create would fail the same way.
		err = fmt.Errorf("sbx template ls: %w: %s", lerr, strings.TrimSpace(string(out)))
		r.audit("image_prewarm_failed", "image", img, "error", err.Error())
		return "", err
	}
	if templateListed(string(out), img) {
		r.audit("image_prewarm", "image", img, "result", "cached")
		return "cached", nil
	}

	dir, derr := os.MkdirTemp("", "orch-prewarm-")
	if derr != nil {
		err = derr
		return "", err
	}
	defer os.RemoveAll(dir)
	// A throwaway left by an interrupted earlier prewarm would make create fail.
	_, _ = run(ctx, bin, "rm", "--force", name)
	start := time.Now()
	span = tr.Begin("prewarm_create")
	out, cerr := run(ctx, bin, "create", agent, "--name", name, "-t", img, "--pull", "missing", dir)
	span.End(cerr)
	span = tr.Begin("prewarm_remove")
	rout, rerr := run(context.WithoutCancel(ctx), bin, "rm", "--force", name)
	span.End(rerr)
	if cerr != nil {
		err = fmt.Errorf("sbx create %s -t %s: %w: %s", name, img, cerr, strings.TrimSpace(string(out)))
		r.audit("image_prewarm_failed", "image", img, "error", err.Error())
		return "", err
	}
	if rerr != nil {
		r.audit("image_prewarm_cleanup_failed", "image", img, "sandbox", name, "error", strings.TrimSpace(rerr.Error()+": "+string(rout)))
	}
	r.audit("image_prewarm", "image", img, "result", "pulled", "took", time.Since(start).Round(time.Second).String())
	return "pulled", nil
}

// PrewarmImages, when Runner.Prewarm is set, prewarms every registry image
// (prewarmTargets) in the background, one at a time so the pulls do not
// compete for bandwidth and sbx's lock; the daemon calls it once at start.
// See docs/proposals/agent-extensibility.md I.4.
func (r *Runner) PrewarmImages(ctx context.Context) {
	if !r.Prewarm {
		return
	}
	targets := prewarmTargets(r.Registry().Harnesses())
	if len(targets) == 0 {
		return
	}
	go func() {
		for _, h := range targets {
			if ctx.Err() != nil {
				return
			}
			_, _ = r.prewarmImage(ctx, h.Image, h.sbxAgent())
		}
	}()
}

// prewarmTargets are the harnesses whose images PrewarmImages pulls, in
// registry order: those with an image and prewarm on, each image once.
func prewarmTargets(hs []Harness) []Harness {
	var out []Harness
	seen := map[string]bool{}
	for _, h := range hs {
		img := strings.TrimSpace(h.Image)
		if img == "" || !h.Prewarm || seen[img] {
			continue
		}
		seen[img] = true
		out = append(out, h)
	}
	return out
}

// PrewarmState is what `orch harness ls` shows for a harness's image:
// PrewarmOff for an entry with prewarm: false, PrewarmCached when `sbx
// template ls` lists the image, PrewarmMissing when it does not (the next
// prewarm, or the first launch, pulls it), PrewarmNoImage for a harness on
// the stock template.
const (
	PrewarmOff     = "off"
	PrewarmCached  = "cached"
	PrewarmMissing = "missing"
	PrewarmNoImage = "no image"
)

// TemplateList returns `sbx template ls` output, for PrewarmStateOf.
func (r *Runner) TemplateList(ctx context.Context) (string, error) {
	out, err := r.sbxRunner()(ctx, r.sbxBin(), "template", "ls")
	if err != nil {
		return "", fmt.Errorf("sbx template ls: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// PrewarmStateOf is h's PrewarmState given `sbx template ls` output.
func PrewarmStateOf(h Harness, templates string) string {
	img := strings.TrimSpace(h.Image)
	switch {
	case img == "":
		return PrewarmNoImage
	case templateListed(templates, img):
		return PrewarmCached
	case !h.Prewarm:
		return PrewarmOff
	}
	return PrewarmMissing
}

// prewarmSandboxName is the throwaway sandbox's name for img: stable, so a
// leftover is found and removed, and distinct per image.
func prewarmSandboxName(img string) string {
	sum := sha256.Sum256([]byte(img))
	return prewarmSandboxPrefix + hex.EncodeToString(sum[:4])
}

// templateListed reports whether `sbx template ls` output lists img: the
// whole reference on a line, or its repository and tag as two columns of one
// line (a docker-images-style table). A Docker Hub image matches with or
// without its docker.io/ (and library/) prefix; a reference without a tag is
// :latest.
func templateListed(out, img string) bool {
	repo, tag := splitImageRef(img)
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		for i, f := range fields {
			r, t := splitImageRef(f)
			if r != repo {
				continue
			}
			if t == tag && strings.Contains(f, ":") {
				return true
			}
			if i+1 < len(fields) && fields[i+1] == tag {
				return true
			}
		}
	}
	return false
}

// splitImageRef splits an image reference into its normalized repository
// and its tag (latest when none). A digest is dropped.
func splitImageRef(ref string) (repo, tag string) {
	ref, _, _ = strings.Cut(strings.TrimSpace(ref), "@")
	repo, tag = ref, "latest"
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		repo, tag = ref[:i], ref[i+1:]
	}
	repo = strings.TrimPrefix(repo, "docker.io/")
	repo = strings.TrimPrefix(repo, "index.docker.io/")
	repo = strings.TrimPrefix(repo, "library/")
	return repo, tag
}
