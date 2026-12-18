package relay

import (
	"context"
	"errors"

	"github.com/Altirix/switchboard/internal/gateway"
)

// errEpochChanged means that the gateway restarted while the relay read its log.
var errEpochChanged = errors.New("the gateway restarted while the relay read its events")

// catchUp reads the log of a gateway run from its first event, as the gateway's Events says a reader does. It acts on
// what still waits there: a session or the portal may wait for the answer to a request made before this relay ran,
// or before it saw a restart. It gives the run's epoch and its newest event.
func (r *Relay) catchUp(ctx context.Context) (string, int64, error) {
	// A seq from the future gives the epoch at once, where an empty log would make a read from 0 wait.
	ev, err := r.events(ctx, 1<<62)
	if err != nil {
		return "", 0, err
	}
	if ev.Last == 0 {
		return ev.Epoch, 0, nil
	}
	all, err := r.events(ctx, 0)
	if err != nil {
		return "", 0, err
	}
	if all.Epoch != ev.Epoch {
		return "", 0, errEpochChanged
	}
	if todo := waiting(all.Events); len(todo) > 0 {
		// A sync answers only for a project that the relay knows.
		if err := r.refresh(ctx); err != nil {
			return "", 0, err
		}
		for _, e := range todo {
			r.handle(ctx, e)
		}
	}
	return all.Epoch, all.Last, nil
}

// waiting gives the events of a log that the relay must still act on, in order: each sync, access check or key
// rotation request with no answer, and each project removal with no later addition of the project. It leaves out what
// the relay already did, and a removal that a new addition undid, so a catch-up deletes no key in use.
func waiting(events []gateway.Event) []gateway.Event {
	answered := map[int64]bool{}
	// removed holds the seq of each project's last removal that no later addition undid.
	removed := map[string]int64{}
	for _, e := range events {
		switch e.Type {
		case gateway.EventSynced, gateway.EventAccessChecked, gateway.EventDeployKey, gateway.EventKeyRotationFailed:
			answered[e.Answers] = true
		case gateway.EventProjectRemoved:
			removed[e.Project] = e.Seq
		case gateway.EventProjectAdded:
			delete(removed, e.Project)
		}
	}
	var out []gateway.Event
	for _, e := range events {
		switch e.Type {
		case gateway.EventSyncRequested, gateway.EventAccessCheckRequested, gateway.EventKeyRotationRequested:
			if !answered[e.Seq] {
				out = append(out, e)
			}
		case gateway.EventProjectRemoved:
			if removed[e.Project] == e.Seq {
				out = append(out, e)
			}
		}
	}
	return out
}
