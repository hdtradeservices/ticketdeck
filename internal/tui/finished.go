package tui

import (
	"context"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/hdtradeservices/ticketdeck/internal/fleet"
	"github.com/hdtradeservices/ticketdeck/internal/ledger"
	"github.com/hdtradeservices/ticketdeck/internal/linear"
)

// issueFetcher is the optional ability to look up one ticket by key, on the
// deck's list or not.
type issueFetcher interface {
	FetchIssue(ctx context.Context, key string) (linear.Issue, error)
}

// strayRecheck spaces out the lookups of one off-list ticket that turned out to
// be still open.
const strayRecheck = 10 * time.Minute

// overTicket reports whether a ticket is finished for good, canceled included.
func overTicket(is linear.Issue) bool {
	return finishedTicket(is) || is.StateType == "canceled" || is.StateType == "duplicate"
}

// closeFinishedStrays closes the untouched sessions whose ticket or project is
// over but which queueFinishedCloses never saw finish, or lost track of: a
// ticket leaves the list 12h after Done, at once when canceled, and the queue
// dies with the deck. A ticket missing from the list may only have been
// reassigned, so each is looked up before its session closes.
//
// Nobody saw the move here, and the session may have been opened again on
// purpose since, so it waits fleet.IdleAfter rather than finishedIdleGrace.
func (m Model) closeFinishedStrays(now time.Time) tea.Cmd {
	listed := make(map[string]bool, len(m.allIssues))
	for _, is := range m.allIssues {
		listed[is.Identifier] = true
	}
	overProject := map[string]bool{}
	for _, p := range m.myProjects {
		overProject[p.Key()] = p.Finished()
	}
	look, _ := m.fetch.(issueFetcher)
	backend := m.backend
	var cmds []tea.Cmd
	for _, s := range m.leftIdle(fleet.IdleAfter, fleet.IdleAfter, now) {
		key := s.Key
		switch {
		case s.Kind == ledger.Project && overProject[key]:
			label := m.label(key)
			cmds = append(cmds, func() tea.Msg { return closeFinished(backend, key, label) })
		case s.Kind == ledger.Ticket && !listed[key] && look != nil && now.Sub(m.strayChecked[key]) >= strayRecheck:
			m.strayChecked[key] = now
			cmds = append(cmds, func() tea.Msg {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				is, err := look.FetchIssue(ctx, key)
				if err != nil {
					debugLog.Printf("look up %s to close its session: %v", key, err)
					return nil
				}
				if !overTicket(is) {
					return nil
				}
				return closeFinished(backend, key, key)
			})
		}
	}
	return tea.Batch(cmds...)
}

func closeFinished(b Backend, key, label string) tea.Msg {
	out, err := b.CloseByName(key)
	return detachedDoneMsg{action: "closed " + label + " (done)", err: err, output: strings.TrimSpace(out)}
}
