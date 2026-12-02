package tui

import (
	"testing"
)

// A pane herdr lists without a name, but whose process is a deck session, is
// named again once, and only when it runs in this deck's own workspace.
func TestAnUnnamedPaneIsNamedAgainOnce(t *testing.T) {
	type call struct{ socket, pane, name string }
	var calls []call
	prev := claim
	claim = func(socket, pane, name string) error {
		calls = append(calls, call{socket, pane, name})
		return nil
	}
	t.Cleanup(func() { claim = prev })

	m, _ := threeAccounts(t)
	s := idleOn(m, "ZEN-9", "m0")
	s.Unnamed, s.PaneID = true, "w1:pG"
	peer := idleOn(m, "ZEN-8", "m0")
	peer.Unnamed, peer.Home, peer.Socket = true, false, "/elsewhere/herdr.sock"

	m, cmd := poll(t, m, s, peer)
	drainCmd(cmd)
	_, cmd = poll(t, m, s, peer)
	drainCmd(cmd)

	if len(calls) != 1 || calls[0] != (call{"", "w1:pG", "ZEN-9"}) {
		t.Errorf("claims = %+v, want one naming w1:pG as ZEN-9", calls)
	}

	// Named, then restarted by hand again: claimed again.
	named := s
	named.Unnamed = false
	m, cmd = poll(t, m, named, peer)
	drainCmd(cmd)
	_, cmd = poll(t, m, s, peer)
	drainCmd(cmd)
	if len(calls) != 2 {
		t.Errorf("claims = %+v, want the pane claimed again after a second restart", calls)
	}
}
