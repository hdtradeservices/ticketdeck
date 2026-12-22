package tui

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/hdtradeservices/ticketdeck/internal/fleet"
	"github.com/hdtradeservices/ticketdeck/internal/ledger"
	"github.com/hdtradeservices/ticketdeck/internal/linear"
	"github.com/hdtradeservices/ticketdeck/internal/session"
)

// lookupFetcher also answers for tickets that aren't on the list.
type lookupFetcher struct {
	fakeFetcher
	byKey map[string]linear.Issue
}

func (f lookupFetcher) FetchIssue(_ context.Context, key string) (linear.Issue, error) {
	if is, ok := f.byKey[key]; ok {
		return is, nil
	}
	return linear.Issue{}, errors.New("no issue " + key)
}

func TestADoneTicketOffTheListClosesItsSession(t *testing.T) {
	m, rec := threeAccounts(t)
	state := func(name, typ string) linear.Issue { return linear.Issue{StateName: name, StateType: typ} }
	m.fetch = lookupFetcher{fakeFetcher{fixture()}, map[string]linear.Issue{
		"OLD-1": state("Done", "completed"),
		"OLD-2": state("Canceled", "canceled"),
		"OLD-3": state("In Progress", "started"), // reassigned, not finished
		"OLD-4": state("Validate", "completed"),
		"OLD-5": state("Done", "completed"),
		"OLD-6": state("Done", "completed"),
	}}
	now := time.Now()
	long := now.Add(-3 * time.Hour)
	m, _ = poll(t, m,
		idleFor("OLD-1", session.Unread, long),
		idleFor("OLD-2", session.Idle, long),
		idleFor("OLD-3", session.Idle, long),
		idleFor("OLD-4", session.Idle, long),
		idleFor("OLD-5", session.Idle, now.Add(-time.Hour)), // in use an hour ago
		idleFor("OLD-6", session.Background, long),
		idleFor("OLD-7", session.Idle, long), // Linear can't say
	)
	_, cmd := m.Update(refreshedMsg{issues: fixture()})
	drainCmd(cmd)
	got := slices.Sorted(slices.Values(rec.closedByNames))
	if want := []string{"OLD-1", "OLD-2"}; !slices.Equal(got, want) {
		t.Fatalf("closed %v, want %v", got, want)
	}
	if m.closeFinishedStrays(now.Add(time.Minute)) != nil {
		t.Error("a ticket just looked up should not be looked up again")
	}
}

func TestAProjectFinishedOutsideTheDeckClosesItsSession(t *testing.T) {
	m, rec := threeAccounts(t)
	done := linear.Project{SlugID: "slug1", Name: "done", StatusType: "completed"}
	open := linear.Project{SlugID: "slug2", Name: "open", StatusType: "started"}
	m.myProjects = []linear.Project{done, open}
	long := time.Now().Add(-3 * time.Hour)
	var ss []fleet.Session
	for _, p := range m.myProjects {
		s := idleFor(p.Key(), session.Idle, long)
		s.Kind = ledger.Project
		ss = append(ss, s)
	}
	m.fleet = fleet.Snapshot{Sessions: ss}
	drainCmd(m.closeFinishedStrays(time.Now()))
	if want := []string{done.Key()}; !slices.Equal(rec.closedByNames, want) {
		t.Fatalf("closed %v, want %v", rec.closedByNames, want)
	}
}

func TestASessionOnScreenIsRemembered(t *testing.T) {
	m, _ := threeAccounts(t)
	s := idleFor("ZEN-9", session.Idle, time.Now().Add(-50*time.Hour))
	s.Focused = true
	before := time.Now()
	poll(t, m, s)
	e := ledger.Load()[s.ID]
	if e.Seen.Before(before) || e.Key != "ZEN-9" || e.Kind != ledger.Ticket {
		t.Fatalf("ledger entry = %+v, want ZEN-9 seen just now", e)
	}
}
