package gateway

import (
	"sync"
	"time"
)

// This file is the relay's state of each project, from its reports, for the Projects page (docs/portal.md, section
// 5d). The gateway keeps it in memory: after a start it fills from the relay's next reports.

// RelayState is what the relay last reported of a project.
type RelayState struct {
	// Fetched is the time of the last sync that reached the remote, or zero.
	Fetched time.Time `json:"fetched,omitzero"`
	// SyncError is why the last sync failed. A sync that reaches the remote clears it.
	SyncError string `json:"syncError,omitempty"`
	// Refused counts the pushes that the remote or the gate refused since the last push of a branch.
	Refused int `json:"refused,omitempty"`
}

// OK reports whether the last sync reached the remote and no push failed since the last one that did.
func (r RelayState) OK() bool { return r.SyncError == "" && r.Refused == 0 }

type relayBook struct {
	mu    sync.Mutex
	state map[string]RelayState
}

// note keeps what a report of the relay says of its project. A synced report with a commit reached the remote; one
// without a commit failed, and its detail says why.
func (b *relayBook) note(rep Report, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state == nil {
		b.state = map[string]RelayState{}
	}
	st := b.state[rep.Project]
	switch rep.Type {
	case EventSynced:
		if rep.Commit == "" {
			st.SyncError = rep.Detail
		} else {
			st.Fetched, st.SyncError = now, ""
		}
	case EventBranchPushed:
		st.Refused = 0
	case EventPushRefused:
		st.Refused++
	default:
		return
	}
	b.state[rep.Project] = st
}

// RelayState gives what the relay last reported of a project, or false before its first report.
func (s *Server) RelayState(project string) (RelayState, bool) {
	s.relays.mu.Lock()
	defer s.relays.mu.Unlock()
	st, ok := s.relays.state[project]
	return st, ok
}

// forget drops the state of a removed project, so that a new project with its name starts with none.
func (b *relayBook) forget(project string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.state, project)
}
