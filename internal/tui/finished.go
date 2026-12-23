package tui

import (
	"context"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/hdtradeservices/ticketdeck/internal/fleet"
	"github.com/hdtradeservices/ticketdeck/internal/ledger"
	"github.com/hdtradeservices/ticketdeck/internal/linear"
	"github.com/hdtradeservices/ticketdeck/internal/session"
)

// finishedLookup is the optional ability to look up one ticket or project, on
// the deck's list or not.
type finishedLookup interface {
	FetchIssue(ctx context.Context, key string) (linear.Issue, error)
	FetchProjectFinished(ctx context.Context, slugID string) (bool, error)
}

// strayRecheck spaces out the lookups of one off-list ticket or project that
// turned out to be still open.
const strayRecheck = 10 * time.Minute

// overTicket reports whether a ticket is finished for good, canceled included.
func overTicket(is linear.Issue) bool {
	return finishedTicket(is) || is.StateType == "canceled" || is.StateType == "duplicate"
}

// closeFinishedStrays closes the untouched sessions whose ticket or project is
// over but which queueFinishedCloses never saw finish, or lost track of: a
// ticket leaves the list 12h after Done, at once when canceled, and the queue
// dies with the deck. One missing from the list may only have been reassigned,
// so it is looked up before its session closes.
//
// Nobody saw the move here, and the session may have been opened again on
// purpose since, so it waits fleet.IdleAfter rather than finishedIdleGrace.
func (m Model) closeFinishedStrays(now time.Time) tea.Cmd {
	over := map[string]bool{} // every key the deck lists → whether it is over
	for _, is := range m.allIssues {
		over[is.Identifier] = overTicket(is)
		if is.ProjectSlugID != "" {
			p := linear.Project{SlugID: is.ProjectSlugID, StatusType: is.ProjectStatusType}
			over[p.Key()] = p.Finished()
		}
	}
	for _, p := range m.myProjects {
		over[p.Key()] = p.Finished()
	}
	look, _ := m.fetch.(finishedLookup)
	backend := m.backend
	var cmds []tea.Cmd
	for _, s := range m.leftIdle(fleet.IdleAfter, fleet.IdleAfter, now) {
		if s.Kind != ledger.Ticket && s.Kind != ledger.Project {
			continue
		}
		ref, label := s.Ref(), m.label(s.Key)
		done, listed := over[s.Key]
		if listed {
			if done {
				cmds = append(cmds, func() tea.Msg { return closeFinished(backend, ref, label) })
			}
			continue
		}
		if look == nil || now.Sub(m.strayChecked[s.Key]) < strayRecheck {
			continue
		}
		m.strayChecked[s.Key] = now
		cmds = append(cmds, func() tea.Msg {
			done, err := lookUpFinished(look, ref.Name)
			if err != nil {
				debugLog.Printf("look up %s to close its session: %v", ref.Name, err)
			}
			if err != nil || !done {
				return nil
			}
			return closeFinished(backend, ref, label)
		})
	}
	return tea.Batch(cmds...)
}

func lookUpFinished(look finishedLookup, key string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if linear.IsProjectKey(key) {
		return look.FetchProjectFinished(ctx, strings.TrimPrefix(key, linear.ProjectKeyPrefix))
	}
	is, err := look.FetchIssue(ctx, key)
	return err == nil && overTicket(is), err
}

func closeFinished(b Backend, ref session.SessionRef, label string) tea.Msg {
	closed, err := b.CloseIdle(ref)
	if err == nil && !closed {
		return nil
	}
	return detachedDoneMsg{action: "closed " + label + " (done)", err: err}
}
