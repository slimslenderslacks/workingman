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
// It is meant to run once, in the background, at daemon start
// (Runner.PrewarmImages); the steps are logged as a `sandbox lifecycle:`
// trace of kind prewarm (template_check, prewarm_create, prewarm_remove).
// Failures are only logged: a launch that needs the image pulls it then, as
// before.
func (r *Runner) PrewarmImage(ctx context.Context) (string, error) {
	img := strings.TrimSpace(r.Image)
	if img == "" {
		return "", nil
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
	out, cerr := run(ctx, bin, "create", "claude", "--name", name, "-t", img, "--pull", "missing", dir)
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

// PrewarmImages runs PrewarmImage in the background when Runner.Prewarm is
// set; the daemon calls it once at start.
func (r *Runner) PrewarmImages(ctx context.Context) {
	if !r.Prewarm || strings.TrimSpace(r.Image) == "" {
		return
	}
	go func() { _, _ = r.PrewarmImage(ctx) }()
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
