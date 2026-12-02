package tui

import (
	tea "github.com/charmbracelet/bubbletea"

	"github.com/hdtradeservices/ticketdeck/internal/herd"
)

// claim names a pane again; tests replace it.
var claim = herd.Claim

// claimDoneMsg is the result of naming one pane again.
type claimDoneMsg struct {
	pane, key string
	err       error
}

// reclaim names each pane in this deck's workspace that herdr lists without a
// name but whose process is one of the deck's sessions. herdr drops a pane's
// name when the program in it is replaced, as when claude is quit and started
// again by hand in the same tab. Until it is named again the deck can't focus,
// close or prompt it, and ⏎ would open the session a second time. A pane is
// tried once per loss of its name: a rename herdr refuses is logged, not
// retried every poll.
func (m *Model) reclaim() []tea.Cmd {
	if m.claimed == nil {
		m.claimed = map[string]bool{}
	}
	var cmds []tea.Cmd
	for _, s := range m.fleet.Sessions {
		if !s.Unnamed {
			delete(m.claimed, s.PaneID) // named again: the next restart in it is claimed too
			continue
		}
		if !s.Home || s.PaneID == "" || m.claimed[s.PaneID] {
			continue
		}
		m.claimed[s.PaneID] = true
		pane, key := s.PaneID, s.Key
		cmds = append(cmds, func() tea.Msg {
			return claimDoneMsg{pane: pane, key: key, err: claim("", pane, key)}
		})
	}
	return cmds
}
