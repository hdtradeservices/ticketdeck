package main

import (
	"io"
	"testing"
	"time"

	"github.com/hdtradeservices/ticketdeck/internal/fleet"
	"github.com/hdtradeservices/ticketdeck/internal/ledger"
	"github.com/hdtradeservices/ticketdeck/internal/session"
)

func TestIdleToCloseLeavesAnythingStillInUse(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	old := now.Add(-3 * time.Hour)
	live := func(key string, st session.Status, mem int64) fleet.Session {
		return fleet.Session{Key: key, Live: true, PaneID: "w1:" + key, Status: st, Kind: ledger.Ticket, ProcStart: old.Add(-time.Hour), LastActive: old, Mem: mem}
	}
	busy := live("subagents", session.Idle, 9)
	busy.Activity.InFlight.Agents = 1
	recent := live("recent", session.Idle, 9)
	recent.LastActive = now.Add(-10 * time.Minute)
	prompt := live("prompt", session.Idle, 9)
	prompt.Prompting = true
	paneless := live("paneless", session.Idle, 9)
	paneless.PaneID = ""
	disk := live("disk", session.Idle, 9)
	disk.Live = false
	unknown := live("unknown", session.Idle, 9)
	unknown.ProcStart = time.Time{}
	byHand := live("by-hand", session.Idle, 9)
	byHand.Kind = ledger.Scratch
	carried := live("carried", session.Idle, 9)
	carried.ID = "c"
	led := map[string]ledger.Entry{"c": {Carry: &ledger.Carry{}}}

	all := []fleet.Session{
		live("small", session.Idle, 100), live("big", session.Idle, 500),
		live("working", session.Working, 9), live("needs", session.NeedsInput, 9),
		live("limited", session.Limited, 9), live("unread", session.Unread, 300),
		busy, recent, prompt, paneless, disk, unknown, byHand, carried,
	}
	keys := func(ss []fleet.Session) (out []string) {
		for _, s := range ss {
			out = append(out, s.Key)
		}
		return out
	}
	if got := keys(idleToClose(fleet.Snapshot{Sessions: all}, led, 2*time.Hour, false, now)); len(got) != 2 || got[0] != "big" || got[1] != "small" {
		t.Errorf("picked %v, want [big small]", got)
	}
	if got := keys(idleToClose(fleet.Snapshot{Sessions: all}, led, 2*time.Hour, true, now)); len(got) != 3 || got[1] != "unread" {
		t.Errorf("with --your-turn picked %v, want [big unread small]", got)
	}
}

func TestCloseIdleRefusesAStrayArgument(t *testing.T) {
	if err := runCloseIdle(io.Discard, []string{"--yes", "72h"}); err == nil {
		t.Fatal("a limit without --idle must not run with the default one")
	}
}
