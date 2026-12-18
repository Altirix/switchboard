package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// This file is crash recovery (docs/design.md, section 5.6).

// recordFile is the name of the session record in a session's private directory. The gateway writes it once the
// session is prepared. A session without it holds no work of a prepared session.
const recordFile = "session.json"

// parkedFile is the record of a parked session.
const parkedFile = "parked.json"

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

// removeSessionDirs deletes the session's directory, then its private directory. A crash between the two leaves a
// private directory with no session directory, and Recover deletes it.
func removeSessionDirs(projectDir, id string) error {
	return errors.Join(os.RemoveAll(filepath.Join(projectDir, "sessions", id)), os.RemoveAll(privateDir(projectDir, id)))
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
	var errs []error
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
	projectName, private := filepath.Base(projectDir), privateDir(projectDir, id)
	var info SessionInfo
	b, err := os.ReadFile(filepath.Join(private, parkedFile)) //nolint:gosec // The path is in the config's state folder.
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &info); err != nil {
			return false, err
		}
		info.Session, info.Project = id, projectName
		s.keepParked(id, info)
		return false, nil
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	rec, readable := readRecord(private)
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
	s.ending.Go(func() { sess.end("orphaned") })
	return true, nil
}

// readRecord reads a session record. It reports false when there is none or it is not valid.
func readRecord(dir string) (sessionRecord, bool) {
	var rec sessionRecord
	b, err := os.ReadFile(filepath.Join(dir, recordFile)) //nolint:gosec // The path is in the config's state folder.
	return rec, err == nil && json.Unmarshal(b, &rec) == nil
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
