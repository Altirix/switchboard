package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestTheEdgeServesUntilItsContextEnds starts the role with a loopback listener for the probe, and asks it.
func TestTheEdgeServesUntilItsContextEnds(t *testing.T) {
	t.Parallel()
	path := writeJSON(t, map[string]any{
		"listeners": map[string]any{"probe": map[string]any{"address": "127.0.0.1:0", "client": "probe"}},
		"metrics":   "127.0.0.1:0",
		"servers":   map[string]any{"time": map[string]any{"url": "http://127.0.0.1:1/mcp"}},
		"paths":     map[string]any{"/time/mcp": map[string]any{"servers": []string{"time"}}},
	})
	ctx, stop := context.WithCancel(t.Context())
	logR, logW := io.Pipe()
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, []string{"edge", "-config", path}, io.Discard, logW)
		_ = logW.Close()
	}()
	addresses := map[string]string{}
	dec := json.NewDecoder(logR)
	for len(addresses) < 2 {
		var line struct {
			Listener string `json:"listener"`
			Address  string `json:"address"`
		}
		if err := dec.Decode(&line); err != nil {
			t.Fatal(err)
		}
		addresses[line.Listener] = line.Address
	}
	go func() { _, _ = io.Copy(io.Discard, logR) }()

	ping := fetch(t, http.MethodPost, "http://"+addresses["probe"]+"/time/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	metrics := fetch(t, http.MethodGet, "http://"+addresses["metrics"]+"/metrics", "")
	stop()

	if ping != `{"jsonrpc":"2.0","id":1,"result":{}}` || !strings.Contains(metrics, "switchboard_edge_calls_total") {
		t.Errorf("ping gave %s, and the metrics are %s", ping, metrics)
	}
	select {
	case got := <-code:
		if got != 0 {
			t.Errorf("the role ended with %d, want 0", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the role did not end")
	}
}

func fetch(t *testing.T, method, url, body string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTheEdgeDoesNotStartWithoutItsSockets(t *testing.T) {
	t.Parallel()
	taken := httptest.NewServer(http.NotFoundHandler())
	defer taken.Close()
	for name, address := range map[string]string{"systemd": "systemd", "a taken port": taken.Listener.Addr().String()} {
		path := writeJSON(t, map[string]any{
			"listeners": map[string]any{"mcp": map[string]any{"address": address}},
			"servers":   map[string]any{"time": map[string]any{"url": "http://127.0.0.1:1/mcp"}},
			"paths":     map[string]any{"/time/mcp": map[string]any{"servers": []string{"time"}}},
		})
		var log bytes.Buffer

		code := run(t.Context(), []string{"edge", "-config", path}, io.Discard, &log)

		if code != 1 || !strings.Contains(log.String(), "mcp") {
			t.Errorf("%s: the role ended with %d and logged %s", name, code, log.String())
		}
	}
}

func TestSystemdListenersFindsEachSocketByName(t *testing.T) {
	t.Parallel()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	env := func(pid, fds, names string) func(string) string {
		return func(k string) string {
			return map[string]string{"LISTEN_PID": pid, "LISTEN_FDS": fds, "LISTEN_FDNAMES": names}[k]
		}
	}
	pid := os.Getpid()

	// The function closes the file descriptor that it gets, as the one of systemd, so it gets a copy.
	got, err := systemdListeners(env(strconv.Itoa(pid), "1", "mcp"), pid, dup(t, f))
	other, otherErr := systemdListeners(env("1", "1", "mcp"), pid, 3)
	_, badErr := systemdListeners(env(strconv.Itoa(pid), "2", "mcp"), pid, 3)

	if err != nil || got["mcp"] == nil || got["mcp"].Addr().String() != ln.Addr().String() {
		t.Errorf("the sockets are %v, %v", got, err)
	}
	if got["mcp"] != nil {
		_ = got["mcp"].Close()
	}
	if otherErr != nil || len(other) != 0 {
		t.Errorf("the sockets of another process gave %v, %v", other, otherErr)
	}
	if badErr == nil {
		t.Error("two sockets with one name gave no error")
	}
}

// dup copies the file descriptor of f.
func dup(t *testing.T, f *os.File) int {
	t.Helper()
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	return fd
}
