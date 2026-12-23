package tui

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	byKey    map[string]linear.Issue
	projects map[string]bool // slug → finished
}

func (f lookupFetcher) FetchProjectFinished(_ context.Context, slug string) (bool, error) {
	done, ok := f.projects[slug]
	if !ok {
		return false, errors.New("no project " + slug)
	}
	return done, nil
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
		"OLD-8": state("Done", "completed"),
	}, nil}
	rec.inUse = map[string]bool{"OLD-8": true} // back at work since the poll
	now := time.Now()
	long := now.Add(-3 * time.Hour)
	m, _ = poll(t, m,
		idleFor("OLD-1", session.Unread, long),
		idleFor("OLD-2", session.Idle, long),
		idleFor("OLD-3", session.Idle, long),
		idleFor("OLD-4", session.Idle, long),
		idleFor("OLD-5", session.Idle, now.Add(-time.Hour)), // in use an hour ago
		idleFor("OLD-6", session.Background, long),
		idleFor("OLD-8", session.Idle, long),
		idleFor("OLD-7", session.Idle, long), // Linear can't say
	)
	_, cmd := m.Update(refreshedMsg{issues: fixture()})
	drainCmd(cmd)
	got := slices.Sorted(slices.Values(rec.closedAll))
	if want := []string{"OLD-1", "OLD-2"}; !slices.Equal(got, want) {
		t.Fatalf("closed %v, want %v", got, want)
	}
	if m.closeFinishedStrays(now.Add(time.Minute)) != nil {
		t.Error("a ticket just looked up should not be looked up again")
	}
}

func TestAProjectFinishedOutsideTheDeckClosesItsSession(t *testing.T) {
	m, rec := threeAccounts(t)
	m.fetch = lookupFetcher{fakeFetcher{fixture()}, nil, map[string]bool{"gone": true, "handedover": false}}
	m.myProjects = []linear.Project{{SlugID: "mine", StatusType: "completed"}, {SlugID: "open", StatusType: "started"}}
	m.allIssues = append(m.allIssues, linear.Issue{Identifier: "ZEN-77", ProjectSlugID: "theirs", ProjectStatusType: "canceled"})
	var ss []fleet.Session
	for i, slug := range []string{"mine", "open", "theirs", "gone", "handedover"} {
		s := idleFor(linear.ProjectKeyPrefix+slug, session.Idle, time.Now().Add(time.Duration(i-10)*time.Hour))
		s.Kind = ledger.Project
		ss = append(ss, s)
	}
	m.fleet = fleet.Snapshot{Sessions: ss}
	drainCmd(m.closeFinishedStrays(time.Now()))
	slices.Sort(rec.closedAll)
	if want := []string{"proj-gone", "proj-mine", "proj-theirs"}; !slices.Equal(rec.closedAll, want) {
		t.Fatalf("closed %v, want %v", rec.closedAll, want)
	}
}

// A ticket Done before the deck started is listed but was never seen moving.
func TestATicketDoneBeforeTheDeckStartedClosesItsSession(t *testing.T) {
	m, rec := threeAccounts(t)
	m.allIssues = withState("ZEN-9", "Done", "completed")
	m.fleet = fleet.Snapshot{Sessions: []fleet.Session{idleFor("ZEN-9", session.Idle, time.Now().Add(-3*time.Hour))}}
	drainCmd(m.closeFinishedStrays(time.Now()))
	if want := []string{"ZEN-9"}; !slices.Equal(rec.closedAll, want) {
		t.Fatalf("closed %v, want %v", rec.closedAll, want)
	}
}

func TestAHandStartedClaudeStaysOutOfTheLedger(t *testing.T) {
	m, _ := threeAccounts(t)
	s := idleFor("claude", session.Idle, time.Now().Add(-time.Hour))
	s.Kind, s.Focused = ledger.Scratch, true
	poll(t, m, s)
	if _, ok := ledger.Load()[s.ID]; ok {
		t.Fatal("looking at a session the deck didn't start must not adopt it")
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

func TestLiveSessionsStayInTheLedger(t *testing.T) {
	m, _ := threeAccounts(t)
	old := time.Now().Add(-40 * 24 * time.Hour) // past the ledger's 30 days
	entries := map[string]ledger.Entry{}
	var ss []fleet.Session
	for _, k := range []string{"notes", "blog"} {
		s := idleFor(k, session.Idle, old)
		s.Kind = ledger.Scratch
		ss = append(ss, s)
		entries[s.ID] = ledger.Entry{SessionID: s.ID, Key: k, Kind: ledger.Scratch, Updated: old}
	}
	b, err := json.Marshal(map[string]any{"sessions": entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(ledger.Path()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ledger.Path(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	m.ledger = ledger.Load()
	poll(t, m, ss...)
	if got := ledger.Load(); len(got) != 2 {
		t.Fatalf("ledger = %+v, want both running sessions kept", got)
	}
}
