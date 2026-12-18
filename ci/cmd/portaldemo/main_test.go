package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	renderIfChild()
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

func get(t *testing.T, url string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-User", "owner")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, %v", url, resp.StatusCode, err)
	}
	return string(b)
}

func TestDemo(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	addr := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, "127.0.0.1:0", func(a string) { addr <- a }) }()
	var base string
	select {
	case a := <-addr:
		base = "http://" + a
	case err := <-done:
		t.Fatalf("run ended before ready: %v", err)
	}
	for path, want := range map[string]string{
		"/local/projects":     "controller",
		"/local/sessions":     "Demo Agent",
		"/local/samples":      "firmware-1.2.bin",
		"/local/units":        "Held",
		"/local/views/screen": "Open display",
	} {
		if body := get(t, base+path); !strings.Contains(body, want) {
			t.Errorf("%s does not hold %q", path, want)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run = %v", err)
	}
}

func TestCLI(t *testing.T) {
	t.Parallel()
	var out, errOut bytes.Buffer
	if code := cli(t.Context(), []string{"-nope"}, &out, &errOut); code != 2 {
		t.Errorf("a bad flag gives %d", code)
	}
	if code := cli(t.Context(), []string{"-listen", "not an address"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "portaldemo:") {
		t.Errorf("a bad address gives %d: %s", code, errOut.String())
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	w := &signalWriter{ready: make(chan struct{})}
	go func() { done <- cli(ctx, []string{"-listen", "127.0.0.1:0"}, w, &errOut) }()
	select {
	case <-w.ready:
	case code := <-done:
		t.Fatalf("cli ended before ready: %d", code)
	}
	cancel()
	if code := <-done; code != 0 || !strings.Contains(w.String(), "portal ready on http://127.0.0.1:") {
		t.Errorf("cli = %d, %q", code, w.String())
	}
}

// signalWriter closes ready on its first write.
type signalWriter struct {
	bytes.Buffer
	ready chan struct{}
}

func (w *signalWriter) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	close(w.ready)
	return n, err
}

func TestStoppedBeforeTheProbe(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, "127.0.0.1:0", func(string) {}); err == nil {
		t.Error("want an error")
	}
}

func TestPortInUse(t *testing.T) {
	t.Parallel()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := run(t.Context(), ln.Addr().String(), func(string) {}); err == nil {
		t.Error("want an error")
	}
}

func TestSendAndSeedErrors(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rpc-error/mcp":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":0,"error":{"code":-1,"message":"no"}}`)
		default:
			http.Error(w, "refused", http.StatusInternalServerError)
		}
	}))
	defer ts.Close()
	ctx := t.Context()
	if _, err := send(ctx, http.MethodGet, ts.URL+"/x", "", nil); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("a status of 500 = %v", err)
	}
	if _, err := send(ctx, "BAD METHOD", ts.URL, "", nil); err == nil {
		t.Error("a bad method must fail")
	}
	if _, err := send(ctx, http.MethodGet, "http://127.0.0.1:1/", "", nil); err == nil {
		t.Error("a closed port must fail")
	}
	if err := session(ctx, ts.URL+"/rpc-error/mcp", false); err == nil {
		t.Error("an initialize error must fail")
	}
	if err := seed(ctx, t.TempDir(), ts.URL, ts.URL); err == nil {
		t.Error("a refused project must fail")
	}
}
