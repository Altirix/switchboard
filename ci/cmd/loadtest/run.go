package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// project is the name of the kind, and so of the project, that takes the load.
const project = "load"

const initBody = `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
	`"capabilities":{},"clientInfo":{"name":"loadtest","version":"1"}}}`

// target is the gateway under load and a client of it.
type target struct {
	srv    *gateway.Server
	url    string
	state  string
	client *http.Client
}

// start runs a gateway on a free port of 127.0.0.1. stop ends it and removes its state folder.
func start(ctx context.Context, cfg config) (*target, func(), error) {
	state, err := os.MkdirTemp("", "loadtest-")
	if err != nil {
		return nil, nil, err
	}
	stop := func() { _ = os.RemoveAll(state) }
	self, err := os.Executable()
	if err != nil {
		stop()
		return nil, nil, err
	}
	gcfg, err := gateway.ParseConfig(fmt.Appendf(nil, `{"listen":"127.0.0.1:0","stateDir":%q,"kinds":{%q:%s}}`,
		state, project, withServer(cfg.Kind, self)))
	if err != nil {
		stop()
		return nil, nil, err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	srv, err := gateway.New(gcfg, gateway.Options{Log: log})
	if err == nil {
		err = srv.Probe(ctx)
	}
	if err != nil {
		stop()
		return nil, nil, err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		srv.Shutdown()
		stop()
		return nil, nil, err
	}
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: cfg.Workers}}
	t := &target{srv: srv, url: "http://" + ln.Addr().String() + "/" + project + "/mcp", state: state, client: client}
	return t, func() {
		client.CloseIdleConnections()
		_ = hs.Close()
		srv.Shutdown()
		stop()
	}, nil
}

// withServer adds the fake server to the kind of the config.
func withServer(kind []byte, self string) []byte {
	server := fmt.Appendf(nil, `"server":{"command":[%q],"env":{%q:%q}},`, self, testmcp.EnvVar, testmcp.ModeServe)
	i := bytes.IndexByte(kind, '{')
	return append(append(append([]byte{}, kind[:i+1]...), server...), kind[i+1:]...)
}

// answer is one reply, read in full.
type answer struct {
	status int
	sid    string
	msgs   []jsonrpc.Message
}

func (t *target) send(ctx context.Context, method, sid, body string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, method, t.url, bytes.NewBufferString(body))
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sid != "" {
		req.Header.Set(gateway.HeaderSession, sid)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		return answer{}, err
	}
	a := answer{status: resp.StatusCode, sid: resp.Header.Get(gateway.HeaderSession)}
	if buf.Len() > 0 && resp.Header.Get("Content-Type") == "application/json" {
		a.msgs, _, err = jsonrpc.Parse(buf.Bytes())
	}
	return a, err
}

// errorCode gives the code of a one-message error reply, or 0.
func (a answer) errorCode() int {
	if len(a.msgs) != 1 || a.msgs[0].Error == nil {
		return 0
	}
	return a.msgs[0].Error.Code
}

// Outcomes of a request. Only "unexpected" fails the run.
const (
	outOK         = "ok"
	outRefused    = "refused at the cap or in the drain"
	outEnded      = "session ended under the client"
	outCancelled  = "cancelled by the client"
	outDeleted    = "deleted by the client"
	outDropped    = "dropped by the client"
	outUnexpected = "unexpected"
)

// stats collects the outcomes and the latencies of the echo calls.
type stats struct {
	mu        sync.Mutex
	outcomes  map[string]int
	latencies []time.Duration
	examples  []string
	opened    int
}

func (s *stats) add(outcome string) {
	s.mu.Lock()
	s.outcomes[outcome]++
	s.mu.Unlock()
}

// unexpected records a reply that the gateway must never give, with an example for the report.
func (s *stats) unexpected(what string, a answer, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outcomes[outUnexpected]++
	if len(s.examples) < 10 {
		detail := fmt.Sprintf("%d messages", len(a.msgs))
		if code := a.errorCode(); code != 0 {
			detail = fmt.Sprintf("JSON-RPC error %d %q", code, a.msgs[0].Error.Message)
		}
		s.examples = append(s.examples, fmt.Sprintf("%s: status %d, %s, %v", what, a.status, detail, err))
	}
}

func (s *stats) latency(d time.Duration) {
	s.mu.Lock()
	s.latencies = append(s.latencies, d)
	s.mu.Unlock()
}

// endedUnder reports whether a reply says that the session ended, as an eviction or a drain does.
func endedUnder(a answer) bool {
	return a.status == http.StatusNotFound || a.errorCode() == gateway.CodeSessionEnding
}

// stopped reports whether err comes from the end of the run, not from the gateway.
func stopped(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() != nil
}

var errNoSession = errors.New("no session id")
