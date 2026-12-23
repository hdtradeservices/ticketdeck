package herd

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	"github.com/hdtradeservices/ticketdeck/internal/session"
)

// TestLiveCloseKeepsFocus closes an idle agent's tab on a real herdr server
// while a plain shell tab is on screen: the shell must keep the focus. Skipped
// like TestLiveWatch, and needs the same throwaway server.
func TestLiveCloseKeepsFocus(t *testing.T) {
	if os.Getenv("TICKETDECK_HERDR_LIVE") == "" {
		t.Skip("set TICKETDECK_HERDR_LIVE=1 with a throwaway herdr server")
	}
	run := func(args ...string) []byte {
		t.Helper()
		out, err := exec.Command(herdrBin, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("herdr %v: %v: %s", args, err, out)
		}
		return out
	}
	newTab := func(label string) pane {
		t.Helper()
		var r struct {
			Result struct {
				RootPane pane `json:"root_pane"`
			} `json:"result"`
		}
		if err := json.Unmarshal(run("tab", "create", "--label", label), &r); err != nil {
			t.Fatal(err)
		}
		return r.Result.RootPane
	}
	shell, idle, working := newTab("tdlive-shell"), newTab("tdlive-idle"), newTab("tdlive-working")
	defer func() {
		_ = exec.Command(herdrBin, "tab", "close", shell.TabID).Run()
		_ = exec.Command(herdrBin, "tab", "close", working.TabID).Run()
	}()
	run("pane", "report-agent", idle.PaneID, "--source", "tdlive", "--agent", "claude", "--state", "idle")
	run("pane", "report-agent", working.PaneID, "--source", "tdlive", "--agent", "claude", "--state", "working")
	run("tab", "focus", shell.TabID)

	if ok, err := CloseIfIdle(session.SessionRef{Ref: working.PaneID}); ok || err != nil {
		t.Errorf("working: closed = %v, %v", ok, err)
	}
	if ok, err := CloseIfIdle(session.SessionRef{Ref: idle.PaneID}); !ok || err != nil {
		t.Errorf("idle: closed = %v, %v", ok, err)
	}
	if got, err := focusedPane(""); err != nil || got.PaneID != shell.PaneID {
		t.Errorf("focus on %+v (%v), want the shell %s", got, err, shell.PaneID)
	}
}
