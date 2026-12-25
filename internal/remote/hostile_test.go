package remote

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/jsonrpc"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/testcmd"
)

// hostileRunner lets in a runner that serves h in place of the runner's API, as a runner that is taken over would,
// and gives the gateway's client of it.
func hostileRunner(t *testing.T, h http.Handler) *Client {
	t.Helper()
	gw, rn := net.Pipe()
	go func() {
		br := bufio.NewReader(rn)
		var w Welcome
		if writeJSONLine(rn, Hello{Name: "web", Token: token, Protocol: Protocol}) != nil || readJSONLine(br, &w) != nil {
			return
		}
		_ = serveLink(t.Context(), &bufConn{Conn: rn, r: br}, h)
	}()
	c, _, err := Accept(ctx(t), gw, func(Hello) error { return nil })
	must(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestGatewayDropsAServerLineOverTheLimitFromTheRunner(t *testing.T) {
	t.Parallel()
	after := `{"jsonrpc":"2.0","method":"notifications/after"}`
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+PathStart, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxLineBytes+1))
		_, _ = io.WriteString(w, "\n"+after+"\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	c := hostileRunner(t, mux)
	got := make(chan string, 1)

	s, err := c.Start(ctx(t), StartRequest{Kind: "web", Probe: true}, child.Spec{OnMessage: func(m jsonrpc.Message) { got <- m.Method }})
	must(t, err)
	t.Cleanup(func() { s.Lose() })

	select {
	case m := <-got:
		if m != "notifications/after" {
			t.Fatalf("message = %s, want the one after the long line", m)
		}
	case <-s.Done():
		t.Fatal("the server ended: the long line reached it")
	case <-ctx(t).Done():
		t.Fatal("no message after the long line")
	}
}

func TestRunnerDropsAnInputLineOverTheLimitFromTheGateway(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	hdr, err := json.Marshal(sessionReq("web"))
	must(t, err)
	bodyR, bodyW := io.Pipe()
	t.Cleanup(func() { _ = bodyW.Close() })
	go func() {
		_, _ = bodyW.Write(bytes.Repeat([]byte("x"), maxLineBytes+1))
		_, _ = io.WriteString(bodyW, "\n"+`{"jsonrpc":"2.0","id":7,"method":"ping"}`+"\n")
	}()
	req, err := http.NewRequestWithContext(ctx(t), http.MethodPost, "http://runner"+PathStart, bodyR)
	must(t, err)
	req.Header.Set(HeaderStart, string(hdr))

	resp, err := r.client.cc.RoundTrip(req)
	must(t, err)
	defer func() { _ = resp.Body.Close() }()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')

	if err != nil || !strings.Contains(line, `"id":7`) {
		t.Fatalf("first line = %.80q, %v: want the answer to the line after the long one", line, err)
	}
}

func TestAcceptGivesTheHelloWithoutTheToken(t *testing.T) {
	t.Parallel()
	gw, rn := net.Pipe()
	go func() {
		_ = writeJSONLine(rn, Hello{Name: "web", Token: token, Protocol: Protocol})
		_, _ = io.Copy(io.Discard, rn) // The refusal.
	}()
	t.Cleanup(func() { _ = rn.Close() })
	var checked string

	_, h, err := Accept(ctx(t), gw, func(h Hello) error {
		checked = h.Token
		return errors.New("refused for the test")
	})

	if !errors.Is(err, ErrRefused) || checked != token {
		t.Fatalf("Accept = %v, check got %q: want the check to see the token", err, checked)
	}
	if h.Name != "web" || h.Token != "" {
		t.Fatalf("Hello = %+v, want its name and no token", h)
	}
}

func TestLogStreamKeepsASidecarLineOfControlCharacters(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *Config) {
		k := c.Kinds["web"]
		k.Sidecars = map[string]runner.Sidecar{"noise": {
			Command: testcmd.Command(t, "exit", "0", strings.Repeat("\x01", maxSidecarLine)+"\nafter"),
			Ready:   "start",
		}}
		c.Kinds["web"] = k
	})
	lines, _, err := r.client.Logs(ctx(t), sessionReq("web"))
	must(t, err)
	_, err = r.start(sessionReq("web"))
	must(t, err)

	var got []string
	for l := range lines {
		if got = append(got, l.Line); l.Line == "after" {
			break
		}
	}

	if len(got) != 2 || got[0] != strings.Repeat("\x01", maxSidecarLine) {
		t.Fatalf("lines = %.40q, want the long line, then the next one", got)
	}
}

func TestRunnersRefusalCannotForgeALogLine(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+PathSignal, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no\n{\"level\":\"ERROR\",\"msg\":\"forged\"}", http.StatusNotFound)
	})
	c := hostileRunner(t, mux)

	err := c.Signal(ctx(t), "switchboard-s1.service", "TERM")

	if err == nil || strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("err = %q, want the refusal on one line", err)
	}
}

// The unit of session "relay" would have the name of the relay's service. The runner must not take that name for a unit
// of its own, or the gateway could stop the service through it.
func TestASessionWhoseUnitWouldBeAServiceOfTheHostIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	for _, id := range []string{"gateway", "Relay", "runner"} {
		req := sessionReq("web")
		req.Session = id

		if _, err := r.start(req); err == nil || !strings.Contains(err.Error(), "is not valid") {
			t.Errorf("session %s: err = %v", id, err)
		}
	}
}

// A unit can leave a link in a session's folder that the runner could not delete. The next session of that id must not
// give the link's target to the units' group.
func TestASessionsFolderThatIsALinkIsRefused(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	target := filepath.Join(r.cfg.StateDir, "private")
	dir := filepath.Join(r.cfg.StateDir, "sessions", "S1")
	must(t, errors.Join(os.MkdirAll(target, 0o700), os.MkdirAll(dir, 0o700)))
	must(t, os.Symlink(target, filepath.Join(dir, "work")))

	_, err := r.agent.newSession(sessionReq("web"))

	fi, statErr := os.Stat(target)
	must(t, statErr)
	if err == nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("err = %v, the link's target has mode %v", err, fi.Mode().Perm())
	}
}
