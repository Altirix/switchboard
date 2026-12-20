package gateway

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/state"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// Event is one thing that happened, for the relay and the portal (docs/design.md, sections 8.4 and 12.2).
type Event struct {
	Seq     int64     `json:"seq"`
	Time    time.Time `json:"time"`
	Type    string    `json:"type"`
	Project string    `json:"project,omitempty"`
	Session string    `json:"session,omitempty"`
	Branch  string    `json:"branch,omitempty"`
	Commit  string    `json:"commit,omitempty"`
	Detail  string    `json:"detail,omitempty"`
	// Answers is the ID of the relay command that a report of the relay answers, or 0.
	Answers int64 `json:"answers,omitempty"`
}

// The event types. The relay's reports are events too, with the types of package relayapi.
const (
	EventBranchUpdated = "branch_updated"
	EventSessionStart  = "session_start"
	EventSessionEnd    = "session_end"
	// EventProjectAdded tells the portal's live pages of a new project.
	EventProjectAdded = "project_added"
	EventSynced       = relayapi.ReportSynced
	EventBranchPushed = relayapi.ReportPushed
	EventPushRefused  = relayapi.ReportRefused
)

// eventLog keeps the last events in memory, for the portal's live pages and for sessions that wait for a report.
// A reader that falls behind more than its size reads from the oldest event that it holds. No command depends on it:
// the relay's commands are in the outbox of the store.
type eventLog struct {
	mu     sync.Mutex
	size   int
	events []Event
	next   int64
	wake   chan struct{}
}

func newEventLog(size int) *eventLog {
	return &eventLog{size: size, next: 1, wake: make(chan struct{})}
}

func (l *eventLog) add(e Event) Event {
	l.mu.Lock()
	e.Seq = l.next
	l.next++
	l.events = append(l.events, e)
	if len(l.events) > l.size {
		l.events = l.events[len(l.events)-l.size:]
	}
	close(l.wake)
	l.wake = make(chan struct{})
	l.mu.Unlock()
	return e
}

// last is the sequence number of the newest event, or 0.
func (l *eventLog) last() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.next - 1
}

// since gives the events after seq. It waits until there is one, or ctx ends. A seq from the future, such as one
// from before a gateway restart, gives nothing at once: the reader compares the epoch and starts again.
func (l *eventLog) since(ctx context.Context, seq int64) []Event {
	for {
		l.mu.Lock()
		if seq >= l.next {
			l.mu.Unlock()
			return nil
		}
		var out []Event
		for _, e := range l.events {
			if e.Seq > seq {
				out = append(out, e)
			}
		}
		wake := l.wake
		l.mu.Unlock()
		if len(out) > 0 {
			return out
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		}
	}
}

// Emit records an event.
func (s *Server) Emit(e Event) Event {
	e.Time = s.opt.Now().UTC()
	return s.events.add(e)
}

// EventsSince gives the events after seq, waiting until there is one or ctx ends.
func (s *Server) EventsSince(ctx context.Context, seq int64) []Event {
	return s.events.since(ctx, seq)
}

// LastEvent is the sequence number of the newest event, or 0.
func (s *Server) LastEvent() int64 { return s.events.last() }

// WaitEvent waits for the first event after seq that match accepts, until ctx ends. With a context that has
// ended, it reads only the events that the log holds.
func (s *Server) WaitEvent(ctx context.Context, seq int64, match func(Event) bool) (Event, error) {
	for {
		events := s.events.since(ctx, seq)
		for _, e := range events {
			if match(e) {
				return e, nil
			}
			seq = e.Seq
		}
		if len(events) > 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return Event{}, err
		}
		return Event{}, errors.New("event number from the future")
	}
}

// LastEvent is the sequence number of the newest event of the gateway, for WaitEvent.
func (s *Session) LastEvent() int64 { return s.srv.LastEvent() }

// WaitEvent waits for an event of this session's project after seq that match accepts.
func (s *Session) WaitEvent(ctx context.Context, seq int64, match func(Event) bool) (Event, error) {
	return s.srv.WaitEvent(ctx, seq, func(e Event) bool { return e.Project == s.project.Name && match(e) })
}

// Emit records an event of this session. A new commit of a session branch asks the relay to push it.
func (s *Session) Emit(e Event) Event {
	e.Project, e.Session = s.project.Name, s.id
	if e.Type == EventBranchUpdated {
		err := s.srv.opt.State.Update(s.srv.base, func(tx *state.Tx) error {
			return s.srv.enqueue(tx, s.project.Project, relayapi.CommandPush, e.Branch)
		})
		if err != nil {
			s.srv.opt.Log.Error("cannot ask the relay to push", "session", s.id, "error", err.Error())
		}
	}
	e = s.srv.Emit(e)
	for _, o := range hooks[Observer](s.project.kind.caps) {
		o.Observe(s, e)
	}
	return e
}

// RequestSync asks the relay to fetch the project's remote into the cache, and waits for its answer until ctx ends.
// It gives the base branch's commit, or the relay's reason when the sync failed.
func (s *Session) RequestSync(ctx context.Context) (string, error) {
	var id int64
	seq := s.srv.LastEvent()
	err := s.srv.opt.State.Update(ctx, func(tx *state.Tx) error {
		var err error
		id, err = tx.Enqueue(state.Command{Type: relayapi.CommandSync, Project: s.project.Name})
		return err
	})
	if err != nil {
		return "", err
	}
	e, err := s.WaitEvent(ctx, seq, func(e Event) bool { return e.Type == EventSynced && e.Answers == id })
	switch {
	case err != nil:
		return "", err
	case e.Commit == "":
		return "", errors.New(e.Detail)
	}
	return e.Commit, nil
}
