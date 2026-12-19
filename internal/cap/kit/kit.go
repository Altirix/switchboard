// Package kit holds what the capabilities share: the decoding of a tool's arguments, the state files of each
// project, and one value for each state folder.
package kit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"unicode/utf8"

	"github.com/Altirix/switchboard/internal/state"
)

// Args reads a tool's arguments. The agent is not trusted: a key that T does not have is refused, so a typo is not
// read as a missing value.
func Args[T any](raw json.RawMessage) (T, error) {
	var v T
	if err := decode(raw, &v); err != nil {
		return v, fmt.Errorf("arguments: %w", err)
	}
	return v, nil
}

// decode reads JSON into v and refuses a key that v does not have.
func decode(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// Clip cuts a text from an agent or a server to at most n characters, for a notice or an error.
func Clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// Short gives the first twelve characters of a commit id.
func Short(id string) string { return id[:min(12, len(id))] }

// PerDir keeps one value for each state folder, so every kind of a gateway shares it.
type PerDir[T any] struct {
	mu sync.Mutex
	m  map[string]*T
}

// Get gives the value of a state folder, made by create on the first call.
func (p *PerDir[T]) Get(stateDir string, create func(dir string) *T) *T {
	p.mu.Lock()
	defer p.mu.Unlock()
	dir := filepath.Clean(stateDir)
	if p.m[dir] == nil {
		if p.m == nil {
			p.m = map[string]*T{}
		}
		p.m[dir] = create(dir)
	}
	return p.m[dir]
}

// States keeps one document of T for each project, in the collection Coll of the gateway's store. File is the name
// of the JSON file in the project's folder that an older version wrote. The first use of a project in a process
// moves that file into the store, once.
type States[T any] struct {
	Store *state.Store
	// Dir is the state folder.
	Dir  string
	Coll state.Coll[T]
	File string
	// New gives the state of a project that has none, or nil for a zero T. Check refuses an old file that is not
	// valid, or is nil.
	New   func() *T
	Check func(*T) error

	seen sync.Map
}

// With runs f on the state of a project in one transaction. loaded is true for the first use of the project in this
// process. When f reports a change, With saves the state. When f gives an error, nothing is saved.
func (s *States[T]) With(ctx context.Context, project string, f func(st *T, loaded bool) (bool, error)) error {
	loaded, err := s.Prepare(ctx, project)
	if err != nil {
		return err
	}
	err = s.Store.Update(ctx, func(tx *state.Tx) error {
		return s.In(tx, project, func(st *T) (bool, error) { return f(st, loaded) })
	})
	if err != nil && loaded {
		s.seen.Delete(project) // The next use loads it again.
	}
	return err
}

// Prepare moves the old file of a project into the store on its first use in this process, and reports whether
// this call was that first use. Call it before a transaction that reads the state with Get.
func (s *States[T]) Prepare(ctx context.Context, project string) (bool, error) {
	if _, ok := s.seen.Load(project); ok {
		return false, nil
	}
	err := s.Store.Import(ctx, s.Dir, filepath.Join("projects", project, s.File), func(tx *state.Tx, b []byte) error {
		st := new(T)
		if err := decode(b, st); err != nil {
			return err
		}
		if s.Check != nil {
			if err := s.Check(st); err != nil {
				return err
			}
		}
		return s.Coll.Put(tx, project, *st)
	})
	if err != nil {
		return false, err
	}
	_, again := s.seen.LoadOrStore(project, struct{}{})
	return !again, nil
}

// In runs f on the state of a project in a transaction that the caller runs, so that one change can span the state
// of more than one capability. When f reports a change, In puts the state back. Call Prepare before the transaction.
func (s *States[T]) In(tx *state.Tx, project string, f func(st *T) (bool, error)) error {
	st, err := s.Get(tx, project)
	if err != nil {
		return err
	}
	changed, err := f(st)
	if err != nil || !changed {
		return err
	}
	return s.Coll.Put(tx, project, *st)
}

// Get reads the state of a project in a transaction. A project with no state gets New.
func (s *States[T]) Get(tx *state.Tx, project string) (*T, error) {
	st, found, err := s.Coll.Get(tx, project)
	switch {
	case err != nil:
		return nil, err
	case found:
		return &st, nil
	case s.New != nil:
		return s.New(), nil
	}
	return new(T), nil
}
