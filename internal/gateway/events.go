package gateway

import (
	"context"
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
}

// The event types.
const (
	EventBranchUpdated = "branch_updated"
	EventSessionStart  = "session_start"
	EventSessionEnd    = "session_end"
)

// eventLog keeps the last events in memory. A reader that falls behind more than its size reads from the oldest
// event that it holds; the relay then fetches every branch, so nothing is lost.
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

// since gives the events after seq. It waits until there is one, or ctx ends.
func (l *eventLog) since(ctx context.Context, seq int64) []Event {
	for {
		l.mu.Lock()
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

// Emit records an event of this session.
func (s *Session) Emit(e Event) Event {
	e.Project, e.Session = s.project.Name, s.id
	return s.srv.Emit(e)
}
