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

	"github.com/slimslenderslacks/work/internal/daemon"
	"github.com/slimslenderslacks/work/internal/runner"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/task"
)

// harnessUsage is what `orch harness` and `orch harness -h` print.
const harnessUsage = `usage: orch harness ls [flags]            list the harness registry: entries, images, prewarm state and last check
       orch harness check [flags] <name>  create a throwaway sandbox from a harness, run acp-wrapper's preflights in it, report, remove it

The registry is the claude-acp and codex-acp built-ins plus the harnesses file
(see docs/proposals/agent-extensibility.md I.1). --acp-image, --acp-kit,
--extra-ca-certs and --sessions-root default to the running daemon's (from its
state snapshot), so both commands see what the daemon launches with.

Run "orch harness <subcommand> -h" for its flags.
`

// harnessSbxRun, when set, replaces the sbx commands of `orch harness`
// (tests).
var harnessSbxRun sbx.RunFunc

// runHarness implements `orch harness ls|check`. Returns the exit code.
func runHarness(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, harnessUsage)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	switch args[0] {
	case "ls", "list":
		return runHarnessLs(ctx, args[1:], stdout, stderr)
	case "check":
		return runHarnessCheck(ctx, args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, harnessUsage)
		return 0
	}
	fmt.Fprintf(stderr, "orch harness: unknown subcommand %q\n\n%s", args[0], harnessUsage)
	return 2
}

// harnessFlags are the flags of `orch harness ls` and `check`: the daemon
// flags the registry and the preflights depend on.
type harnessFlags struct {
	acpImage      string
	acpKit        string
	codexImage    string
	harnessesFile string
	extraCACerts  string
	mcpGatewayURL string
	sessionsRoot  string
	stateFile     string
	sbxPath       string
	asJSON        bool

	set map[string]bool
}

func defineHarnessFlags(fs *flag.FlagSet) *harnessFlags {
	o := &harnessFlags{}
	fs.StringVar(&o.acpImage, "acp-image", "", "the claude-acp harness's image, as orch daemon --acp-image (default: the running daemon's)")
	fs.StringVar(&o.acpKit, "acp-kit", "", "the kit of the claude-acp harness and of kit: inherit entries, as orch daemon --acp-kit (default: the running daemon's)")
	fs.StringVar(&o.codexImage, "codex-image", runner.DefaultCodexImage, "the codex-acp harness's image, as orch daemon --codex-image")
	fs.StringVar(&o.harnessesFile, "harnesses-file", "", "the harness registry file, as orch daemon --harnesses-file (default ~/.config/workingman/harnesses.yaml, honouring $XDG_CONFIG_HOME)")
	fs.StringVar(&o.extraCACerts, "extra-ca-certs", os.Getenv(sbx.ExtraCAEnv), "PEM bundle of extra CAs whose trust the check installs and verifies, as orch daemon --extra-ca-certs (default $WORKINGMAN_EXTRA_CA_CERTS, else the running daemon's)")
	fs.StringVar(&o.mcpGatewayURL, "mcp-gateway-url", os.Getenv("WORKINGMAN_MCP_GATEWAY_URL"), "the codemode gateway the okta-gateway check mints a sub-gateway on (default $WORKINGMAN_MCP_GATEWAY_URL); empty skips that check")
	fs.StringVar(&o.sessionsRoot, "sessions-root", "", "ACP sessions root (default ~/.workingman/sessions); last checks are stored in harness-checks beside it")
	fs.StringVar(&o.stateFile, "state-file", "", "daemon snapshot to take the defaults above from (default: <sessions-root>/../state/snapshot.json)")
	fs.StringVar(&o.sbxPath, "sbx", "", "the sbx binary (default: sbx on PATH)")
	fs.BoolVar(&o.asJSON, "json", false, "print JSON")
	return o
}

// parse parses args into o and records which flags were given.
func (o *harnessFlags) parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	o.set = map[string]bool{}
	fs.Visit(func(f *flag.Flag) { o.set[f.Name] = true })
	return nil
}

// runner builds the Runner the registry and the check come from. Flags not
// given default to the running daemon's, from its snapshot, when there is
// one.
func (o *harnessFlags) runner(stderr io.Writer) (*runner.Runner, error) {
	if path, err := resolveStateFile(o.stateFile, o.sessionsRoot); err == nil && path != "" {
		if snap, err := daemon.ReadSnapshot(path); err == nil && snap.Daemon != nil {
			d := snap.Daemon
			if !o.set["acp-image"] {
				o.acpImage = d.AcpImage.Image(task.HarnessDefault)
			}
			if !o.set["acp-kit"] {
				o.acpKit = d.AcpKit
			}
			if !o.set["extra-ca-certs"] && o.extraCACerts == "" {
				o.extraCACerts = d.ExtraCACerts
			}
			if !o.set["sessions-root"] {
				o.sessionsRoot = d.SessionsRoot
			}
		}
	}
	kit, warns := resolveAcpKit(o.acpKit, o.acpImage)
	for _, w := range warns {
		fmt.Fprintln(stderr, "orch harness: warning:", w)
	}
	path, err := harnessesFilePath(o.harnessesFile, os.Getenv)
	if err != nil {
		return nil, err
	}
	hf := runner.NewHarnessFile(path, func(event string, kv ...string) {
		if event == "harness_registry_loaded" {
			return
		}
		fmt.Fprintf(stderr, "orch harness: %s %s\n", event, strings.Join(kv, " "))
	})
	r := &runner.Runner{
		Kit:           kit,
		Image:         strings.TrimSpace(o.acpImage),
		CodexImage:    strings.TrimSpace(o.codexImage),
		HarnessFile:   hf,
		ExtraCACerts:  strings.TrimSpace(o.extraCACerts),
		MCPGatewayURL: strings.TrimSpace(o.mcpGatewayURL),
		SessionsRoot:  o.sessionsRoot,
		SbxPath:       o.sbxPath,
	}
	if harnessSbxRun != nil {
		r.SetSbxRun(harnessSbxRun)
	}
	return r, nil
}

// harnessListing is one row of `orch harness ls`.
type harnessListing struct {
	Name        string               `json:"name"`
	Agent       string               `json:"agent"`
	Image       string               `json:"image"`
	Kit         string               `json:"kit,omitempty"`
	Description string               `json:"description,omitempty"`
	Tools       []string             `json:"tools,omitempty"`
	Prewarm     string               `json:"prewarm"`
	LastCheck   *runner.HarnessCheck `json:"last_check,omitempty"`
	Error       string               `json:"error,omitempty"`
}

func runHarnessLs(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("orch harness ls", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o := defineHarnessFlags(fs)
	if err := o.parse(fs, args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "orch harness ls: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	r, err := o.runner(stderr)
	if err != nil {
		fmt.Fprintf(stderr, "orch harness ls: %v\n", err)
		return 1
	}
	templates, terr := r.TemplateList(ctx)
	if terr != nil {
		fmt.Fprintf(stderr, "orch harness ls: warning: prewarm state unknown: %v\n", terr)
	}
	var rows []harnessListing
	for _, name := range r.Registry().Names() {
		h, herr := r.Registry().Lookup(name)
		row := harnessListing{Name: name, Agent: h.Agent, Image: h.Template(), Kit: h.Kit, Description: h.Description, Tools: h.Tools}
		if row.Agent == "" {
			row.Agent = runner.AgentClaude
		}
		switch {
		case herr != nil:
			row.Image, row.Prewarm, row.Error = "", "-", herr.Error()
		case terr != nil:
			row.Prewarm = "unknown"
		default:
			row.Prewarm = runner.PrewarmStateOf(h, templates)
		}
		if c, ok, err := r.LastHarnessCheck(name); err != nil {
			fmt.Fprintf(stderr, "orch harness ls: warning: %v\n", err)
		} else if ok {
			row.LastCheck = &c
		}
		rows = append(rows, row)
	}
	if o.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rows); err != nil {
			return 1
		}
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tAGENT\tIMAGE\tKIT\tTOOLS\tPREWARM\tLAST CHECK")
	for _, row := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", row.Name, row.Agent, orDashStr(row.Image), orDashStr(row.Kit),
			orDashStr(strings.Join(row.Tools, ",")), row.Prewarm, lastCheckText(row.LastCheck, time.Now()))
	}
	_ = tw.Flush()
	for _, row := range rows {
		if row.Error != "" {
			fmt.Fprintf(stdout, "%s: %s\n", row.Name, row.Error)
		}
	}
	return 0
}

// lastCheckText is the LAST CHECK column: never, or ok / failed (with the
// failed checks) and how long ago.
func lastCheckText(c *runner.HarnessCheck, now time.Time) string {
	if c == nil {
		return "never"
	}
	ago := now.Sub(c.CheckedAt).Round(time.Minute)
	when := c.CheckedAt.Local().Format("2006-01-02 15:04")
	if ago >= 0 && ago < 48*time.Hour {
		when = ago.String() + " ago"
	}
	if c.OK {
		return "ok " + when
	}
	failed := c.Failed()
	if c.Cleanup != "" {
		failed = append(failed, "cleanup")
	}
	return "failed (" + strings.Join(failed, ",") + ") " + when
}

func orDashStr(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func runHarnessCheck(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("orch harness check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o := defineHarnessFlags(fs)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: orch harness check [flags] <name>")
		fs.PrintDefaults()
	}
	if err := o.parse(fs, args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	r, err := o.runner(stderr)
	if err != nil {
		fmt.Fprintf(stderr, "orch harness check: %v\n", err)
		return 1
	}
	name := fs.Arg(0)
	if !o.asJSON {
		if h, err := r.Registry().Lookup(name); err == nil {
			fmt.Fprintf(stdout, "checking harness %s (%s, %s) in a throwaway sandbox; the first check of an image pulls it…\n", h.Name, orDashStr(h.Agent), h.Template())
		}
	}
	c, err := r.CheckHarnessImage(ctx, name)
	if err != nil {
		fmt.Fprintf(stderr, "orch harness check: %v\n", err)
		return 2
	}
	if err := r.SaveHarnessCheck(c); err != nil {
		fmt.Fprintf(stderr, "orch harness check: warning: could not store the result: %v\n", err)
	}
	if o.asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(c)
	} else {
		writeHarnessCheck(stdout, c)
	}
	if !c.OK {
		return 1
	}
	return 0
}

// writeHarnessCheck prints a check's steps and its verdict.
func writeHarnessCheck(w io.Writer, c runner.HarnessCheck) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, s := range c.Steps {
		detail := s.Detail
		if detail == "" {
			detail = "-"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", s.Status, s.Name, detail)
	}
	_ = tw.Flush()
	if c.Cleanup != "" {
		fmt.Fprintf(w, "WARNING: the throwaway sandbox was not removed: %s\n", c.Cleanup)
	}
	verdict := "OK"
	if !c.OK {
		failed := c.Failed()
		if c.Cleanup != "" {
			failed = append(failed, "cleanup")
		}
		verdict = "FAILED (" + strings.Join(failed, ", ") + ")"
	}
	fmt.Fprintf(w, "harness %s: %s in %s\n", c.Harness, verdict, c.Took)
}
