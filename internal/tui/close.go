package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/hdtradeservices/ticketdeck/internal/fleet"
	"github.com/hdtradeservices/ticketdeck/internal/ledger"
	"github.com/hdtradeservices/ticketdeck/internal/memuse"
	"github.com/hdtradeservices/ticketdeck/internal/session"
)

// closePrompt is a close held for a y: one session that is mid-turn, or the
// batch X gathered.
type closePrompt struct {
	sessions []fleet.Session
	what     string // what the prompt asks about, e.g. "ZEN-12 is working"
}

// closeKeyed closes the session behind a ticket or project row. The ticket and
// its Linear state are left alone, and the conversation stays on disk, so the
// row turns resumable and ⏎ picks it up again. A session still mid-turn would
// lose that turn, so it asks first.
func (m Model) closeKeyed(key string) (tea.Model, tea.Cmd) {
	label := m.label(key)
	s, ok := m.fleet.Best(key)
	switch {
	case !ok || !s.Live:
		m.notice = label + " has no running session to close"
		return m, nil
	case s.PaneID == "":
		m.notice = label + " runs in a terminal outside herdr — close it there"
		return m, nil
	}
	if busy(s.Status) {
		m.closing = &closePrompt{sessions: []fleet.Session{s}, what: label + " is " + busyWord(s.Status)}
		return m, nil
	}
	return m.closeNow([]fleet.Session{s})
}

// closeStale offers to close every session this deck runs that has been left
// untouched, whether its ticket is still on the deck or not.
func (m Model) closeStale(now time.Time) (tea.Model, tea.Cmd) {
	stale := m.staleSessions(now)
	if len(stale) == 0 {
		m.notice = fmt.Sprintf("no session has gone untouched for %s (%s if unread)", hours(fleet.IdleAfter), hours(fleet.UnreadIdleAfter))
		return m, nil
	}
	var freed int64
	keys := make([]string, 0, len(stale))
	for _, s := range stale {
		keys = append(keys, m.label(s.Key))
		freed += s.Mem
	}
	shown := keys
	if len(shown) > 4 {
		shown = append(slices.Clone(keys[:4]), fmt.Sprintf("+%d", len(keys)-4))
	}
	what := fmt.Sprintf("%d untouched %s+", len(stale), hours(fleet.IdleAfter))
	if freed > 0 {
		what += ", about " + memuse.Human(freed)
	}
	m.closing = &closePrompt{sessions: stale, what: what + " (" + strings.Join(shown, ", ") + ")"}
	return m, nil
}

func hours(d time.Duration) string { return fmt.Sprintf("%dh", int(d.Hours())) }

// staleSessions is the sessions X would close, longest untouched first.
func (m Model) staleSessions(now time.Time) []fleet.Session {
	return m.leftIdle(fleet.IdleAfter, fleet.UnreadIdleAfter, now)
}

// leftIdle is this deck's sessions untouched for the given times, longest
// first. It leaves out one mid-move or due to be carried on, and one the
// ledger doesn't know that has no ticket or project to be resumed from.
func (m Model) leftIdle(read, unread time.Duration, now time.Time) []fleet.Session {
	var out []fleet.Session
	for _, s := range m.fleet.Sessions {
		if !s.Home || s.Unnamed || !s.LeftIdle(read, unread, now) {
			continue
		}
		e, known := m.ledger[s.ID]
		if m.moving[s.Key] || m.telling[s.Key] || m.launching[s.Key] || e.Carry != nil {
			continue
		}
		if !known && s.Kind != ledger.Ticket && s.Kind != ledger.Project {
			continue
		}
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b fleet.Session) int { return a.LastTouched().Compare(b.LastTouched()) })
	return out
}

func busy(st session.Status) bool {
	return st == session.Working || st == session.Background || st == session.NeedsInput
}

func busyWord(st session.Status) string {
	switch st {
	case session.Background:
		return "running background work"
	case session.NeedsInput:
		return "waiting on a question"
	}
	return "working"
}

// updateClosing answers the close prompt: y closes, anything else backs out.
func (m Model) updateClosing(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	c := *m.closing
	m.closing = nil
	if msg.String() != "y" {
		m.notice = "nothing closed"
		return m, nil
	}
	return m.closeNow(c.sessions)
}

// closeNow closes each session's pane, one after another, and reports once.
// Closing by hand also calls off any promise to carry a session on.
func (m Model) closeNow(ss []fleet.Session) (tea.Model, tea.Cmd) {
	refs := make([]session.SessionRef, 0, len(ss))
	for _, s := range ss {
		if s.ID != "" && m.ledger[s.ID].Carry != nil {
			m.endPromise(s.ID)
		}
		refs = append(refs, session.SessionRef{Name: s.Key, Status: s.Status, Ref: s.PaneID, Socket: s.Socket, SessionID: s.ID})
	}
	what := m.label(ss[0].Key)
	if len(ss) > 1 {
		what = fmt.Sprintf("%d sessions", len(ss))
	}
	m.notice = "closing " + what + "…"
	backend := m.backend
	return m, func() tea.Msg {
		var failed []string
		var outs []string
		for _, r := range refs {
			if out, err := backend.CloseSession(r); err != nil {
				failed = append(failed, r.Name)
				outs = append(outs, r.Name+": "+firstNonEmpty(strings.TrimSpace(out), err.Error()))
			}
		}
		if len(failed) > 0 {
			return detachedDoneMsg{
				action: "closing " + strings.Join(failed, ", "),
				err:    fmt.Errorf("%d of %d failed", len(failed), len(refs)),
				output: strings.Join(outs, "; "),
			}
		}
		return detachedDoneMsg{action: "closed " + what + " (resumable with ⏎)"}
	}
}

// closingLine is the footer while a close waits on its y.
func (m Model) closingLine() string {
	return noticeStyle.Render(fmt.Sprintf("  close %s?   y close (stays on the deck, resumable) · esc cancel", m.closing.what))
}
