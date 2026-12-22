package memuse

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// fakeProc lays out a /proc with the given processes: pid → (ppid, comm, kB).
// A negative kB writes only a status file, so the RSS fallback is exercised.
func fakeProc(t *testing.T, procs map[int][3]any) {
	t.Helper()
	root := t.TempDir()
	for pid, p := range procs {
		dir := filepath.Join(root, strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		ppid, comm, kb := p[0].(int), p[1].(string), p[2].(int)
		stat := strconv.Itoa(pid) + " (" + comm + ") S " + strconv.Itoa(ppid) + " 1 1 0"
		write(t, filepath.Join(dir, "stat"), stat)
		if kb >= 0 {
			write(t, filepath.Join(dir, "smaps_rollup"), "00400000-7ff [rollup]\nRss:  99999 kB\nPss:   "+strconv.Itoa(kb)+" kB\n")
		} else {
			write(t, filepath.Join(dir, "status"), "Name:\tx\nVmRSS:\t   "+strconv.Itoa(-kb)+" kB\n")
		}
	}
	write(t, filepath.Join(root, "meminfo"), "MemTotal:       65536000 kB\nMemFree:  1 kB\nMemAvailable:    4096000 kB\nSwapTotal:       8192000 kB\nSwapFree:         512000 kB\n")
	old := procRoot
	procRoot = root
	t.Cleanup(func() { procRoot = old })
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTreesSumsDescendants(t *testing.T) {
	fakeProc(t, map[int][3]any{
		1:   {0, "init", 10},
		100: {1, "claude", 400 * 1024},
		101: {100, "bash", 1024},
		102: {101, "node mcp (remote)", 60 * 1024}, // spaces and a ")" in comm
		103: {100, "ssh", -2048},                   // no smaps_rollup: RSS stands in
		200: {1, "claude", 300 * 1024},
	})
	got := Trees([]int{100, 200, 999})
	if want := int64((400*1024 + 1024 + 60*1024 + 2048) * 1024); got[100] != want {
		t.Errorf("tree 100 = %d, want %d", got[100], want)
	}
	if want := int64(300 * 1024 * 1024); got[200] != want {
		t.Errorf("tree 200 = %d, want %d", got[200], want)
	}
	if _, ok := got[999]; ok {
		t.Errorf("an exited pid got a reading: %v", got[999])
	}
}

func TestMachineTight(t *testing.T) {
	fakeProc(t, map[int][3]any{1: {0, "init", 1}})
	m, ok := ReadMachine()
	if !ok {
		t.Fatal("no meminfo read")
	}
	if m.Total != 65536000*1024 || m.Available != 4096000*1024 || m.SwapUsed() != (8192000-512000)*1024 {
		t.Fatalf("read %+v", m)
	}
	// 6% available and swap 94% full: tight on both counts.
	if !m.Tight() {
		t.Error("not tight")
	}
	roomy := Machine{Total: 100, Available: 50, SwapTotal: 100, SwapFree: 90}
	if roomy.Tight() {
		t.Error("a roomy box read as tight")
	}
	if (Machine{Total: 100, Available: 50, SwapTotal: 100, SwapFree: 5}).Tight() {
		t.Error("full swap with half the memory free read as tight")
	}
	if !(Machine{Total: 100, Available: 20, SwapTotal: 100, SwapFree: 5}).Tight() {
		t.Error("full swap with a fifth free didn't read as tight")
	}
	if (Machine{}).Tight() {
		t.Error("an unknown box read as tight")
	}
}

func TestCacheReusesAFreshReading(t *testing.T) {
	fakeProc(t, map[int][3]any{100: {1, "claude", 1024}})
	c := &Cache{MaxAge: time.Hour}
	if got := c.Trees([]int{100, 555}); got[100] != 1024*1024 {
		t.Fatalf("first read %v", got)
	}
	write(t, filepath.Join(procRoot, "100", "smaps_rollup"), "Pss: 2048 kB\n")
	// 555 has no reading, but asking again must not force a fresh walk.
	if got := c.Trees([]int{100, 555}); got[100] != 1024*1024 {
		t.Errorf("cache re-read while fresh: %v", got)
	}
	c.MaxAge = 0
	if got := c.Trees([]int{100}); got[100] != 2048*1024 {
		t.Errorf("stale cache not re-read: %v", got)
	}
}

func TestHuman(t *testing.T) {
	for b, want := range map[int64]string{512 << 20: "512 MB", 1536 << 20: "1.5 GB", 0: "0 MB"} {
		if got := Human(b); got != want {
			t.Errorf("Human(%d) = %q, want %q", b, got, want)
		}
	}
}
