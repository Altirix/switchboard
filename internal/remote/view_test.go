package remote

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// displayRig is a runner whose kind has the sidecar "display": the test display, on its socket.
func displayRig(t *testing.T) *rig {
	t.Helper()
	return newRig(t, func(c *Config) {
		k := c.Kinds["web"]
		k.Sidecars = map[string]runner.Sidecar{"display": {
			Command: []string{os.Args[0]},
			Env:     map[string]string{testmcp.EnvVar: testmcp.ModeDisplay, testmcp.SocketVar: "{sidecar.display.socket}"},
		}}
		c.Kinds["web"] = k
	})
}

func TestViewCarriesAConnectionToTheSessionsSidecar(t *testing.T) {
	t.Parallel()
	r := displayRig(t)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	conn, err := r.client.View(ctx(t), "S1", "display")
	must(t, err)
	defer func() { _ = conn.Close() }()
	_, err = io.WriteString(conn, "GET /websockify HTTP/1.1\r\nHost: display\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nping")
	must(t, err)

	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	must(t, err)
	if !strings.Contains(status, "101") {
		t.Fatalf("status = %q, want the sidecar's upgrade", status)
	}
	for {
		line, err := br.ReadString('\n')
		must(t, err)
		if line == "\r\n" {
			break
		}
	}
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"ping", "pong", "done"} {
		if word != "ping" {
			_, err = io.WriteString(conn, word)
			must(t, err)
		}
		got := make([]byte, len(word))
		if _, err := io.ReadFull(br, got); err != nil || string(got) != word {
			t.Fatalf("echo = %q, %v, want %q", got, err, word)
		}
	}
}

func TestViewThatTheCallerCancelsIsAnError(t *testing.T) {
	t.Parallel()
	r := displayRig(t)
	c, cancel := context.WithCancel(ctx(t))
	cancel()

	_, err := r.client.View(c, "S1", "display")

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the cancel", err)
	}
}

func TestViewOfASessionThatDoesNotRunIsRefused(t *testing.T) {
	t.Parallel()
	r := displayRig(t)

	_, err := r.client.View(ctx(t), "S9", "display")

	if err == nil || !strings.Contains(err.Error(), "does not run on this runner") {
		t.Fatalf("err = %v", err)
	}
}

func TestViewOfASidecarThatTheKindDoesNotHaveIsRefused(t *testing.T) {
	t.Parallel()
	r := displayRig(t)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)

	_, err = r.client.View(ctx(t), "S1", "audio")

	if err == nil || !strings.Contains(err.Error(), "has no sidecar audio") {
		t.Fatalf("err = %v", err)
	}
}

func TestViewOfASidecarThatDoesNotListenIsAnError(t *testing.T) {
	t.Parallel()
	r := displayRig(t)
	p, err := r.start(sessionReq("web"))
	must(t, err)
	whoami(t, p)
	must(t, r.client.End(ctx(t), EndRequest{Session: "S1", Remove: false}))

	_, err = r.client.View(ctx(t), "S1", "display")

	if err == nil || !strings.Contains(err.Error(), "sidecar display of session S1") {
		t.Fatalf("err = %v", err)
	}
}

func TestBadViewRequestIsRefused(t *testing.T) {
	t.Parallel()
	for name, b := range map[string]string{
		"not JSON":         `{`,
		"no session":       `{"sidecar":"display"}`,
		"bad sidecar":      `{"session":"S1","sidecar":"../x"}`,
		"an unknown field": `{"session":"S1","sidecar":"display","path":"/tmp/x.sock"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseView([]byte(b))

			if err == nil {
				t.Fatalf("ParseView(%s) gave no error", b)
			}
		})
	}
}

// silentSidecar starts the session S1 and listens in the place of its sidecar display. It gives the listener.
func silentSidecar(t *testing.T, r *rig) net.Listener {
	t.Helper()
	s, err := r.agent.newSession(sessionReq("web"))
	must(t, err)
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx(t), "unix", runner.SocketPath(s.sockets, "display"))
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// A unit of the session can write in the folder of the sockets. The runner dials as root, so a link there must not
// lead it to a socket of the host, such as systemd's.
func TestViewDoesNotFollowALinkInPlaceOfTheSidecarsSocket(t *testing.T) {
	t.Parallel()
	r := displayRig(t)
	s, err := r.agent.newSession(sessionReq("web"))
	must(t, err)
	host := filepath.Join(shortDir(t), "host.sock")
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx(t), "unix", host)
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	must(t, os.Symlink(host, runner.SocketPath(s.sockets, "display")))

	conn, err := r.client.View(ctx(t), "S1", "display")

	if err == nil {
		_ = conn.Close()
		t.Fatal("the runner dialled the socket of the host through a link")
	}
}

func TestAViewThatTheGatewayClosesLeavesNoConnectionToASilentSidecar(t *testing.T) {
	t.Parallel()
	r := displayRig(t)
	ln := silentSidecar(t, r)
	conn, err := r.client.View(ctx(t), "S1", "display")
	must(t, err)
	sock, err := ln.Accept()
	must(t, err)
	t.Cleanup(func() { _ = sock.Close() })

	must(t, conn.Close())

	// The sidecar reads the end, but writes nothing and does not close. Only a full close of the runner's side fails an
	// empty write: a half close does not.
	waitFor(t, "the runner to close its connection to the sidecar", func() bool {
		_, err := sock.Write(nil)
		return err != nil
	})
}
