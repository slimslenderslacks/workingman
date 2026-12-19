package conciergetui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// UnsummonTimeout bounds the un-summon made as the chat exits.
const UnsummonTimeout = 10 * time.Second

// Options are [Run]'s terminal. A nil field is the process's own.
type Options struct {
	Input  io.Reader
	Output io.Writer
	// Stderr gets what is reported once the screen is given back: terminal
	// report warnings and an un-summon that failed.
	Stderr io.Writer
	// NoAltScreen draws inline instead of on the alternate screen.
	NoAltScreen bool
	// Placement is where the concierge's sandboxes open their terminals,
	// sent with the summon; ctrl+t flips it in the chat. PlacementDefault
	// is the terminal's own default (a panel in Rex, a tab elsewhere).
	Placement terminal.Placement
}

// Run is `orch concierge` once a daemon has been found: it reports the
// terminal to the daemon, summons the concierge, runs the chat until the
// user quits or ctx is done (SIGINT, SIGTERM), and then always un-summons
// the concierge — once the summon has been sent, unless the daemon refused
// it. It returns the failure the chat quit on (the summon or the attach), or
// nil.
func Run(ctx context.Context, c Client, o Options) error {
	stderr := o.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()

	m := New(rctx, c)
	m.placement = o.Placement
	opts := []tea.ProgramOption{tea.WithContext(rctx)}
	if o.Input != nil {
		opts = append(opts, tea.WithInput(o.Input))
	}
	if o.Output != nil {
		opts = append(opts, tea.WithOutput(o.Output))
	}
	if !o.NoAltScreen {
		opts = append(opts, tea.WithAltScreen())
	}
	p := tea.NewProgram(m, opts...)

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		warns     []string
		summonErr error
	)
	warn := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		msg := "reporting this terminal to the daemon: " + api.Message(err)
		for _, w := range warns {
			if w == msg {
				return
			}
		}
		warns = append(warns, msg)
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		if err := c.AttachTerminal(rctx, warn); err != nil {
			warn(err)
		}
	}()
	go func() {
		defer wg.Done()
		sid, existing, err := c.Summon(rctx, o.Placement)
		summonErr = err
		p.Send(summonedMsg{sid: sid, existing: existing, err: err})
	}()

	_, runErr := p.Run()
	m.closeRelay()
	cancel()
	// The summon may still have reached the daemon when it was cut short,
	// so it is waited for and un-summoned unless the daemon refused it.
	wg.Wait()
	for _, w := range warns {
		fmt.Fprintln(stderr, "orch concierge: warning:", w)
	}
	var refused *api.StatusError
	if !errors.As(summonErr, &refused) {
		uctx, ucancel := context.WithTimeout(context.WithoutCancel(ctx), UnsummonTimeout)
		defer ucancel()
		if err := c.Unsummon(uctx); err != nil {
			fmt.Fprintf(stderr, "orch concierge: un-summoning the concierge: %s\n", api.Message(err))
		}
	}

	if err := m.Err(); err != nil {
		return err
	}
	if runErr != nil && !errors.Is(runErr, tea.ErrInterrupted) && (!errors.Is(runErr, tea.ErrProgramKilled) || errors.Is(runErr, tea.ErrProgramPanic)) {
		return runErr
	}
	return nil
}
