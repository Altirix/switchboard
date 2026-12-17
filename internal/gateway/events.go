package gateway

import (
	"context"
	"errors"
	"sync"
	"time"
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
	// Answers is the seq of the sync_requested event that a synced event answers, or 0.
	Answers int64 `json:"answers,omitempty"`
}

// The event types.
const (
	EventBranchUpdated = "branch_updated"
	EventSessionStart  = "session_start"
	EventSessionEnd    = "session_end"
	// EventSyncRequested asks the relay to fetch the project's remote into the cache.
	EventSyncRequested = "sync_requested"
	// The relay's reports: the cache holds the remote's base branch; a branch reached the remote; the gate or the
	// remote refused a branch.
	EventSynced       = "synced"
	EventBranchPushed = "branch_pushed"
	EventPushRefused  = "push_refused"
	EventProjectAdded = "project_added"
	// EventProjectRemoved tells the relay to delete the project's deploy key.
	EventProjectRemoved = "project_removed"
	// EventProjectUpdated says that the owner changed a project. Detail lists the changed fields, such as "repo". The
	// relay reads the projects again and syncs the project from its remote.
	EventProjectUpdated = "project_updated"
	// EventDeployKey is the relay's report of a project's public deploy key, in Detail.
	EventDeployKey = "deploy_key"
	// EventAccessCheckRequested asks the relay to check the deploy key's access to the remote.
	EventAccessCheckRequested = "access_check_requested"
	// EventAccessChecked is the relay's answer: Detail is the result, then a colon and the reason when it failed.
	EventAccessChecked = "access_checked"
	// EventKeyRotationRequested asks the relay to delete the project's deploy key and make a new one. The relay
	// answers with a deploy_key report of the new key, or with key_rotation_failed.
	EventKeyRotationRequested = "key_rotation_requested"
	// EventKeyRotationFailed is the relay's answer when it made no new key. Detail is the reason.
	EventKeyRotationFailed = "key_rotation_failed"
)

// eventLog keeps the last events in memory. A reader that falls behind more than its size reads from the oldest
// event that it holds. The relay sees the gap in the numbers and syncs every project, so no branch is lost.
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

// Epoch names this run of the gateway. Event numbers start again when it changes.
func (s *Server) Epoch() string { return s.epoch }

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

// Emit records an event of this session.
func (s *Session) Emit(e Event) Event {
	e.Project, e.Session = s.project.Name, s.id
	e = s.srv.Emit(e)
	for _, o := range hooks[Observer](s.project.kind.caps) {
		o.Observe(s, e)
	}
	return e
}
