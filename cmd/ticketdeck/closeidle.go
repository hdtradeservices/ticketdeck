package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/hdtradeservices/ticketdeck/internal/account"
	"github.com/hdtradeservices/ticketdeck/internal/fleet"
	"github.com/hdtradeservices/ticketdeck/internal/herd"
	"github.com/hdtradeservices/ticketdeck/internal/ledger"
	"github.com/hdtradeservices/ticketdeck/internal/memuse"
	"github.com/hdtradeservices/ticketdeck/internal/session"
)

// closeIdleUsage is `ticketdeck close-idle -h`.
const closeIdleUsage = `usage: ticketdeck close-idle [--idle 2h] [--your-turn] [--yes]

Lists the live sessions that have sat idle at least --idle, biggest first, with
the memory each would free. With --yes it closes them. A closed session's
conversation stays on disk: ⏎ on its row in the deck resumes it.

A session never qualifies while it is working, waiting on a prompt, out of
usage, or has subagents or background tasks still running. "Your turn" sessions
(a finished reply nobody has read yet) are left alone unless --your-turn.
`

// runCloseIdle implements `ticketdeck close-idle`.
func runCloseIdle(w io.Writer, args []string) error {
	fs := flag.NewFlagSet("close-idle", flag.ContinueOnError)
	fs.SetOutput(w)
	fs.Usage = func() { fmt.Fprint(w, closeIdleUsage) }
	idle := fs.Duration("idle", 2*time.Hour, "how long a session must have been idle")
	yourTurn := fs.Bool("your-turn", false, "also close finished sessions nobody has read yet")
	yes := fs.Bool("yes", false, "close them; without it, only list them")
	if err := fs.Parse(args); err != nil {
		return err
	}

	now := time.Now()
	led := ledger.Load()
	var keys []string
	for _, e := range led {
		if (e.Kind == ledger.Ticket || e.Kind == ledger.Project) && e.Key != "" && !e.Forgotten {
			keys = append(keys, e.Key)
		}
	}
	snap := fleet.Poll(fleet.Input{
		Accounts: account.All(), Home: account.Current(), Keys: keys, Ledger: led,
		Herdr: herd.Available(), Peers: true, Now: now,
	})
	pick := idleToClose(snap.Sessions, *idle, *yourTurn, now)
	if len(pick) == 0 {
		fmt.Fprintf(w, "no session has been idle %s or longer\n", *idle)
		if line := memSummary(snap); line != "" {
			fmt.Fprintln(w, line)
		}
		return nil
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSION\tACCOUNT\tSTATUS\tIDLE\tMEM")
	var freed int64
	for _, s := range pick {
		mem := "—"
		if s.Mem > 0 {
			mem = memuse.Human(s.Mem)
		}
		freed += s.Mem
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.Key, s.Account, statusWord(s.Status), now.Sub(s.LastActive).Round(time.Minute), mem)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if !*yes {
		fmt.Fprintf(w, "\n%s, about %s. Run again with --yes to close them.\n", sessionsWord(len(pick)), memuse.Human(freed))
		return nil
	}

	closed, failed := 0, 0
	for _, s := range pick {
		if err := herd.Stop(s.Socket, s.PaneID, s.PID); err != nil {
			fmt.Fprintf(w, "%s: %v\n", s.Key, err)
			failed++
			continue
		}
		closed++
	}
	fmt.Fprintf(w, "\nclosed %d of %d sessions, about %s. Each resumes from its row in the deck.\n", closed, len(pick), memuse.Human(freed))
	if failed > 0 {
		return fmt.Errorf("%d sessions didn't close", failed)
	}
	return nil
}

// idleToClose picks the live sessions it is safe to close for their memory:
// idle at least `idle` by their transcript, nothing in flight, no dialog on
// screen, and a pane to close. Biggest first.
func idleToClose(all []fleet.Session, idle time.Duration, yourTurn bool, now time.Time) []fleet.Session {
	var out []fleet.Session
	for _, s := range all {
		switch {
		case !s.Live || s.PaneID == "" || s.Prompting:
			continue
		case s.Status != session.Idle && !(yourTurn && s.Status == session.Unread):
			continue
		case s.Activity.InFlight.Any():
			continue
		case s.LastActive.IsZero() || now.Sub(s.LastActive) < idle:
			continue
		}
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Mem > out[j].Mem })
	return out
}

func sessionsWord(n int) string {
	if n == 1 {
		return "1 session"
	}
	return fmt.Sprintf("%d sessions", n)
}

func init() {
	subcommands["close-idle"] = func(args []string) error { return runCloseIdle(os.Stdout, args) }
}
