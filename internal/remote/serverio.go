package remote

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// This file is a server's standard input and output on the runner. They outlive one stream: when a stream breaks,
// such as when the connection drops, the server goes on for the grace, and a new stream can take it again.

// maxLineBytes is the longest line of a server that the runner passes on: the gateway's own limit.
const maxLineBytes = 16 << 20

// outLines is how many lines of a server wait while no stream takes them, with at most maxLineBytes in all. Then the
// server waits on its output.
const outLines = 256

// serverIO is a server unit's standard input and output.
type serverIO struct {
	unit  *unit
	stdin io.WriteCloser
	// out has each whole line of the server's output. put fills it, and each receiver calls took. It is closed when the
	// output ends.
	out chan []byte

	// inMu keeps the lines of two streams apart: an old stream may still write its last line.
	inMu sync.Mutex

	mu       sync.Mutex
	attached bool
	// held is the size of the lines that wait in out. room tells put that it went down.
	held int
	room *sync.Cond
	// orphan stops the unit when no stream takes it again within the grace.
	orphan *time.Timer
}

// eachLine calls fn with each whole line of r, its end included, until r ends or fn fails. A line longer than
// maxLineBytes goes, all of it: the other side would refuse it, and it is never held whole. So a peer that sends no
// line end cannot fill the memory. A part of a line at the end of r is dropped. It gives nil when r ends, else the
// error of r or of fn. fn may keep the line.
func eachLine(r io.Reader, fn func(line []byte) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	tooLong := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !tooLong {
			line = append(line, chunk...)
		}
		if len(line) > maxLineBytes {
			line, tooLong = nil, true
		}
		switch {
		case err == nil:
			if !tooLong {
				if err := fn(line); err != nil {
					return err
				}
			}
			line, tooLong = nil, false
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF):
			return nil
		default:
			return err
		}
	}
}

// newServerIO gives the input and output of a server that a stream has.
func newServerIO(u *unit, stdin io.WriteCloser) *serverIO {
	s := &serverIO{unit: u, stdin: stdin, out: make(chan []byte, outLines), attached: true}
	s.room = sync.NewCond(&s.mu)
	return s
}

// put passes a line of the server to out, once there is room for it. One line always has room.
func (s *serverIO) put(line []byte) error {
	s.mu.Lock()
	for s.held > 0 && s.held+len(line) > maxLineBytes {
		s.room.Wait()
	}
	s.held += len(line)
	s.mu.Unlock()
	s.out <- line
	return nil
}

// took makes room for the next lines, after a line was received from out.
func (s *serverIO) took(line []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held -= len(line)
	s.room.Signal()
}

// take marks the server as taken by a stream. It reports false when a stream has it already.
func (s *serverIO) take() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attached {
		return false
	}
	s.attached = true
	if s.orphan != nil {
		s.orphan.Stop()
		s.orphan = nil
	}
	return true
}

// release marks the server as free. Unless a stream takes it within grace, the server ends. With no grace, the caller
// ends it.
func (s *serverIO) release(grace time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attached = false
	if grace > 0 {
		s.orphan = time.AfterFunc(grace, s.end)
	}
}

// end stops the server's unit, and waits for its end. When no stream has the server, none can take it from now on, and
// the rest of its output goes.
func (s *serverIO) end() {
	if s.take() {
		go func() {
			for line := range s.out {
				s.took(line)
			}
		}()
	}
	s.unit.stop()
}

// serve carries the server's input and output on one stream, until the server's output ends or the stream breaks.
// It reports whether the stream broke while the server ran.
func (s *serverIO) serve(w http.ResponseWriter, r *http.Request) (broke bool) {
	rc := http.NewResponseController(w)
	w.Header().Set(HeaderUnit, s.unit.name)
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	go s.input(r.Body)
	for {
		select {
		case line, ok := <-s.out:
			if !ok {
				return false
			}
			s.took(line)
			if _, err := w.Write(line); err != nil || rc.Flush() != nil {
				return true
			}
		case <-r.Context().Done():
			return true
		}
	}
}

// input passes each whole line of the stream to the server. The end of the stream's body closes the server's input:
// the gateway closed it. A broken stream leaves the input open, and drops the part of a line that it holds.
func (s *serverIO) input(body io.Reader) {
	err := eachLine(body, func(line []byte) error {
		s.inMu.Lock()
		defer s.inMu.Unlock()
		_, err := s.stdin.Write(line)
		return err
	})
	if err == nil {
		_ = s.stdin.Close()
	}
}
