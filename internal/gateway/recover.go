package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/state"
)

// This file is crash recovery (docs/design.md, section 5.6).

var (
	// sessionRecords holds the record of each prepared session, by ID. A session without one holds no work.
	sessionRecords state.Coll[sessionRecord] = "sessions"
	// parkedSessions holds each parked session, by ID.
	parkedSessions state.Coll[SessionInfo] = "parked"
)

// sessionRecord is what the gateway needs to run the end path of a session after a restart.
type sessionRecord struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	// Endpoint is the session's endpoint, or "" for the project's own.
	Endpoint string    `json:"endpoint,omitempty"`
	Client   string    `json:"client"`
	Version  string    `json:"version"`
	Created  time.Time `json:"created"`
	Workdir  string    `json:"workdir,omitempty"`
}

// PrivateDir is the gateway's own directory for a session: <project>/private/<id>. It is outside the session's
// directory, so the session's server cannot write it (docs/design.md, section 13.1). It holds the records of crash
// recovery and the git directory of the session's clone.
func (s *Session) PrivateDir() string { return privateDir(s.ProjectDir(), s.id) }

func privateDir(projectDir, id string) string { return filepath.Join(projectDir, "private", id) }

// removeSession deletes the session's directory, then its records and its private directory. A crash between the
// steps leaves a private directory with no session directory, and Recover deletes it. A session's directory that
// cannot go keeps the rest.
func (s *Server) removeSession(projectDir, id string) error {
	dir := filepath.Join(projectDir, "sessions", id)
	err := os.RemoveAll(dir)
	if err != nil && s.cfg.Runner != nil {
		// The runner was away when the session ended, so the units' folders may be closed to the gateway still.
		if c, cerr := s.runners.client(LocalRunner); cerr == nil {
			s.endOn(c, remote.EndRequest{Session: id, Remove: true, Open: filepath.Base(projectDir)})
			err = os.RemoveAll(dir)
		}
	}
	if err != nil {
		return err
	}
	err = s.opt.State.Update(s.base, func(tx *state.Tx) error {
		return errors.Join(sessionRecords.Delete(tx, id), parkedSessions.Delete(tx, id))
	})
	return errors.Join(err, os.RemoveAll(privateDir(projectDir, id)))
}

// importRecords moves the session.json and parked.json files of the sessions of an older version into the store.
func (s *Server) importRecords() error {
	var errs []error
	for name, coll := range map[string]state.Coll[json.RawMessage]{"session.json": "sessions", "parked.json": "parked"} {
		files, _ := filepath.Glob(filepath.Join(s.cfg.StateDir, "projects", "*", "private", "*", name))
		for _, f := range files {
			id := filepath.Base(filepath.Dir(f))
			rel, _ := filepath.Rel(s.cfg.StateDir, f) // Glob gives paths under StateDir.
			errs = append(errs, s.opt.State.Import(s.base, s.cfg.StateDir, rel, func(tx *state.Tx, b []byte) error {
				if !json.Valid(b) {
					return nil // A broken record reads as none, and Recover parks the session.
				}
				return coll.Put(tx, id, b)
			}))
		}
	}
	return errors.Join(errs...)
}

// Recover scans the session directories after a start. A parked session is shown again. An orphaned session, one
// that was live when the gateway stopped, runs its end path, so its WIP commit is pushed. Recover returns the number
// of orphans; their end paths run in the background.
func (s *Server) Recover() (int, error) {
	dirs, err := filepath.Glob(filepath.Join(s.cfg.StateDir, "projects", "*", "sessions", "*"))
	if err != nil {
		return 0, err
	}
	orphans := 0
	errs := []error{s.importRecords()}
	s.removeLeftovers()
	for _, dir := range dirs {
		ok, err := s.recoverOne(dir)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", dir, err))
		}
		if ok {
			orphans++
		}
	}
	return orphans, errors.Join(errs...)
}

// removeLeftovers deletes the private directories whose session directory is gone. A directory that cannot go now
// goes at the next start.
func (s *Server) removeLeftovers() {
	// The pattern is the one of Recover's own scan, so an error shows there.
	dirs, _ := filepath.Glob(filepath.Join(s.cfg.StateDir, "projects", "*", "private", "*"))
	for _, dir := range dirs {
		projectDir, id := filepath.Dir(filepath.Dir(dir)), filepath.Base(dir)
		if _, err := os.Lstat(filepath.Join(projectDir, "sessions", id)); errors.Is(err, fs.ErrNotExist) {
			_ = os.RemoveAll(dir)
		}
	}
}

// recoverOne recovers one session directory. It reports whether it started an orphan's end path. It reads only the
// session's private directory: the session could write anything in its own directory.
func (s *Server) recoverOne(dir string) (bool, error) {
	id, projectDir := filepath.Base(dir), filepath.Dir(filepath.Dir(dir))
	projectName := filepath.Base(projectDir)
	info, parked, err := parkedSessions.Read(s.base, s.opt.State, id)
	switch {
	case err != nil:
		return false, err
	case parked:
		info.Session, info.Project = id, projectName
		s.keepParked(id, info)
		return false, nil
	}
	rec, readable, err := sessionRecords.Read(s.base, s.opt.State, id)
	if err != nil {
		return false, err
	}
	p := s.project(projectName)
	if !readable || p == nil || rec.ID != id {
		// Keep the directory for the owner: it may hold work that no record describes.
		info := SessionInfo{
			Status: Status{Session: id, Project: projectName, State: StateParked}, Reason: "orphaned",
			Error: "the gateway cannot read this session's record, or its project is gone", Ended: s.opt.Now().UTC(),
		}
		s.keepParked(id, info)
		return false, nil
	}
	sess := newSession(s, p, rec.ID, rec.Client, rec.Version, nil)
	sess.created, sess.workdir, sess.prepared = rec.Created, rec.Workdir, true
	sess.orphan.Store(sess.LocksEnforced())
	// An endpoint that the config no longer has leaves the project's own: the end path starts no server.
	if ep, ok := p.kind.endpoints[rec.Endpoint]; ok {
		sess.endpoint = ep
	}
	for name, r := range hooks[Recoverer](p.kind.caps) {
		if err := r.Recover(sess); err != nil {
			s.park(sess, "orphaned", fmt.Errorf("%s: %w", name, err))
			return false, nil
		}
	}
	s.mu.Lock()
	s.sessions[sess.id] = sess
	s.mu.Unlock()
	s.opt.Log.Info("orphaned session: running its end path", "session", sess.id, "project", p.Name)
	sess.endLater("orphaned")
	return true, nil
}

func (s *Server) keepParked(id string, info SessionInfo) {
	// The deadline comes from the config of this run, so a new retention applies to the sessions parked before it.
	info.DeleteAfter = time.Time{}
	if r := s.cfg.parkedRetention(); r > 0 && !info.Ended.IsZero() {
		info.DeleteAfter = info.Ended.Add(r)
	}
	s.mu.Lock()
	s.parked[id] = info
	s.mu.Unlock()
}
