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

// outLines is how many lines of a server wait while no stream takes them. Then the server waits on its output.
const outLines = 256

// serverIO is a server unit's standard input and output.
type serverIO struct {
	unit  *unit
	stdin io.WriteCloser
	// out has each whole line of the server's output. It is closed when the output ends.
	out chan []byte

	// inMu keeps the lines of two streams apart: an old stream may still write its last line.
	inMu sync.Mutex

	mu       sync.Mutex
	attached bool
	// orphan stops the unit when no stream takes it again within the grace.
	orphan *time.Timer
}

// readLines passes each whole line of r to out, then closes out.
func readLines(r io.Reader, out chan<- []byte) {
	defer close(out)
	_ = eachLine(r, func(line []byte) error {
		out <- line
		return nil
	})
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

// release marks the server as free. Unless a stream takes it within grace, stop runs.
func (s *serverIO) release(grace time.Duration, stop func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attached = false
	s.orphan = time.AfterFunc(grace, stop)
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
