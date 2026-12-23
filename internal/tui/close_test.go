package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/hdtradeservices/ticketdeck/internal/fleet"
	"github.com/hdtradeservices/ticketdeck/internal/ledger"
	"github.com/hdtradeservices/ticketdeck/internal/session"
)

// idleFor is a ticket session in this deck's workspace, last active at since.
func idleFor(key string, st session.Status, since time.Time) fleet.Session {
	return fleet.Session{
		Key: key, ID: session.DeterministicID(key), Kind: ledger.Ticket, Account: "matt",
		Status: st, Live: true, Home: true, PaneID: "w1:" + key, PID: 77,
		ProcStart: since.Add(-time.Hour), LastActive: since,
	}
}

func TestXClosesAnIdleTicketSessionAndKeepsTheTicket(t *testing.T) {
	m, rec := threeAccounts(t)
	m, _ = poll(t, m, idleFor("ZEN-9", session.Idle, time.Now().Add(-time.Minute)))
	if is, _ := m.selected(); is.Identifier != "ZEN-9" {
		t.Fatalf("cursor on %q, want ZEN-9", is.Identifier)
	}
	next, cmd := m.Update(runes("x"))
	m = next.(Model)
	if m.closing != nil {
		t.Fatal("an idle session closes without asking")
	}
	drainCmd(cmd)
	if rec.closed != "ZEN-9" {
		t.Fatalf("closed %q, want ZEN-9", rec.closed)
	}
	if m.ledger[session.DeterministicID("ZEN-9")].Forgotten {
		t.Error("closing a ticket's session must not forget it")
	}
	if !strings.Contains(m.View(), "ZEN-9") {
		t.Error("the ticket stays on the deck")
	}
}

func TestXAsksBeforeClosingAWorkingSession(t *testing.T) {
	m, rec := threeAccounts(t)
	m, _ = poll(t, m, idleFor("ZEN-9", session.Working, time.Now()))
	next, cmd := m.Update(runes("x"))
	m = next.(Model)
	if m.closing == nil || cmd != nil {
		t.Fatal("x on a working session should ask first")
	}
	if !strings.Contains(m.helpLine(), "ZEN-9 is working") {
		t.Errorf("prompt should say why it asks: %q", m.helpLine())
	}
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(Model)
	drainCmd(cmd)
	if m.closing != nil || len(rec.closedAll) != 0 {
		t.Fatal("esc backs out without closing")
	}
	next, _ = m.Update(runes("x"))
	m = next.(Model)
	_, cmd = m.Update(runes("y"))
	drainCmd(cmd)
	if rec.closed != "ZEN-9" {
		t.Fatalf("y should close ZEN-9, closed %q", rec.closed)
	}
}

func TestShiftXClosesOnlySessionsLeftUntouched(t *testing.T) {
	m, rec := threeAccounts(t)
	now := time.Now()
	peer := idleFor("ZEN-1", session.Idle, now.Add(-5*time.Hour))
	peer.Home, peer.Socket = false, "/tmp/other.sock"
	seen := idleFor("ZEN-7", session.Idle, now.Add(-50*time.Hour))
	seen.Seen = now.Add(-time.Hour)
	onScreen := idleFor("ZEN-6", session.Idle, now.Add(-50*time.Hour))
	onScreen.Focused = true
	m, _ = poll(t, m,
		seen, onScreen, // no turn in days, but looked at
		idleFor("OLD-1", session.Unread, now.Add(-30*time.Hour)),  // off the list, unread for over a day
		idleFor("ZEN-9", session.Idle, now.Add(-150*time.Minute)), // stale
		idleFor("ZEN-5", session.Idle, now.Add(-3*time.Hour)),     // stale, older
		idleFor("ZEN-2", session.Unread, now.Add(-3*time.Hour)),   // an answer you haven't read
		peer, // another deck's
	)
	next, cmd := m.Update(runes("X"))
	m = next.(Model)
	if m.closing == nil || cmd != nil {
		t.Fatal("X should ask before closing anything")
	}
	if got := m.helpLine(); !strings.Contains(got, "3 untouched") {
		t.Errorf("prompt = %q, want it to count 3", got)
	}
	_, cmd = m.Update(runes("y"))
	drainCmd(cmd)
	if want := []string{"OLD-1", "ZEN-5", "ZEN-9"}; !slices.Equal(rec.closedAll, want) {
		t.Fatalf("closed %v, want %v (oldest idle first)", rec.closedAll, want)
	}
}

func TestShiftXWithNothingStaleSaysSo(t *testing.T) {
	m, rec := threeAccounts(t)
	m, _ = poll(t, m, idleFor("ZEN-9", session.Idle, time.Now().Add(-10*time.Minute)))
	next, _ := m.Update(runes("X"))
	m = next.(Model)
	if m.closing != nil || len(rec.closedAll) != 0 {
		t.Fatal("nothing is stale, so nothing to ask")
	}
	if !strings.Contains(m.notice, "no session has gone untouched") {
		t.Errorf("notice = %q", m.notice)
	}
}

func TestShiftXLeavesASessionThatWentBackToWork(t *testing.T) {
	m, rec := threeAccounts(t)
	old := time.Now().Add(-5 * time.Hour)
	a, b, c := idleFor("ZEN-9", session.Idle, old), idleFor("ZEN-5", session.Idle, old), idleFor("ZEN-2", session.Idle, old)
	m, _ = poll(t, m, a, b, c)
	next, _ := m.Update(runes("X"))
	m = next.(Model)
	b.Status = session.Working // the next poll sees this one
	m, _ = poll(t, m, a, b, c)
	rec.inUse = map[string]bool{"ZEN-2": true} // and only a fresh look sees this one
	next, cmd := m.Update(runes("y"))
	drainCmd(cmd)
	if want := []string{"ZEN-9"}; !slices.Equal(rec.closedAll, want) {
		t.Fatalf("closed %v, want %v (notice %q)", rec.closedAll, want, next.(Model).notice)
	}
}

func TestXRefusesMidMoveAndInDemo(t *testing.T) {
	m, rec := threeAccounts(t)
	m, _ = poll(t, m, idleFor("ZEN-9", session.Idle, time.Now()))
	m.moving["ZEN-9"] = true
	_, cmd := m.Update(runes("x"))
	drainCmd(cmd)
	delete(m.moving, "ZEN-9")
	m.demo = true
	for _, k := range []string{"x", "X"} {
		_, cmd = m.Update(runes(k))
		drainCmd(cmd)
	}
	if len(rec.closedAll) != 0 {
		t.Fatalf("closed %v, want nothing", rec.closedAll)
	}
}

func TestXAsksBeforeClosingWhatItCannotVouchFor(t *testing.T) {
	m, rec := threeAccounts(t)
	base := idleFor("ZEN-9", session.Idle, time.Now().Add(-time.Hour))
	unsure, agents, peer := base, base, base
	unsure.Unsure = true
	agents.Status, agents.Activity.InFlight.Agents = session.Errored, 1
	peer.Home, peer.Socket, peer.Workspace = false, "/tmp/other.sock", "support"
	for name, s := range map[string]fleet.Session{"unsure": unsure, "agents": agents, "peer": peer} {
		m, _ = poll(t, m, s)
		next, cmd := m.Update(runes("x"))
		drainCmd(cmd)
		if next.(Model).closing == nil || len(rec.closedAll) != 0 {
			t.Errorf("%s: closed %v without asking", name, rec.closedAll)
		}
	}
}

func TestDryLaunchClosesNothingByItself(t *testing.T) {
	m, _ := threeAccounts(t)
	m.allIssues = withState("ZEN-9", "Done", "completed")
	m.fleet = fleet.Snapshot{Sessions: []fleet.Session{idleFor("ZEN-9", session.Idle, time.Now().Add(-3*time.Hour))}}
	m.dry = true
	if m.closeFinishedStrays(time.Now()) != nil {
		t.Fatal("a dry run must not close sessions")
	}
}
