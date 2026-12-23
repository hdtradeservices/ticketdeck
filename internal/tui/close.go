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
	idle     bool   // gathered by X: close only those still idle at the y
}

// closeKeyed closes the session behind a ticket or project row. The ticket and
// its Linear state are left alone, and the conversation stays on disk, so the
// row turns resumable and ⏎ picks it up again. A session still mid-turn would
// lose that turn, so it asks first.
func (m Model) closeKeyed(key string) (tea.Model, tea.Cmd) {
	label := m.label(key)
	s, ok := m.fleet.Best(key)
	switch {
	case m.demo:
		m.notice = "closing sessions needs a live backend"
		return m, nil
	case m.busy(key):
		m.notice = label + " is being moved or started — try again in a moment"
		return m, nil
	case !ok || !s.Live:
		m.notice = label + " has no running session to close"
		return m, nil
	case s.PaneID == "":
		m.notice = label + " runs in a terminal outside herdr — close it there"
		return m, nil
	}
	why := ""
	switch {
	case busy(s.Status):
		why = busyWord(s.Status)
	case s.Activity.InFlight.Any():
		why = busyWord(session.Background)
	case s.Unsure:
		why = "in a state herdr can't read"
	case !s.Home:
		why = "running in " + firstNonEmpty(s.Workspace, "another deck")
	}
	if why != "" {
		m.closing = &closePrompt{sessions: []fleet.Session{s}, what: label + " is " + why}
		return m, nil
	}
	return m.closeNow([]fleet.Session{s}, false)
}

// closeStale offers to close every session this deck runs that has been left
// untouched, whether its ticket is still on the deck or not.
func (m Model) closeStale(now time.Time) (tea.Model, tea.Cmd) {
	if m.demo {
		m.notice = "closing sessions needs a live backend"
		return m, nil
	}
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
	what += " (" + strings.Join(shown, ", ") + ")"
	if n := m.offList(stale); n > 0 {
		what += fmt.Sprintf(", %d no longer on your list", n)
	}
	m.closing = &closePrompt{sessions: stale, what: what, idle: true}
	return m, nil
}

// offList counts the sessions that lose their row once closed: those of tickets
// and projects the deck no longer lists.
func (m Model) offList(ss []fleet.Session) int {
	n := 0
	keys := m.sessionKeys()
	for _, s := range ss {
		if s.Kind != ledger.Scratch && !slices.Contains(keys, s.Key) {
			n++
		}
	}
	return n
}

func hours(d time.Duration) string { return fmt.Sprintf("%dh", int(d.Hours())) }

// staleSessions is the sessions X would close, longest untouched first.
func (m Model) staleSessions(now time.Time) []fleet.Session {
	return m.leftIdle(fleet.IdleAfter, fleet.UnreadIdleAfter, now)
}

// leftIdle is this deck's sessions untouched for the given times, longest
// first, without those a step is already in flight for.
func (m Model) leftIdle(read, unread time.Duration, now time.Time) []fleet.Session {
	out := slices.DeleteFunc(m.fleet.LeftIdle(m.ledger, read, unread, now), func(s fleet.Session) bool {
		return !s.Home || m.busy(s.Key)
	})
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
	if !c.idle {
		return m.closeNow(c.sessions, false)
	}
	still := map[string]bool{}
	for _, s := range m.staleSessions(time.Now()) {
		still[s.PaneID] = true
	}
	ss := slices.DeleteFunc(slices.Clone(c.sessions), func(s fleet.Session) bool { return !still[s.PaneID] })
	if len(ss) == 0 {
		m.notice = "nothing closed — they are all in use again"
		return m, nil
	}
	return m.closeNow(ss, true)
}

// closeNow closes each session's pane, one after another, and reports once.
// idleOnly leaves one open that is back in use. Closing by hand also calls off
// any promise to carry a session on.
func (m Model) closeNow(ss []fleet.Session, idleOnly bool) (tea.Model, tea.Cmd) {
	refs := make([]session.SessionRef, 0, len(ss))
	for _, s := range ss {
		if s.ID != "" && m.ledger[s.ID].Carry != nil {
			m.endPromise(s.ID)
		}
		refs = append(refs, s.Ref())
	}
	name := m.label(ss[0].Key)
	if len(ss) > 1 {
		name = fmt.Sprintf("%d sessions", len(ss))
	}
	m.notice = "closing " + name + "…"
	backend := m.backend
	return m, func() tea.Msg {
		var failed, outs []string
		closed := 0
		for i, r := range refs {
			ok, out, err := true, "", error(nil)
			if idleOnly {
				ok, err = closeIdle(backend, ss[i])
			} else {
				out, err = backend.CloseSession(r)
			}
			switch {
			case err != nil:
				failed = append(failed, r.Name)
				outs = append(outs, r.Name+": "+firstNonEmpty(strings.TrimSpace(out), err.Error()))
			case ok:
				closed++
			}
		}
		if len(failed) > 0 {
			return detachedDoneMsg{
				action: "closing " + strings.Join(failed, ", "),
				err:    fmt.Errorf("%d of %d failed", len(failed), len(refs)),
				output: strings.Join(outs, "; "),
			}
		}
		if closed < len(refs) {
			name = fmt.Sprintf("%d of %d sessions, the rest in use again", closed, len(refs))
		}
		return detachedDoneMsg{action: "closed " + name}
	}
}

// closeIdle closes a session picked for being idle, unless it has been used
// since the poll that said so.
func closeIdle(b Backend, s fleet.Session) (bool, error) {
	if !s.StillIdle() {
		return false, nil
	}
	return b.CloseIdle(s.Ref())
}

// closingLine is the footer while a close waits on its y.
func (m Model) closingLine() string {
	return noticeStyle.Render(fmt.Sprintf("  close %s?   y close (conversations stay on disk) · esc cancel", m.closing.what))
}
