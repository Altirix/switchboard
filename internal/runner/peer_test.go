package runner

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// dialAndRead connects to the socket, sends a line and gives what the runner answers before it closes.
func dialAndRead(t *testing.T, socket string) string {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(wait))
	_, _ = c.Write([]byte("{}\n"))
	b, _ := io.ReadAll(c)
	return string(b)
}

func TestTheRunnerAnswersTheSocketUser(t *testing.T) {
	t.Parallel()
	// Arrange
	e := newEnv(t)

	// Act
	got := dialAndRead(t, e.cfg.Socket)

	// Assert: a refusal of the empty request is an answer.
	if got == "" {
		t.Error("the runner did not answer its socket user")
	}
}

func TestTheRunnerClosesTheConnectionOfAnotherUser(t *testing.T) {
	t.Parallel()
	// Arrange: a listener that allows a user other than the test's own, as a server's unit is to the gateway.
	dir := shortDir(t)
	var lc net.ListenConfig
	inner, err := lc.Listen(context.Background(), "unix", filepath.Join(dir, "r.sock"))
	if err != nil {
		t.Fatal(err)
	}
	l := &peerListener{Listener: inner, uid: os.Getuid() + 1}
	t.Cleanup(func() { _ = l.Close() })
	srv := NewServer(Config{}, slog.New(slog.DiscardHandler))
	go func() { _ = srv.Serve(l) }()

	// Act
	got := dialAndRead(t, filepath.Join(dir, "r.sock"))

	// Assert
	if got != "" {
		t.Errorf("another user got the answer %q", got)
	}
}
