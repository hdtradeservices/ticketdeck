// Package memuse measures how much memory a session costs the machine: its
// claude process plus everything under it, the MCP servers above all, which
// took more than a third of what the sessions used on zentail-workbench-1
// (6.8 of 24.1 GB, 2026-12-21).
//
// It reads /proc, so it answers on Linux only; elsewhere every reading is
// unknown and the deck shows nothing rather than a wrong number.
package memuse

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// procRoot is /proc, in a var so tests can point it at a fake tree.
var procRoot = "/proc"

// Machine is the box's memory as /proc/meminfo has it, in bytes.
type Machine struct {
	Total, Available int64
	SwapTotal        int64
	SwapFree         int64
}

// SwapUsed is the swap in use.
func (m Machine) SwapUsed() int64 { return m.SwapTotal - m.SwapFree }

// Tight reports a box close enough to the edge that closing idle sessions is
// worth suggesting: under a tenth of its memory available, or swap three
// quarters full while under a quarter is available. earlyoom starts killing at
// 10% available by default, and it picks MCP servers first. Full swap alone is
// only cold pages parked there: zentail-workbench-1 had swap 92% full with
// 35 of 62 GB available (2026-12-21).
func (m Machine) Tight() bool {
	if m.Total <= 0 {
		return false
	}
	if m.Available*10 < m.Total {
		return true
	}
	return m.SwapTotal > 0 && m.SwapUsed()*4 > m.SwapTotal*3 && m.Available*4 < m.Total
}

// ReadMachine reads /proc/meminfo. ok is false where there is none.
func ReadMachine() (Machine, bool) {
	f, err := os.Open(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return Machine{}, false
	}
	defer f.Close()
	var m Machine
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, kb, ok := kbField(sc.Text())
		if !ok {
			continue
		}
		switch name {
		case "MemTotal":
			m.Total = kb * 1024
		case "MemAvailable":
			m.Available = kb * 1024
		case "SwapTotal":
			m.SwapTotal = kb * 1024
		case "SwapFree":
			m.SwapFree = kb * 1024
		}
	}
	return m, sc.Err() == nil && m.Total > 0
}

// kbField parses a "Name:   1234 kB" line.
func kbField(line string) (string, int64, bool) {
	name, rest, ok := strings.Cut(line, ":")
	if !ok {
		return "", 0, false
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return "", 0, false
	}
	n, err := strconv.ParseInt(f[0], 10, 64)
	return strings.TrimSpace(name), n, err == nil
}

// Trees returns, for each pid, the memory of that process and all its
// descendants, in bytes. A pid that has exited, or a machine without /proc,
// is left out.
//
// It counts PSS (proportional set size): a page shared by several processes is
// split among them, so the per-session figures add up to what the machine
// actually spends. RSS would count the node runtime every MCP server shares
// once per server. Where smaps_rollup can't be read, RSS stands in.
func Trees(pids []int) map[int]int64 {
	out := map[int]int64{}
	if len(pids) == 0 {
		return out
	}
	children := childMap()
	if children == nil {
		return out
	}
	for _, root := range pids {
		if root <= 0 {
			continue
		}
		if _, err := os.Stat(filepath.Join(procRoot, strconv.Itoa(root))); err != nil {
			continue
		}
		var total int64
		seen := map[int]bool{}
		stack := []int{root}
		for len(stack) > 0 {
			p := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[p] {
				continue
			}
			seen[p] = true
			total += procBytes(p)
			stack = append(stack, children[p]...)
		}
		out[root] = total
	}
	return out
}

// childMap reads every process's parent from /proc/<pid>/stat.
func childMap() map[int][]int {
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	children := map[int][]int{}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "stat"))
		if err != nil {
			continue
		}
		// The command name sits in parentheses and may hold spaces or ")", so
		// the fields after the last ")" are the reliable ones: state, then ppid.
		s := string(b)
		i := strings.LastIndexByte(s, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(s[i+1:])
		if len(f) < 2 {
			continue
		}
		ppid, err := strconv.Atoi(f[1])
		if err != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}
	return children
}

// procBytes is one process's PSS, or its RSS when PSS can't be read.
func procBytes(pid int) int64 {
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	if f, err := os.Open(filepath.Join(dir, "smaps_rollup")); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if name, kb, ok := kbField(sc.Text()); ok && name == "Pss" {
				return kb * 1024
			}
		}
		_ = sc.Err() // a short read just falls through to RSS
	}
	b, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if name, kb, ok := kbField(line); ok && name == "VmRSS" {
			return kb * 1024
		}
	}
	return 0
}

// Cache answers Trees from a reading at most maxAge old. The deck polls every
// few seconds, and walking smaps for hundreds of processes that often would
// cost more than the number is worth.
type Cache struct {
	MaxAge time.Duration

	mu   sync.Mutex
	at   time.Time
	byID map[int]int64
}

// Shared is the cache the deck uses.
var Shared = &Cache{MaxAge: 30 * time.Second}

// Trees is memuse.Trees, reusing the last reading while it is fresh. A pid the
// last reading didn't cover makes it read again.
func (c *Cache) Trees(pids []int) map[int]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	fresh := c.byID != nil && time.Since(c.at) < c.MaxAge
	for _, p := range pids {
		if _, ok := c.byID[p]; !ok && p > 0 {
			fresh = false
			break
		}
	}
	if !fresh {
		c.byID, c.at = Trees(pids), time.Now()
		// Remember the pids that had no reading too, as 0, so a session that
		// exited between polls doesn't force a fresh walk on every one after.
		for _, p := range pids {
			if _, ok := c.byID[p]; !ok {
				c.byID[p] = 0
			}
		}
	}
	out := make(map[int]int64, len(pids))
	for _, p := range pids {
		if v := c.byID[p]; v > 0 {
			out[p] = v
		}
	}
	return out
}

// Human renders bytes the way the deck shows memory: "512 MB", "1.4 GB".
func Human(b int64) string {
	const mb, gb = 1 << 20, 1 << 30
	switch {
	case b >= gb:
		return strconv.FormatFloat(float64(b)/gb, 'f', 1, 64) + " GB"
	default:
		return strconv.FormatInt((b+mb/2)/mb, 10) + " MB"
	}
}

var (
	machineMu sync.Mutex
	machineAt time.Time
	machine   Machine
	machineOK bool
)

// RecentMachine is ReadMachine at most ten seconds old, for a view that
// renders far more often than memory moves.
func RecentMachine() (Machine, bool) {
	machineMu.Lock()
	defer machineMu.Unlock()
	if time.Since(machineAt) > 10*time.Second {
		machine, machineOK = ReadMachine()
		machineAt = time.Now()
	}
	return machine, machineOK
}
