// Package fleet builds the deck's picture of every Claude session on the
// machine: which account runs it, which herdr workspace holds it, what state it
// is in, and what its transcript says about how its last turn ended.
//
// Four sources, joined once per status poll:
//
//   - each account's live-session registry (<config dir>/sessions/<pid>.json),
//     which maps a running claude to its session id and its account — and,
//     through the process's environment, to the herdr pane it runs in;
//   - herdr: this deck's own workspace, and every other herdr server on the
//     machine, which is where the sessions older per-account decks started
//     still run;
//   - the transcripts on disk, which say which accounts hold a session and
//     when each last wrote to it, so a session nobody is running is still
//     attributed;
//   - the ledger, which remembers the ad-hoc sessions the deck started, whose
//     random ids nothing else ties back to it.
//
// Every source fails soft. A workspace that doesn't answer, an account whose
// registry can't be read, a transcript that's gone: each drops out of the
// result rather than failing the poll.
package fleet

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hdtradeservices/ticketdeck/internal/account"
	"github.com/hdtradeservices/ticketdeck/internal/herd"
	"github.com/hdtradeservices/ticketdeck/internal/ledger"
	"github.com/hdtradeservices/ticketdeck/internal/linear"
	"github.com/hdtradeservices/ticketdeck/internal/memuse"
	"github.com/hdtradeservices/ticketdeck/internal/session"
)

// Input is what one poll needs.
type Input struct {
	Accounts []account.Account
	Home     account.Account // the account the deck itself runs as
	Keys     []string        // ticket and project keys on the deck
	Ledger   map[string]ledger.Entry
	Herdr    bool   // herdr is installed: ask the workspaces
	Peers    bool   // also ask the other herdr servers on the machine
	Cwd      string // the launch root, where transcripts are looked for first
	Now      time.Time
	// ViaAgents marks the accounts, by config dir, to read through `claude
	// agents --json` because their registry stopped matching it (see
	// internal/doctor).
	ViaAgents map[string]bool
}

// Session is one Claude session as the deck sees it.
type Session struct {
	Key       string // ticket or project key; an ad-hoc session's agent name
	Kind      string // ledger.Ticket | ledger.Project | ledger.Scratch
	ID        string // Claude session id, "" when unknown
	Account   string // the account running it, or holding its transcript
	ConfigDir string
	Status    session.Status
	Live      bool
	// Home: it runs in this deck's own workspace, so the deck can focus,
	// close, prompt and move it directly.
	Home bool
	// Unnamed: herdr lists its pane without a name, and Key came from the
	// process running there. The deck names the pane again (see reclaim).
	Unnamed bool
	// Socket and Workspace locate a live session's herdr server: "" for this
	// deck's own, else another server's socket and the deck it belonged to.
	Socket    string
	Workspace string
	PaneID    string
	TabID     string
	Focused   bool
	PID       int
	ProcStart time.Time
	Cwd       string
	// Name is what to call it: the name the user gave it, else the one Claude
	// generated, else its agent name.
	Name       string
	WaitingFor string
	// Prompting: a dialog of its own is on screen — a permission prompt, a
	// question, or Claude's what-now menu after a usage limit. Typing into it
	// would answer it, so it has to be dismissed before anything is sent.
	Prompting bool
	// Unsure: herdr can't tell what the pane is doing, and Status only assumes
	// idle.
	Unsure     bool
	Activity   session.Activity
	LastActive time.Time // a live session's last turn; a stopped one's last transcript write
	Seen       time.Time // when it was last on screen, from the ledger; zero when unknown
	// Mem is what a live session's process tree (claude and the MCP servers
	// under it) costs the machine, in bytes. 0 when unknown.
	Mem int64
}

// Snapshot is one poll's result.
type Snapshot struct {
	Sessions []Session
	// OwnErr is set when this deck's own workspace couldn't be listed. The rest
	// of the snapshot still stands.
	OwnErr error
	Peers  []herd.Workspace
	At     time.Time
	// Load is each account's live load as claude-pick counts it, from every
	// session its registry lists — the deck's or not, interactive or
	// background — plus launches too recent to be listed yet.
	Load map[string]float64
	// Refused is when each account's usage limit lifts, as the ledger
	// remembers it from cut-offs whose sessions may have moved on since.
	Refused map[string]time.Time
}

// The outside world, in vars so tests can drive a poll without herdr, without
// live processes, and without the real filesystem layout.
var (
	listAgents = herd.ListAt
	peers      = herd.Peers
	ownSocket  = herd.OwnSocket
	registry   = session.Registry
	agentsOf   = session.Agents
	activityOf = session.ActivityOf
	activityAt = session.ActivityAt
	memOf      = memuse.Shared.Trees
)

var ticketKeyRE = regexp.MustCompile(`^[A-Z][A-Z0-9]*-[0-9]+$`)

// Poll builds the snapshot.
func Poll(in Input) Snapshot {
	if in.Now.IsZero() {
		in.Now = time.Now()
	}
	snap := Snapshot{At: in.Now, Load: map[string]float64{}, Refused: map[string]time.Time{}}
	for _, e := range in.Ledger {
		for _, r := range e.Refused {
			if in.Now.Before(r.Until) && r.Until.After(snap.Refused[r.Account]) {
				snap.Refused[r.Account] = r.Until
			}
		}
	}

	// Registries first: they are what ties a pane to an account.
	type paneKey struct{ socket, pane string }
	var procs []session.Proc
	for _, a := range in.Accounts {
		load := float64(pendingLaunches(a.ConfigDir, in.Now))
		regs := registry(a.ConfigDir)
		if in.ViaAgents[a.ConfigDir] {
			if ps, err := agentsOf(a.ConfigDir); err == nil {
				regs = ps
			}
		}
		for _, p := range regs {
			load += loadOf(p.Status)
			// Under herdr the deck's sessions are interactive panes; Claude's own
			// background sessions run outside any of them. Without herdr those
			// are as much the deck's to show as any other.
			if in.Herdr && p.Kind != "" && p.Kind != "interactive" {
				continue
			}
			procs = append(procs, p)
		}
		snap.Load[a.Name] = load
	}
	own := filepath.Clean(ownSocket())
	byPane := map[paneKey]session.Proc{}
	byID := map[string]session.Proc{}
	for _, p := range procs {
		if p.HerdrPane != "" {
			byPane[paneKey{filepath.Clean(p.HerdrSocket), p.HerdrPane}] = p
		}
		byID[p.SessionID] = p
	}

	// Then every workspace, in parallel: a slow peer must not hold up the rest.
	type listing struct {
		ws     herd.Workspace
		agents []herd.Agent
		err    error
		own    bool
	}
	var lists []listing
	if in.Herdr {
		lists = append(lists, listing{own: true, ws: herd.Workspace{Socket: own}})
		if in.Peers {
			snap.Peers = peers()
			for _, w := range snap.Peers {
				lists = append(lists, listing{ws: w})
			}
		}
		var wg sync.WaitGroup
		for i := range lists {
			wg.Add(1)
			go func(l *listing) {
				defer wg.Done()
				sock := l.ws.Socket
				if l.own {
					sock = ""
				}
				l.agents, l.err = listAgents(sock)
			}(&lists[i])
		}
		wg.Wait()
		if len(lists) > 0 && lists[0].err != nil {
			snap.OwnErr = lists[0].err
		}
	}

	keyed := map[string]bool{}
	for _, k := range in.Keys {
		keyed[k] = true
	}
	ledgerByKey := map[string]ledger.Entry{}
	for _, e := range ledger.Sorted(in.Ledger) {
		if _, seen := ledgerByKey[e.Key]; !seen {
			ledgerByKey[e.Key] = e
		}
	}

	seenProc := map[int]bool{}
	// fallback is each listed session's account when nothing better turns up:
	// the account the workspace it sits in belongs to. Resolved after the disk
	// scan, which answers most of them from cache.
	var fallback []string
	for _, l := range lists {
		for _, a := range l.agents {
			if a.Name == "" || a.Name == "deck" || a.PaneID == "" {
				continue
			}
			sock := own
			if !l.own {
				sock = filepath.Clean(l.ws.Socket)
			}
			key, unnamed := a.Name, false
			if a.Unnamed {
				// The process in the pane says which session it is; without this
				// the deck reads the pane as a session called "claude" and opens
				// the real one a second time, elsewhere.
				p, ok := byPane[paneKey{sock, a.PaneID}]
				if !ok && a.SessionID() != "" {
					p, ok = byID[a.SessionID()]
				}
				if ok {
					if k := keyForID(p.SessionID, in.Keys, in.Ledger); k != "" {
						key, unnamed = k, true
					}
				}
			}
			s := Session{
				Key:     key,
				Unnamed: unnamed,
				Live:    true,
				Home:    l.own,
				PaneID:  a.PaneID,
				TabID:   a.TabID,
				Focused: a.Focused,
				Cwd:     a.Cwd,
				Status:  herd.StatusOf(a),
			}
			s.Prompting = s.Status == session.NeedsInput
			s.Unsure = s.Status == session.Idle && !a.Stopped() && !a.Focused
			if !l.own {
				s.Socket, s.Workspace = l.ws.Socket, l.ws.Name()
			}
			p, ok := byPane[paneKey{sock, a.PaneID}]
			if !ok && a.SessionID() != "" {
				p, ok = byID[a.SessionID()]
			}
			if ok {
				seenProc[p.PID] = true
				s.ID, s.ConfigDir, s.PID, s.ProcStart = p.SessionID, p.ConfigDir, p.PID, p.ProcStart
				s.WaitingFor = p.WaitingFor
				s.Cwd = firstNonEmpty(p.Cwd, s.Cwd)
				s.Status = refine(s.Status, p.Status)
			}
			if s.ID == "" {
				s.ID = a.SessionID()
			}
			if s.ID == "" {
				s.ID = idForKey(a.Name, ledgerByKey)
			}
			s.Name = a.Title
			snap.Sessions = append(snap.Sessions, s)
			fallback = append(fallback, ambient(in, l.ws, l.own))
		}
	}
	listed := map[string]bool{}
	for _, s := range snap.Sessions {
		if s.ID != "" {
			listed[s.ID] = true
		}
	}

	// A live session outside any workspace the deck can see — a ticket resumed
	// by hand in a plain terminal — still has to stop the deck from forking it.
	// Without herdr every session runs that way, and they are the deck's own.
	for _, p := range procs {
		if seenProc[p.PID] || listed[p.SessionID] {
			continue
		}
		key := keyForID(p.SessionID, in.Keys, in.Ledger)
		if key == "" {
			continue
		}
		s := Session{
			Key: key, ID: p.SessionID, ConfigDir: p.ConfigDir, Live: true,
			Status: refine(session.Idle, p.Status), PID: p.PID, ProcStart: p.ProcStart,
			Cwd: p.Cwd, WaitingFor: p.WaitingFor, Workspace: "a terminal",
			Socket: p.HerdrSocket,
		}
		if !in.Herdr {
			s.Home, s.Workspace, s.Socket = true, "", ""
		}
		snap.Sessions = append(snap.Sessions, s)
		fallback = append(fallback, p.ConfigDir)
	}

	// On disk: every account that holds a transcript for a polled key or a
	// remembered ad-hoc session.
	want := map[string]bool{}
	for _, k := range in.Keys {
		want[session.DeterministicID(k)] = true
	}
	for id, e := range in.Ledger {
		if e.Kind == ledger.Scratch && !e.Forgotten {
			want[id] = true
		}
	}
	for _, s := range snap.Sessions {
		if s.ID != "" {
			want[s.ID] = true
		}
	}
	disk := map[string]map[string]found{} // config dir → id → newest transcript
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, a := range in.Accounts {
		wg.Add(1)
		go func(dir string) {
			defer wg.Done()
			t := transcriptTimes(dir, want)
			mu.Lock()
			disk[dir] = t
			mu.Unlock()
		}(a.ConfigDir)
	}
	wg.Wait()

	liveIDs := map[string]bool{}
	for i := range snap.Sessions {
		s := &snap.Sessions[i]
		// Nothing tied the pane to a process: the account that holds its
		// transcript runs it — a session writes a stub the moment it starts —
		// else the one the ledger remembers, else the workspace's own.
		if s.ConfigDir == "" {
			s.ConfigDir = newestHolder(in.Accounts, disk, s.ID)
		}
		if s.ConfigDir == "" {
			s.ConfigDir = in.Ledger[s.ID].ConfigDir
		}
		if s.ConfigDir == "" {
			s.ConfigDir = fallback[i]
		}
		s.Account = nameOf(in.Accounts, s.ConfigDir)
		s.Kind = kindOf(s.Key, s.ID, in.Ledger)
		if s.ID != "" {
			liveIDs[s.ID] = true
			s.Seen = in.Ledger[s.ID].Seen
			if f, ok := disk[s.ConfigDir][s.ID]; ok {
				s.LastActive = f.mod
				s.Activity = activityAt(f.path, s.ProcStart)
				if t := s.Activity.Tail.LastTurn(); !t.IsZero() {
					s.LastActive = t
				}
			} else {
				s.Activity = activityOf(s.ConfigDir, s.ID, in.Cwd, s.ProcStart)
			}
			if notTheirs(s.Activity.Tail.Err, in.Ledger[s.ID], s.Account) {
				s.Activity.Tail.Err = nil
			}
			s.Status = settle(s.Status, s.Activity, in.Now)
		}
		s.Name = displayName(*s, in.Ledger)
	}

	for _, k := range in.Keys {
		id := session.DeterministicID(k)
		if liveIDs[id] {
			continue
		}
		if s, ok := onDisk(in, disk, k, id); ok {
			snap.Sessions = append(snap.Sessions, s)
		}
	}
	for id, e := range in.Ledger {
		if e.Kind != ledger.Scratch || e.Forgotten || liveIDs[id] || keyed[e.Key] {
			continue
		}
		if s, ok := onDisk(in, disk, e.Key, id); ok {
			s.Kind = ledger.Scratch
			s.Name = displayName(s, in.Ledger)
			s.Cwd = e.Cwd
			snap.Sessions = append(snap.Sessions, s)
		}
	}
	var pids []int
	for _, s := range snap.Sessions {
		if s.Live && s.PID > 0 {
			pids = append(pids, s.PID)
		}
	}
	if mem := memOf(pids); len(mem) > 0 {
		for i := range snap.Sessions {
			if s := &snap.Sessions[i]; s.Live {
				s.Mem = mem[s.PID]
			}
		}
	}
	sort.SliceStable(snap.Sessions, func(i, j int) bool { return snap.Sessions[i].Key < snap.Sessions[j].Key })
	return snap
}

// A session left alone this long is one to offer closing. An answer nobody has
// read gets longer, since closing its session takes its ◉ off the deck.
const (
	IdleAfter       = 2 * time.Hour
	UnreadIdleAfter = 24 * time.Hour
)

// LastTouched is the last sign anyone used the session: its last turn, the last
// time it was on screen, or its start.
func (s Session) LastTouched() time.Time {
	last := s.LastActive
	for _, t := range []time.Time{s.Seen, s.ProcStart} {
		if t.After(last) {
			last = t
		}
	}
	return last
}

// LeftIdle reports whether a live session can be closed without losing work and
// has gone untouched long enough: read when its last reply was seen, unread
// when it wasn't. One that is on screen, mid-turn, asking something, out of
// usage or running background work never qualifies. Nor does one whose process
// is unknown: its background commands can't be counted then.
func (s Session) LeftIdle(read, unread time.Duration, now time.Time) bool {
	if !s.Live || s.PaneID == "" || s.Prompting || s.Unsure || s.Focused || s.ProcStart.IsZero() || s.Activity.InFlight.Any() {
		return false
	}
	after := read
	switch s.Status {
	case session.Idle:
	case session.Unread:
		after = unread
	default:
		return false
	}
	last := s.LastTouched()
	return !last.IsZero() && now.Sub(last) >= after
}

// LeftIdle is the live sessions left idle that the deck can account for. It
// leaves out one due to be carried on, and one started by hand that is neither
// a ticket's or project's nor in the ledger, since no row would bring it back.
func (s Snapshot) LeftIdle(led map[string]ledger.Entry, read, unread time.Duration, now time.Time) []Session {
	var out []Session
	for _, x := range s.Sessions {
		e, known := led[x.ID]
		known = known && !e.Forgotten || x.Kind == ledger.Ticket || x.Kind == ledger.Project
		if known && !x.Unnamed && e.Carry == nil && x.LeftIdle(read, unread, now) {
			out = append(out, x)
		}
	}
	return out
}

// StillIdle reads the transcript again and reports whether the session has had
// no turn since the poll and has nothing running. herdr shows a session that
// answered in between as stopped, just as it was before.
func (s Session) StillIdle() bool {
	if s.ID == "" {
		return true
	}
	var a session.Activity
	if s.Activity.Path != "" {
		a = activityAt(s.Activity.Path, s.ProcStart)
	} else {
		a = activityOf(s.ConfigDir, s.ID, s.Cwd, s.ProcStart)
	}
	return !a.InFlight.Any() && !a.Tail.LastTurn().After(s.Activity.Tail.LastTurn())
}

// Ref addresses the session for a backend call.
func (s Session) Ref() session.SessionRef {
	return session.SessionRef{Name: s.Key, Status: s.Status, Ref: s.PaneID, Socket: s.Socket, SessionID: s.ID}
}

// LiveMem is the memory every live session on this machine uses, and how many
// of them it could read.
func (s Snapshot) LiveMem() (total int64, n int) {
	for _, x := range s.Sessions {
		if x.Live && x.Mem > 0 {
			total += x.Mem
			n++
		}
	}
	return total, n
}

// notTheirs reports an error a transcript ends on that says nothing about the
// account running the session now. A move copies the conversation, cut-off and
// all, and it was the account it left that ran out.
func notTheirs(e *session.APIError, le ledger.Entry, acct string) bool {
	if e == nil || e.UUID == "" {
		return false
	}
	if le.Handled == e.UUID {
		return true
	}
	return le.Carry != nil && le.Carry.Err == e.UUID && le.Carry.From != acct
}

// onDisk is the resumable session for an id: the account that wrote to it last.
func onDisk(in Input, disk map[string]map[string]found, key, id string) (Session, bool) {
	var best Session
	path := ""
	for _, a := range in.Accounts {
		f, ok := disk[a.ConfigDir][id]
		if !ok || (best.ID != "" && !f.mod.After(best.LastActive)) {
			continue
		}
		best = Session{
			Key: key, ID: id, Account: a.Name, ConfigDir: a.ConfigDir,
			Status: session.Stopped, LastActive: f.mod,
		}
		path = f.path
	}
	if best.ID == "" {
		return Session{}, false
	}
	best.Kind = kindOf(key, id, in.Ledger)
	// A stopped session the deck has promised to carry on is read like a
	// running one: its transcript is what says whether it already has.
	if le := in.Ledger[id]; le.Carry != nil {
		best.Activity = activityAt(path, time.Time{})
		if notTheirs(best.Activity.Tail.Err, le, best.Account) {
			best.Activity.Tail.Err = nil
		}
	}
	return best, true
}

// refine folds Claude's own registry status into herdr's screen-read one.
// Claude knows a question or a permission prompt is open the moment it asks;
// herdr has to see it drawn first.
func refine(st session.Status, reg string) session.Status {
	switch reg {
	case "waiting":
		return session.NeedsInput
	case "busy":
		if st == session.Idle || st == session.Unread {
			return session.Working
		}
	}
	return st
}

// settle refines a session whose lead has stopped using what its transcript
// says: a turn that ended on a rate limit or an API error, or work it left
// running in the background.
func settle(st session.Status, a session.Activity, now time.Time) session.Status {
	// A limit puts up Claude's own what-now menu, so a session cut off by one
	// is usually "blocked" on that menu, not idle. Its turn is just as over.
	if st == session.NeedsInput && a.Tail.Limited(now) {
		return session.Limited
	}
	// "Working" can be nothing but agents winding down: a lead stopped on its
	// cut-off is stopped all the same, and its agents share the account. Read
	// as working, a session with a dozen of them sat out a limit for minutes
	// with another account free (2026-10-28).
	if st == session.Working && a.Tail.Stopped() {
		switch {
		case a.Tail.Limited(now):
			return session.Limited
		case a.Tail.Err.AuthFailed():
			return session.Errored
		}
	}
	if st != session.Idle && st != session.Unread {
		return st
	}
	switch {
	case a.Tail.Limited(now):
		return session.Limited
	case a.Tail.Err != nil && !a.Tail.Err.RateLimited():
		return session.Errored
	case a.InFlight.Agents > 0:
		return session.Working
	case a.InFlight.Tasks > 0:
		return session.Background
	}
	return st
}

func idForKey(name string, byKey map[string]ledger.Entry) string {
	if ticketKeyRE.MatchString(name) || strings.HasPrefix(name, linear.ProjectKeyPrefix) {
		return session.DeterministicID(name)
	}
	if e, ok := byKey[name]; ok {
		return e.SessionID
	}
	return ""
}

func keyForID(id string, keys []string, led map[string]ledger.Entry) string {
	for _, k := range keys {
		if session.DeterministicID(k) == id {
			return k
		}
	}
	if e, ok := led[id]; ok && !e.Forgotten {
		return e.Key
	}
	return ""
}

func kindOf(key, id string, led map[string]ledger.Entry) string {
	if e, ok := led[id]; ok && e.Kind != "" {
		return e.Kind
	}
	switch {
	case strings.HasPrefix(key, linear.ProjectKeyPrefix):
		return ledger.Project
	case ticketKeyRE.MatchString(key):
		return ledger.Ticket
	}
	return ledger.Scratch
}

// newestHolder is the account holding the newest transcript for a session, from
// the poll's disk scan.
func newestHolder(accts []account.Account, disk map[string]map[string]found, id string) string {
	if id == "" {
		return ""
	}
	best, bestMod := "", time.Time{}
	for _, a := range accts {
		if f, ok := disk[a.ConfigDir][id]; ok && (best == "" || f.mod.After(bestMod)) {
			best, bestMod = a.ConfigDir, f.mod
		}
	}
	return best
}

// ambient is the account a workspace's sessions run as when nothing more
// specific is known: the deck's own for its own workspace, else the account the
// old per-account deck that owns the server ran as.
func ambient(in Input, w herd.Workspace, own bool) string {
	if own {
		return in.Home.ConfigDir
	}
	for _, name := range []string{w.Session, w.Overlay} {
		if name == "" {
			continue
		}
		if a, ok := account.Find(in.Accounts, name); ok {
			return a.ConfigDir
		}
		for _, a := range in.Accounts {
			if filepath.Base(a.ConfigDir) == ".claude-"+name {
				return a.ConfigDir
			}
		}
	}
	// The default server belongs to the primary account, ~/.claude.
	for _, a := range in.Accounts {
		if filepath.Base(a.ConfigDir) == ".claude" {
			return a.ConfigDir
		}
	}
	return in.Home.ConfigDir
}

func nameOf(accts []account.Account, dir string) string {
	if a, ok := account.Find(accts, dir); ok {
		return a.Name
	}
	if dir == "" {
		return ""
	}
	return strings.TrimPrefix(filepath.Base(dir), ".claude-")
}

// displayName picks what to call a session: what the user named it here, else
// what it was named in Claude, else what Claude titled it, else its agent name.
func displayName(s Session, led map[string]ledger.Entry) string {
	if e, ok := led[s.ID]; ok && e.Name != "" {
		return e.Name
	}
	t := s.Activity.Tail
	if t.CustomTitle && t.Title != "" {
		return t.Title
	}
	if t.Title != "" && s.Kind == ledger.Scratch {
		return t.Title
	}
	if s.Name != "" && !strings.EqualFold(s.Name, s.Key) && s.Kind == ledger.Scratch {
		return s.Name // the terminal title Claude set
	}
	return s.Key
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Best is the session a key resolves to: one live in this deck's workspace,
// else one live anywhere, else the transcript written most recently.
func (s Snapshot) Best(key string) (Session, bool) {
	var best Session
	found := false
	for _, c := range s.Sessions {
		if c.Key != key {
			continue
		}
		if !found || outranks(c, best) {
			best, found = c, true
		}
	}
	return best, found
}

func outranks(c, b Session) bool {
	if c.Live != b.Live {
		return c.Live
	}
	if c.Home != b.Home {
		return c.Home
	}
	return c.LastActive.After(b.LastActive)
}

// Live is every running session.
func (s Snapshot) Live() []Session {
	var out []Session
	for _, c := range s.Sessions {
		if c.Live {
			out = append(out, c)
		}
	}
	return out
}

// LiveOn counts the running sessions per account.
func (s Snapshot) LiveOn() map[string]int {
	out := map[string]int{}
	for _, c := range s.Sessions {
		if c.Live {
			out[c.Account]++
		}
	}
	return out
}

// Limits is what the running sessions say about their accounts: when a usage
// limit that refused one lifts, and which accounts' logins have lapsed. A
// session that has moved on still says so through the ledger.
func (s Snapshot) Limits(now time.Time) (until map[string]time.Time, authFailed map[string]bool) {
	until, authFailed = map[string]time.Time{}, map[string]bool{}
	for a, t := range s.Refused {
		if now.Before(t) {
			until[a] = t
		}
	}
	for _, c := range s.Sessions {
		e := c.Activity.Tail.Err
		switch {
		case e == nil || !c.Live:
		case c.Activity.Tail.Limited(now):
			t := e.ResetsAt
			if t.IsZero() {
				t = now.Add(time.Hour) // refused, reset unknown: hold off a while
			}
			if t.After(until[c.Account]) {
				until[c.Account] = t
			}
		case e.AuthFailed():
			authFailed[c.Account] = true
		}
	}
	return until, authFailed
}
