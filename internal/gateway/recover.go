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

// recordFile is the name of the session record in a session's directory. The gateway writes it once the session is
// prepared. A directory without it holds no work of a prepared session.
const recordFile = "session.json"

// parkedFile is the record of a parked session.
const parkedFile = "parked.json"

// sessionRecord is what the gateway needs to run the end path of a session after a restart.
type sessionRecord struct {
	ID      string    `json:"id"`
	Project string    `json:"project"`
	Client  string    `json:"client"`
	Version string    `json:"version"`
	Created time.Time `json:"created"`
	Workdir string    `json:"workdir,omitempty"`
}

func writeRecord(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, append(b, '\n'))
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

// recoverOne recovers one session directory. It reports whether it started an orphan's end path.
func (s *Server) recoverOne(dir string) (bool, error) {
	id, projectName := filepath.Base(dir), filepath.Base(filepath.Dir(filepath.Dir(dir)))
	var info SessionInfo
	b, err := os.ReadFile(filepath.Join(dir, parkedFile)) //nolint:gosec // The path is in the config's state folder.
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &info); err != nil {
			return false, err
		}
		s.keepParked(id, info)
		return false, nil
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	rec, readable := readRecord(dir)
	s.mu.Lock()
	p, known := s.projects[projectName]
	s.mu.Unlock()
	if !readable || !known || rec.ID != id {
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
	for _, c := range p.kind.caps {
		if r, ok := c.(Recoverer); ok {
			if err := r.Recover(sess); err != nil {
				s.park(sess, "orphaned", fmt.Errorf("%s: %w", c.Name(), err))
				return false, nil
			}
		}
	}
	s.mu.Lock()
	s.sessions[sess.id] = sess
	s.mu.Unlock()
	s.opt.Log.Info("orphaned session: running its end path", "session", sess.id, "project", p.Name)
	go sess.end("orphaned")
	return true, nil
}

// readRecord reads a session record. It reports false when there is none or it is not valid.
func readRecord(dir string) (sessionRecord, bool) {
	var rec sessionRecord
	b, err := os.ReadFile(filepath.Join(dir, recordFile)) //nolint:gosec // The path is in the config's state folder.
	return rec, err == nil && json.Unmarshal(b, &rec) == nil
}

func (s *Server) keepParked(id string, info SessionInfo) {
	s.mu.Lock()
	s.parked[id] = info
	s.mu.Unlock()
}
