package remote

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/runner"
)

// This file is the runner's API: the units that it starts, and the requests of the gateway.

// unit is a transient systemd unit that the runner started.
type unit struct {
	a    *Agent
	name string
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

// startUnit runs systemd-run for spec. With withStdin, it gives the unit's standard input; else the unit reads
// nothing. The unit is the runner's until it ends.
func (a *Agent) startUnit(session string, spec runner.UnitSpec, withStdin bool, stdout, stderr io.Writer) (*unit, io.WriteCloser, error) {
	if !a.claim(spec.Unit, session) {
		return nil, nil, fmt.Errorf("unit %s runs already", spec.Unit)
	}
	//nolint:gosec,noctx // G204: the arguments come from the runner's own config. The unit outlives the request.
	cmd := exec.Command(a.cfg.SystemdRun, runner.UnitArgs(spec)...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	var stdin io.WriteCloser
	var err error
	if withStdin {
		stdin, err = cmd.StdinPipe()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		a.unclaim(spec.Unit)
		return nil, nil, fmt.Errorf("systemd-run: %w", err)
	}
	u := &unit{a: a, name: spec.Unit, cmd: cmd, done: make(chan struct{})}
	a.log.Info("unit start", "unit", spec.Unit)
	go func() {
		u.err = cmd.Wait()
		a.unclaim(spec.Unit)
		a.log.Info("unit end", "unit", spec.Unit, "result", fmt.Sprint(u.err))
		close(u.done)
	}()
	return u, stdin, nil
}

func (u *unit) Done() <-chan struct{} { return u.done }
func (u *unit) Err() error            { return u.err }

// Signal sends SIGTERM, or SIGKILL with kill, to the unit.
func (u *unit) Signal(kill bool) {
	sig := "TERM"
	if kill {
		sig = "KILL"
	}
	if err := u.a.kill(u.name, sig); err != nil {
		u.a.log.Warn("cannot signal the unit", "unit", u.name, "error", err.Error())
	}
}

// ownUnit is a unit that the runner started: the name that it gave the unit, and the session that the unit belongs to.
type ownUnit struct {
	name, session string
}

func (a *Agent) claim(unit, session string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.units[unit]; ok {
		return false
	}
	a.units[unit] = ownUnit{name: unit, session: session}
	return true
}

func (a *Agent) unclaim(unit string) {
	a.mu.Lock()
	delete(a.units, unit)
	a.mu.Unlock()
}

// own gives the runner's own name of a unit that runs now and that this runner started. A name that the gateway sent
// is used only through it.
func (a *Agent) own(unit string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	u, ok := a.units[unit]
	return u.name, ok
}

// kill sends a signal to a unit that this runner started.
func (a *Agent) kill(name, sig string) error {
	unit, ok := a.own(name)
	if !ok {
		return errNoUnit
	}
	//nolint:gosec,noctx // G204: the unit is one that this runner started, and the signal is from a fixed list.
	out, err := exec.Command(a.cfg.Systemctl, "kill", "--signal=SIG"+sig, "--", unit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl kill: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// stopUnit stops a unit without waiting, such as when its stream ends before the unit.
func (a *Agent) stopUnit(name string) {
	unit, ok := a.own(name)
	if !ok {
		return
	}
	//nolint:gosec,noctx // G204: the unit is one that this runner started. --no-block returns at once.
	if out, err := exec.Command(a.cfg.Systemctl, "stop", "--no-block", "--", unit).CombinedOutput(); err != nil {
		a.log.Warn("cannot stop the unit", "unit", unit, "error", err.Error(), "output", strings.TrimSpace(string(out)))
	}
}

// serverUnit is the unit of a session's server, or of a kind's probe. Its name comes from the runner's session, not
// from the request.
func serverUnit(s *session, probe bool) string {
	if probe {
		return "switchboard-" + s.id + ".service" // switchboard-probe-<kind>[_<endpoint>].service
	}
	return runner.SessionUnit(s.id)
}

// start starts a session's server, after its sidecars, and carries its standard input and output on the stream.
func (a *Agent) start(w http.ResponseWriter, r *http.Request) {
	req, err := ParseStart([]byte(r.Header.Get(HeaderStart)))
	if err != nil {
		a.refuse(w, http.StatusBadRequest, err)
		return
	}
	s, err := a.newSession(req)
	if err != nil {
		a.refuse(w, http.StatusBadRequest, err)
		return
	}
	limits := Clamp(mustCap(s.k), req.Limits)
	if req.Probe {
		// A probe is one server: its sidecars and folders go when it ends.
		defer a.endSession(s.id, true, req.Grace)
	}
	if err := a.startSidecars(r.Context(), s, req, limits); err != nil {
		a.refuse(w, http.StatusServiceUnavailable, err)
		return
	}
	argv, env := command(s.server.Command, s.server.Env, s.expand(), s.vars(req.Client, req.Probe))
	stdout, out := io.Pipe()
	name := serverUnit(s, req.Probe)
	u, stdin, err := a.startUnit(s.id, a.unitSpec(s, name, limits, req.Grace, argv, env), true, out,
		&lineWriter{emit: func(line string) { a.log.Info("unit stderr", "unit", name, "line", line) }})
	if err != nil {
		a.refuse(w, http.StatusConflict, err)
		return
	}
	sio := &serverIO{unit: u, stdin: stdin, out: make(chan []byte, outLines)}
	go readLines(stdout, sio.out)
	go func() {
		<-u.done // Wait has copied all of the output.
		// The server goes first: once the gateway sees the output end, no stream can take the server again.
		a.mu.Lock()
		if a.servers[s.id] == sio {
			delete(a.servers, s.id)
		}
		a.mu.Unlock()
		_ = out.Close()
	}()
	grace := time.Duration(a.cfg.ReconnectGrace)
	if req.Probe {
		grace = 0 // Nobody takes a probe again.
	} else {
		a.mu.Lock()
		a.servers[s.id] = sio
		a.mu.Unlock()
	}
	sio.take()
	a.serveIO(w, r, sio, grace)
}

// serveIO carries a server on a stream. When the stream breaks, the server waits for the grace for a new stream.
func (a *Agent) serveIO(w http.ResponseWriter, r *http.Request, sio *serverIO, grace time.Duration) {
	if sio.serve(w, r) {
		a.log.Warn("a server's stream broke; the server waits for a new one", "unit", sio.unit.name, "grace", grace.String())
		sio.release(grace, func() { a.stopUnit(sio.unit.name) })
		return
	}
	<-sio.unit.done
}

// attach takes a server that waits after its stream broke, on a new stream.
func (a *Agent) attach(w http.ResponseWriter, r *http.Request) {
	req, err := ParseStart([]byte(r.Header.Get(HeaderStart)))
	if err == nil && req.Probe {
		err = errors.New("a probe cannot be taken again")
	}
	if err != nil {
		a.refuse(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	sio := a.servers[req.Session]
	s := a.sessions[req.Session]
	a.mu.Unlock()
	switch {
	case sio == nil || s == nil || s.kind != req.Kind || s.project != req.Project:
		a.refuse(w, http.StatusNotFound, errors.New("the session has no server on this runner"))
		return
	case !sio.take():
		a.refuse(w, http.StatusConflict, errors.New("a stream has the server already"))
		return
	}
	a.serveIO(w, r, sio, time.Duration(a.cfg.ReconnectGrace))
}

// mustCap gives a kind's cap. The config check parsed it.
func mustCap(k Kind) runner.Limits {
	c, _ := k.cap()
	return c
}

// signal sends a signal to a unit that the runner started.
func (a *Agent) signal(w http.ResponseWriter, r *http.Request) {
	var req SignalRequest
	if err := decodeBody(r, &req); err != nil {
		a.refuse(w, http.StatusBadRequest, err)
		return
	}
	if !slices.Contains(runner.Signals, req.Signal) {
		a.refuse(w, http.StatusBadRequest, fmt.Errorf("signal %q: use TERM or KILL", req.Signal))
		return
	}
	if err := a.kill(req.Unit, req.Signal); err != nil {
		a.refuse(w, http.StatusNotFound, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// end stops a session's sidecars, and with Remove deletes its folders.
func (a *Agent) end(w http.ResponseWriter, r *http.Request) {
	var req EndRequest
	if err := decodeBody(r, &req); err != nil || !sessionRE.MatchString(req.Session) {
		a.refuse(w, http.StatusBadRequest, errors.Join(err, errors.New("a session id is required")))
		return
	}
	a.endSession(req.Session, req.Remove, endGrace)
	w.WriteHeader(http.StatusNoContent)
}

// endGrace is how long a sidecar has to stop at the end of its session.
const endGrace = 10 * time.Second

// Usage is the answer of PathUsage.
type Usage struct {
	Memory int64         `json:"memory"`
	CPU    time.Duration `json:"cpu"`
}

// usage gives the memory and CPU of a unit that the runner started.
func (a *Agent) usage(w http.ResponseWriter, r *http.Request) {
	name, ok := a.own(r.URL.Query().Get("unit"))
	if !ok {
		a.refuse(w, http.StatusNotFound, errNoUnit)
		return
	}
	u, err := child.CgroupUsage(filepath.Join(a.CgroupRoot, name))
	if err != nil {
		a.refuse(w, http.StatusServiceUnavailable, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Usage{Memory: u.Memory, CPU: u.CPU})
}

// logs streams the lines of a session's sidecars until the session ends or the gateway closes the stream.
func (a *Agent) logs(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	var req StartRequest
	if err == nil {
		req, err = ParseStart(b)
	}
	if err == nil && req.Probe {
		err = errors.New("a probe has no log stream")
	}
	var s *session
	if err == nil {
		s, err = a.newSession(req)
	}
	if err != nil {
		a.refuse(w, http.StatusBadRequest, err)
		return
	}
	lines, cancel := s.subscribe()
	defer cancel()
	rc := http.NewResponseController(w)
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	for {
		select {
		case l := <-lines:
			if writeJSONLine(w, l) != nil || rc.Flush() != nil {
				return
			}
		case <-s.ended:
			return
		case <-r.Context().Done():
			return
		}
	}
}

// maxBody bounds the body of a small request.
const maxBody = 1 << 16

// decodeBody reads a small JSON body strictly.
func decodeBody(r *http.Request, v any) error {
	d := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	d.DisallowUnknownFields()
	return d.Decode(v)
}
