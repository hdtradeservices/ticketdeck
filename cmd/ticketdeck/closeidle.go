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
)

// closeIdleUsage is `ticketdeck close-idle -h`.
const closeIdleUsage = `usage: ticketdeck close-idle [--idle 2h] [--your-turn] [--yes]

Lists the live sessions nobody has touched for at least --idle, biggest first,
with the memory each would free. Untouched means no new turn, and not opened in
the deck. With --yes it closes them. A closed session's
conversation stays on disk: resume it from its row in the deck, or with
claude --resume once its ticket is off your list.

A session never qualifies while it is working, waiting on a prompt, out of
usage, or has subagents or background tasks still running. "Your turn" sessions
(a finished reply nobody has read yet) wait 24h unless --your-turn.
`

// runCloseIdle implements `ticketdeck close-idle`.
func runCloseIdle(w io.Writer, args []string) error {
	fs := flag.NewFlagSet("close-idle", flag.ContinueOnError)
	fs.SetOutput(w)
	fs.Usage = func() { fmt.Fprint(w, closeIdleUsage) }
	idle := fs.Duration("idle", fleet.IdleAfter, "how long a session must have gone untouched")
	yourTurn := fs.Bool("your-turn", false, "hold unread sessions to --idle too, not 24h")
	yes := fs.Bool("yes", false, "close them; without it, only list them")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected %q (the limit goes after --idle, as in --idle 72h)", fs.Arg(0))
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
	pick := idleToClose(snap, led, *idle, *yourTurn, now)
	if len(pick) == 0 {
		fmt.Fprintf(w, "no session has gone untouched for %s or longer\n", *idle)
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
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.Key, s.Account, statusWord(s.Status), now.Sub(s.LastTouched()).Round(time.Minute), mem)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if !*yes {
		fmt.Fprintf(w, "\n%s, about %s. Run again with --yes to close them.\n", sessionsWord(len(pick)), memuse.Human(freed))
		return nil
	}

	closed, failed := 0, 0
	freed = 0
	for _, s := range pick {
		ok, err := s.StillIdle(), error(nil)
		if ok {
			ok, err = herd.CloseIfIdle(s.Ref())
		}
		if ok {
			err = herd.WaitExit(s.PID)
		}
		switch {
		case err != nil:
			fmt.Fprintf(w, "%s: %v\n", s.Key, err)
			failed++
		case !ok:
			fmt.Fprintf(w, "%s: in use again, left open\n", s.Key)
		default:
			closed++
			freed += s.Mem
		}
	}
	fmt.Fprintf(w, "\nclosed %d of %d sessions, about %s. Conversations stay on disk: resume from the deck's row, or with claude --resume.\n", closed, len(pick), memuse.Human(freed))
	if failed > 0 {
		return fmt.Errorf("%d sessions didn't close", failed)
	}
	return nil
}

// idleToClose picks the live sessions it is safe to close for their memory,
// biggest first. An unread one waits at least fleet.UnreadIdleAfter unless
// yourTurn.
func idleToClose(snap fleet.Snapshot, led map[string]ledger.Entry, idle time.Duration, yourTurn bool, now time.Time) []fleet.Session {
	unread := idle
	if !yourTurn {
		unread = max(idle, fleet.UnreadIdleAfter)
	}
	out := snap.LeftIdle(led, idle, unread, now)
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
