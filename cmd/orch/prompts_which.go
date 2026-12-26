package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/prompts"
)

// promptsWhichTimeout bounds the call to the daemon's API.
const promptsWhichTimeout = 5 * time.Second

func runPromptsWhich(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fset := flag.NewFlagSet("orch prompts which", flag.ContinueOnError)
	fset.SetOutput(stderr)
	fset.Usage = func() {
		fmt.Fprint(stderr, `usage: orch prompts which [flags] [name]

Shows the layer and template version each template (or the named one)
resolves to. It asks the running daemon (GET /api/v1/prompts), so the answer
is what the daemon launches with; when no daemon answers, or with --offline or
--prompts-dir, it resolves offline from the flags and env as orch daemon would.

flags:
`)
		fset.PrintDefaults()
	}
	dirs := definePromptsDirs(fset)
	offline := fset.Bool("offline", false, "resolve from the flags and env, without asking the daemon (implied by --prompts-dir)")
	apiListen := fset.String("api-listen", "", "the daemon API's socket path or loopback host:port (default: ~/.workingman/api.sock if it exists, else the address in ~/.workingman/api.json, else 127.0.0.1:7078)")
	sessionsRoot := fset.String("sessions-root", "", "ACP sessions root, beside which the API token and socket live (default ~/.workingman/sessions)")
	asJSON := fset.Bool("json", false, "print the resolution as JSON")
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return 2
	}
	if len(pos) > 1 {
		fmt.Fprintf(stderr, "orch prompts which: unexpected argument %q\n", pos[1])
		return 2
	}

	var res prompts.Resolution
	from := ""
	if !*offline && len(*dirs) == 0 {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		addr, derr := daemonPromptResolution(ctx, *apiListen, *sessionsRoot, &res)
		if derr == nil {
			from = "the daemon at " + addr
		} else {
			fmt.Fprintf(stderr, "orch prompts which: no answer from the daemon (%v); resolving offline\n", derr)
		}
	}
	if from == "" {
		resolved, err := promptsDirs(*dirs, getenv, isDir)
		if err != nil {
			fmt.Fprintf(stderr, "orch prompts which: %v\n", err)
			return 2
		}
		store, err := prompts.NewStoreWithOptions(prompts.Options{Logf: func(string, ...any) {}}, promptLayers(resolved)...)
		if err != nil {
			fmt.Fprintf(stderr, "orch prompts which: %v\n", err)
			return 1
		}
		res = store.Resolve()
		from = "offline (flags and env)"
	}

	if len(pos) == 1 {
		name := templateFile(pos[0])
		var keep []prompts.TemplateResolution
		for _, t := range res.Templates {
			if t.Template == name {
				keep = append(keep, t)
			}
		}
		if len(keep) == 0 {
			fmt.Fprintf(stderr, "orch prompts which: no template %s in the prompt set\n", name)
			return 1
		}
		res.Templates = keep
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			return 1
		}
		return 0
	}
	writeResolution(stdout, res, from)
	return 0
}

// daemonPromptResolution reads GET /prompts from the daemon's API into res,
// and returns the address it asked.
func daemonPromptResolution(ctx context.Context, listen, sessionsRoot string, res *prompts.Resolution) (string, error) {
	dir, err := workingmanDirFor(sessionsRoot)
	if err != nil {
		return "", err
	}
	tok, err := api.ReadToken(api.TokenPath(dir))
	if err != nil {
		return "", fmt.Errorf("no API token: %w", err)
	}
	addr := listen
	if addr == "" {
		addr = api.ResolveAddr(dir)
	}
	ctx, cancel := context.WithTimeout(ctx, promptsWhichTimeout)
	defer cancel()
	c := &api.Client{Addr: addr, Token: tok}
	if err := c.Get(ctx, api.Prefix+"/prompts", res); err != nil {
		return addr, fmt.Errorf("the API at %s: %w", addr, err)
	}
	return addr, nil
}

// writeResolution prints res as a table under its layers.
func writeResolution(w io.Writer, res prompts.Resolution, from string) {
	fmt.Fprintf(w, "from: %s\n", from)
	fmt.Fprintf(w, "layers (highest first): %s\n", strings.Join(res.Layers, ", "))
	if res.Strict {
		fmt.Fprintln(w, "strict: launches fail while the prompt set is invalid")
	}
	if res.Error != "" {
		fmt.Fprintf(w, "warning: the newest prompt files do not build, so these are the last good set's: %s\n", res.Error)
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TEMPLATE\tLAYER\tVERSION\tSHADOWS")
	for _, t := range res.Templates {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.Template, t.Layer, orDash(prompts.ShortVersion(t.Version)), orDash(strings.Join(t.Shadowed, ",")))
	}
	_ = tw.Flush()
}
