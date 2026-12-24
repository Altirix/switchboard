package gateway

import (
	"context"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/child"
)

// historyKeep is how long the meter keeps its points (docs/portal.md, section 6k).
const historyKeep = 24 * time.Hour

// SessionUse is what a live session's server uses now.
type SessionUse struct {
	Session string `json:"session"`
	Project string `json:"project"`
	Memory  int64  `json:"memory"`
	// CPU is in cores, over the time since the meter's last sample.
	CPU float64 `json:"cpu"`
}

// UsePoint is what a project's servers used at one time.
type UsePoint struct {
	At       time.Time `json:"at"`
	Memory   int64     `json:"memory"`
	CPU      float64   `json:"cpu"`
	Sessions int       `json:"sessions"`
}

// meter keeps the last sample of each session and the history of each project.
type meter struct {
	mu      sync.Mutex
	cpu     map[string]cpuMark
	now     []SessionUse
	history map[string][]UsePoint
}

// cpuMark is a session's CPU time at a sample.
type cpuMark struct {
	at  time.Time
	cpu time.Duration
}

// Sample reads the use of every live server, and adds a point for each project. A server whose backend cannot read
// its use counts as a session with none.
func (s *Server) Sample() {
	at := s.opt.Now()
	points := map[string]UsePoint{}
	for _, pr := range s.Projects() {
		points[pr.Name] = UsePoint{At: at}
	}
	var now []SessionUse
	cpu := map[string]cpuMark{}
	marks := locked(&s.meter.mu, func() map[string]cpuMark { return s.meter.cpu })
	// The read of a server on a remote runner may take seconds, so it holds no lock that the portal waits for.
	for _, sess := range s.all() {
		proc := locked(&sess.mu, func() *child.Process { return sess.proc })
		if proc == nil {
			continue
		}
		pt := points[sess.project.Name]
		pt.Sessions++
		if u, err := s.opt.Usage(proc); err == nil {
			use := SessionUse{Session: sess.id, Project: sess.project.Name, Memory: u.Memory}
			if last, ok := marks[sess.id]; ok && at.After(last.at) {
				use.CPU = max(0, float64(u.CPU-last.cpu)/float64(at.Sub(last.at)))
			}
			cpu[sess.id] = cpuMark{at: at, cpu: u.CPU}
			now = append(now, use)
			pt.Memory += use.Memory
			pt.CPU += use.CPU
		}
		points[sess.project.Name] = pt
	}
	s.meter.mu.Lock()
	defer s.meter.mu.Unlock()
	s.meter.cpu, s.meter.now = cpu, now
	// Only the projects of now keep a history, so that the history of a removed project goes.
	history := make(map[string][]UsePoint, len(points))
	for name, pt := range points {
		h := s.meter.history[name]
		h = append(h, pt)
		i := 0
		for i < len(h) && at.Sub(h[i].At) > historyKeep {
			i++
		}
		history[name] = h[i:]
	}
	s.meter.history = history
}

// RunMeter samples every interval until ctx ends.
func (s *Server) RunMeter(ctx context.Context, every time.Duration) { tick(ctx, every, s.Sample) }

// Use gives what each live server used at the last sample.
func (s *Server) Use() []SessionUse {
	return locked(&s.meter.mu, func() []SessionUse { return append([]SessionUse{}, s.meter.now...) })
}

// UseHistory gives each project's points since a time, oldest first.
func (s *Server) UseHistory(since time.Time) map[string][]UsePoint {
	s.meter.mu.Lock()
	defer s.meter.mu.Unlock()
	out := map[string][]UsePoint{}
	for name, h := range s.meter.history {
		for i, pt := range h {
			if !pt.At.Before(since) {
				out[name] = append([]UsePoint{}, h[i:]...)
				break
			}
		}
	}
	return out
}
