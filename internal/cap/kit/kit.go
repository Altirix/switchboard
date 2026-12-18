// Package kit holds what the capabilities share: the decoding of a tool's arguments, the state files of each
// project, and one value for each state folder.
package kit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"unicode/utf8"

	"github.com/Altirix/switchboard/internal/gateway"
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

// States keeps the JSON state file of each project in memory after its first load. One lock covers every file.
type States[T any] struct {
	// New gives the state of a file that does not exist, or nil for a zero T. Check refuses a file that is not valid,
	// or is nil.
	New   func() *T
	Check func(*T) error

	mu sync.Mutex
	m  map[string]*T
}

// With runs f on the state of a file under the lock. loaded is true when this call read the file. When f reports a
// change, With saves the state.
func (s *States[T]) With(path string, f func(st *T, loaded bool) (bool, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.m[path]
	if !ok {
		var err error
		if st, err = s.load(path); err != nil {
			return err
		}
		if s.m == nil {
			s.m = map[string]*T{}
		}
		s.m[path] = st
	}
	changed, err := f(st, !ok)
	if !changed {
		return err
	}
	b, merr := json.MarshalIndent(st, "", "  ")
	if merr == nil {
		merr = os.MkdirAll(filepath.Dir(path), 0o750)
	}
	if merr == nil {
		merr = gateway.WriteFileAtomic(path, append(b, '\n'))
	}
	return errors.Join(err, merr)
}

func (s *States[T]) load(path string) (*T, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path is in the config's state folder.
	switch {
	case errors.Is(err, fs.ErrNotExist) && s.New != nil:
		return s.New(), nil
	case errors.Is(err, fs.ErrNotExist):
		return new(T), nil
	case err != nil:
		return nil, err
	}
	st := new(T)
	if err := decode(b, st); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if s.Check != nil {
		if err := s.Check(st); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return st, nil
}
