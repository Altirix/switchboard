package gateway

import (
	"context"
	"time"

	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// This file keeps what the relay reports of each project and each branch (docs/portal.md, section 5d).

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

// Push is the relay's last report on a branch: it reached the remote, or the gate or the remote refused it.
type Push struct {
	// Pushed is true when Commit reached the remote, false when it was refused.
	Pushed bool   `json:"pushed"`
	Commit string `json:"commit,omitempty"`
	// Detail is why the push was refused.
	Detail string    `json:"detail,omitempty"`
	At     time.Time `json:"at"`
}

var (
	// relayStates holds RelayState by project name.
	relayStates state.Coll[RelayState] = state.ProjectScope + "relay-states"
	// pushes holds Push by project name and branch.
	pushes state.Coll[Push] = state.ProjectScope + "pushes"
)

// noteReport keeps what a report of the relay says of its project and branch.
func noteReport(tx *state.Tx, rep relayapi.Report, now time.Time) error {
	st, _, err := relayStates.Get(tx, rep.Project)
	if err != nil {
		return err
	}
	switch rep.Type {
	case relayapi.ReportSynced:
		if rep.Commit == "" {
			st.SyncError = rep.Detail
		} else {
			st.Fetched, st.SyncError = now, ""
		}
	case relayapi.ReportPushed, relayapi.ReportRefused:
		pushed := rep.Type == relayapi.ReportPushed
		st.Refused++
		if pushed {
			st.Refused = 0
		}
		push := Push{Pushed: pushed, Commit: rep.Commit, Detail: rep.Detail, At: now}
		if err := pushes.Put(tx, state.Key(rep.Project, rep.Branch), push); err != nil {
			return err
		}
	default:
		return nil
	}
	return relayStates.Put(tx, rep.Project, st)
}

// RelayState gives what the relay last reported of a project, or false before its first report or when the store
// cannot be read.
func (s *Server) RelayState(project string) (RelayState, bool) {
	st, ok, err := relayStates.Read(s.base, s.opt.State, project)
	return st, ok && err == nil
}

// LastPush gives the relay's last report on a branch of the session's project, or false when there is none.
func (s *Session) LastPush(ctx context.Context, branch string) (Push, bool, error) {
	return pushes.Read(ctx, s.srv.opt.State, state.Key(s.project.Name, branch))
}

// WaitPush waits until done accepts the relay's last report on a branch of the session's project, or ctx ends.
func (s *Session) WaitPush(ctx context.Context, branch string, done func(Push) bool) (Push, error) {
	for {
		changed := s.srv.opt.State.Changed()
		p, found, err := s.LastPush(ctx, branch)
		if err != nil || found && done(p) {
			return p, err
		}
		select {
		case <-ctx.Done():
			return p, ctx.Err()
		case <-changed:
		}
	}
}
