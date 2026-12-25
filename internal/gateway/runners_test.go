package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runner"
	"github.com/Altirix/switchboard/internal/runnertest"
	"github.com/Altirix/switchboard/internal/testmcp"
)

// runnerToken is the token of the runner "web" in the tests.
const runnerToken = "runner-token-0123456789abcdef-0123456789"

// remoteEnv is a gateway whose kind "p" runs on the remote runner "web", and its runner's listener. The kind's
// config is kind, as JSON.
type remoteEnv struct {
	*env
	ln  net.Listener
	log *lockedLog
}

func newRemoteEnv(t *testing.T, kind string) *remoteEnv {
	t.Helper()
	dir := shortDir(t)
	tokenFile := filepath.Join(dir, "token")
	writeFile(t, tokenFile, runnerToken+"\n")
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	must(t, err)
	log := &lockedLog{}
	e := newEnv(t, func(c *Config, o *Options) {
		cfg, err := ParseConfig([]byte(`{"listen":"127.0.0.1:0","stateDir":` + quote(filepath.Join(dir, "gw")) + `,
			"kinds":{"p":` + kind + `},
			"runners":{"listen":"127.0.0.1:0","insecure":true,"remote":{"web":{"tokenFile":` + quote(tokenFile) + `,"kinds":["p"]}}}}`))
		must(t, err)
		*c = cfg
		o.Log = slog.New(slog.NewTextHandler(log, nil))
	})
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		_ = e.srv.ServeRunners(ctx, ln)
		close(served)
	}()
	t.Cleanup(func() {
		cancel()
		<-served
	})
	return &remoteEnv{env: e, ln: ln, log: log}
}

// runnerConfig is the config of a runner "web" that dials the env's listener, with the kind "p" of the test server.
func (e *remoteEnv) runnerConfig(t *testing.T) remote.Config {
	t.Helper()
	dir := shortDir(t)
	fake := filepath.Join(dir, "fake")
	must(t, os.MkdirAll(fake, 0o700))
	tokenFile := filepath.Join(dir, "token")
	writeFile(t, tokenFile, runnerToken)
	return remote.Config{
		Gateway: "http://" + e.ln.Addr().String(), Name: "web", TokenFile: tokenFile, Insecure: true,
		StateDir: filepath.Join(dir, "state"), Group: "switchboard", ReconnectGrace: conf.Duration(time.Minute),
		SystemdRun: runnertest.Link(t, fake, "systemd-run"), Systemctl: runnertest.Link(t, fake, "systemctl"),
		Kinds: map[string]remote.Kind{"p": {User: "p-user", MemoryMax: "1G", Server: remote.Command{
			Command: []string{os.Args[0]}, Env: map[string]string{testmcp.EnvVar: testmcp.ModeServe},
		}}},
	}
}

// startRunner runs a runner with cfg until the test ends, or until the stop that it gives.
func startRunner(t *testing.T, cfg remote.Config) (stop func()) {
	t.Helper()
	return startRunnerWith(t, cfg, nil)
}

// startRunnerWith is startRunner, with edit to set the runner's fields before it runs.
func startRunnerWith(t *testing.T, cfg remote.Config, edit func(*remote.Agent)) (stop func()) {
	t.Helper()
	b, err := json.Marshal(cfg)
	must(t, err)
	cfg, err = remote.ParseConfig(b)
	must(t, err)
	a, err := remote.New(cfg, "test", nil)
	must(t, err)
	a.Retry = 20 * time.Millisecond
	if edit != nil {
		edit(a)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() {
		_ = a.Run(ctx)
		close(ran)
	}()
	stop = func() {
		cancel()
		<-ran
	}
	t.Cleanup(stop)
	return stop
}

// openWhenReady initializes a session as soon as the runner has connected and its probe has finished.
func (e *env) openWhenReady(t *testing.T) string {
	t.Helper()
	var sid string
	waitFor(t, "the remote kind to be ready", func() bool {
		r := e.do(http.MethodPost, "", initBody)
		sid = r.header.Get(HeaderSession)
		return r.status == http.StatusOK
	})
	return sid
}

const remoteKind = `{"stopGrace":"5s"}`

func TestRemoteKindStartsAnswersToolsListAndEnds(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	rc := e.runnerConfig(t)
	startRunner(t, rc)

	sid := e.openWhenReady(t)
	names := toolNames(t, e.call(sid, "tools/list", `{}`))
	w := decode[testmcp.Whoami](t, e.tool(sid, "whoami"))
	e.do(http.MethodDelete, sid, "")

	if !strings.Contains(strings.Join(names, " "), "whoami") {
		t.Fatalf("tools = %v", names)
	}
	work := filepath.Join(rc.StateDir, "sessions", sid, "work")
	if w.Dir != work {
		t.Fatalf("the server ran in %s, want the runner's folder %s", w.Dir, work)
	}
	waitFor(t, "the runner's session folder to go", func() bool {
		_, err := os.Stat(filepath.Dir(work))
		return os.IsNotExist(err)
	})
}

func TestAuditNamesTheRunnerOfEachSessionStartAndEnd(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	startRunner(t, e.runnerConfig(t))
	sid := e.openWhenReady(t)

	e.do(http.MethodDelete, sid, "")

	got := e.srv.AuditTail(10, func(a AuditEntry) bool { return a.Session == sid })
	if len(got) != 2 {
		t.Fatalf("audit = %+v", got)
	}
	for _, a := range got {
		if a.Target != "runner web" {
			t.Fatalf("%s names %q, want the runner", a.Action, a.Target)
		}
	}
}

func TestRemoteKindWhoseRunnerIsAwayIsRefusedWithARetryableError(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)

	r := e.do(http.MethodPost, "", initBody)

	if r.status != http.StatusServiceUnavailable || len(r.msgs) != 1 || r.msgs[0].Error == nil || r.msgs[0].Error.Code != CodeRunnerAway {
		t.Fatalf("initialize: %d %s", r.status, r.body)
	}
}

func TestConnectedRunnerShowsItsVersionAndSince(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)

	startRunner(t, e.runnerConfig(t))

	waitFor(t, "the runner to connect", func() bool { return e.srv.Runners()[0].Connected })
	info := e.srv.Runners()[0]
	if info.Name != "web" || info.Version != "test" || info.Since.IsZero() || info.Refused != "" ||
		strings.Join(info.Kinds, ",") != "p" {
		t.Fatalf("runner = %+v", info)
	}
}

func TestRunnerWithAWrongTokenIsRefusedAndAudited(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	rc := e.runnerConfig(t)
	writeFile(t, rc.TokenFile, strings.Repeat("w", 40))

	startRunner(t, rc)

	waitFor(t, "the refusal in the audit", func() bool {
		got := e.srv.AuditTail(1, func(a AuditEntry) bool { return a.Action == "runner.connect" })
		return len(got) == 1 && got[0].Result == "refused" && got[0].Actor == "runner:web" && got[0].Detail != ""
	})
	if info := e.srv.Runners(); len(info) != 1 || info[0].Connected || !strings.Contains(info[0].Refused, "wrong token") {
		t.Fatalf("runners = %+v", info)
	}
}

func TestRunnerOfAnotherNameIsRefused(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	rc := e.runnerConfig(t)
	rc.Name = "stranger"

	startRunner(t, rc)

	waitFor(t, "the refusal in the audit", func() bool {
		got := e.srv.AuditTail(1, func(a AuditEntry) bool { return a.Action == "runner.connect" })
		return len(got) == 1 && got[0].Result == "refused" && got[0].Actor == "runner:stranger"
	})
}

// A stranger must not learn from the refusal whether a runner's name is in the config.
func TestAStrangerAndAWrongTokenGetOneRefusal(t *testing.T) {
	t.Parallel()
	refusal := func(change func(*remote.Config)) string {
		e := newRemoteEnv(t, remoteKind)
		rc := e.runnerConfig(t)
		change(&rc)
		startRunner(t, rc)
		var detail string
		waitFor(t, "the refusal in the audit", func() bool {
			got := e.srv.AuditTail(1, func(a AuditEntry) bool { return a.Action == "runner.connect" })
			if len(got) == 1 {
				detail = got[0].Detail
			}
			return detail != ""
		})
		return detail
	}

	stranger := refusal(func(rc *remote.Config) { rc.Name = "stranger" })
	wrongToken := refusal(func(rc *remote.Config) { writeFile(t, rc.TokenFile, strings.Repeat("w", 40)) })

	if stranger != wrongToken {
		t.Errorf("refusal of a stranger %q, of a wrong token %q: want one text", stranger, wrongToken)
	}
}

func TestRunnerThatDoesNotOfferTheKindIsRefused(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	rc := e.runnerConfig(t)
	rc.Kinds = map[string]remote.Kind{"other": rc.Kinds["p"]}

	startRunner(t, rc)

	waitFor(t, "the refusal", func() bool {
		info := e.srv.Runners()
		return strings.Contains(info[0].Refused, "kind p is not in the runner's config")
	})
}

func TestRunnerWhoseSidecarsDoNotMatchTheViewIsRefused(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, `{"capabilities":["sidecars","view"],"view":{"type":"vnc","sidecar":"display","web":`+quote(t.TempDir())+`}}`)
	rc := e.runnerConfig(t)
	k := rc.Kinds["p"]
	k.Sidecars = map[string]runner.Sidecar{"audio": {Command: []string{os.Args[0]}, Ready: "start"}}
	rc.Kinds["p"] = k

	startRunner(t, rc)

	waitFor(t, "the refusal", func() bool {
		return strings.Contains(e.srv.Runners()[0].Refused, "view.sidecar display")
	})
}

func TestRunnerWithSidecarsForAKindWithoutTheCapabilityIsRefused(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	rc := e.runnerConfig(t)
	k := rc.Kinds["p"]
	k.Sidecars = map[string]runner.Sidecar{"audio": {Command: []string{os.Args[0]}, Ready: "start"}}
	rc.Kinds["p"] = k

	startRunner(t, rc)

	waitFor(t, "the refusal", func() bool {
		return strings.Contains(e.srv.Runners()[0].Refused, "sidecars")
	})
}

func TestRemoteSidecarLinesReachTheGatewaysLog(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, `{"capabilities":["sidecars"],"stopGrace":"5s"}`)
	rc := e.runnerConfig(t)
	k := rc.Kinds["p"]
	k.Sidecars = map[string]runner.Sidecar{"engine": {
		Command: []string{os.Args[0]},
		Env:     map[string]string{testmcp.EnvVar: testmcp.ModeSidecar, testmcp.SocketVar: "{sidecar.engine.socket}"},
	}}
	rc.Kinds["p"] = k
	startRunner(t, rc)
	sid := e.openWhenReady(t)

	e.tool(sid, "whoami")
	text(t, e.tool(sid, "workspace_restart"))
	e.tool(sid, "whoami")

	waitFor(t, "the sidecar's line in the gateway's log", func() bool {
		return strings.Contains(e.log.String(), "sidecar listening on")
	})
}

func TestRemoteKindTakesItsCapFromTheRunner(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	startRunner(t, e.runnerConfig(t))
	e.openWhenReady(t)

	l, ok := e.srv.KindLimits("p")

	if !ok || l.Cap.MemoryMax != 1<<30 {
		t.Fatalf("limits = %+v, %v", l, ok)
	}
}

func TestServeRunnersWithoutRunnersIsAnError(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)

	err := e.srv.ServeRunners(context.Background(), nil)

	if err == nil {
		t.Fatal("no error")
	}
}

// writeCert writes a self-signed certificate for 127.0.0.1 and its key to dir, and gives the certificate's pin.
func writeCert(t *testing.T, dir string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	must(t, err)
	kb, err := x509.MarshalECPrivateKey(key)
	must(t, err)
	writeFile(t, filepath.Join(dir, "runners.crt"), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	writeFile(t, filepath.Join(dir, "runners.key"), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})))
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

func TestRunnerConnectsOverTLSToTheGatewaysPinnedCertificate(t *testing.T) {
	t.Parallel()
	dir := shortDir(t)
	pin := writeCert(t, dir)
	writeFile(t, filepath.Join(dir, "token"), runnerToken)
	cfg, err := ParseConfig([]byte(`{"listen":"127.0.0.1:0","stateDir":` + quote(filepath.Join(dir, "gw")) + `,"kinds":{"p":{"stopGrace":"5s"}},
		"runners":{"listen":"127.0.0.1:0","certFile":` + quote(filepath.Join(dir, "runners.crt")) + `,"keyFile":` + quote(filepath.Join(dir, "runners.key")) + `,
		"remote":{"web":{"tokenFile":` + quote(filepath.Join(dir, "token")) + `,"kinds":["p"]}}}}`))
	must(t, err)
	e := newEnv(t, func(c *Config, _ *Options) { *c = cfg })
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	must(t, err)
	go func() { _ = e.srv.ServeRunners(t.Context(), ln) }()
	re := &remoteEnv{env: e, ln: ln}
	rc := re.runnerConfig(t)
	rc.Gateway, rc.Insecure, rc.CertSHA256 = "https://"+ln.Addr().String(), false, pin

	startRunner(t, rc)

	sid := re.openWhenReady(t)
	if w := decode[testmcp.Whoami](t, e.tool(sid, "whoami")); !strings.HasPrefix(w.Dir, rc.StateDir) {
		t.Fatalf("the server ran in %s", w.Dir)
	}
}

func TestReadyzFailsWhileARemoteRunnerIsNotConnected(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)

	status, rd, _ := readyz(t, e.env, "verbose")

	c := checkOf(t, rd, CheckRunners)
	if status != http.StatusServiceUnavailable || rd.Ready || c.OK || c.Reason == "" {
		t.Fatalf("status %d, %+v", status, rd)
	}
	if strings.Contains(c.Reason, "web") || strings.Contains(c.Reason, e.ln.Addr().String()) {
		t.Fatalf("the reason names the runner or its address: %q", c.Reason)
	}
}

func TestReadyzPassesTheRunnersCheckOnceTheRunnerIsConnected(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	startRunner(t, e.runnerConfig(t))

	waitFor(t, "the runners check to pass", func() bool {
		_, rd, _ := readyz(t, e.env, "")
		return checkOf(t, rd, CheckRunners).OK
	})
}

func TestARemoteProjectsMemoryPerSessionReachesItsSessionsUnitOnTheRunner(t *testing.T) {
	t.Parallel()
	// Arrange: the runner caps the kind at 1G, and the project asks for 256M.
	e := newRemoteEnv(t, `{"stopGrace":"5s","projects":true}`)
	cfg := e.runnerConfig(t)
	fake := filepath.Dir(cfg.SystemdRun)
	startRunner(t, cfg)
	e.addProject(Project{Name: "app", Kind: "p", MemoryMax: 256 << 20})
	q := e.inApp()

	// Act
	sid := q.openWhenReady(t)
	q.tool(sid, "whoami")

	// Assert
	args := readFile(t, filepath.Join(fake, runner.SessionUnit(sid)+".args"))
	if !strings.Contains(args, "--property=MemoryMax=268435456") {
		t.Errorf("the session's unit on the runner does not have the project's memory:\n%s", args)
	}
}

// cutLink passes a runner's connections on to the gateway's listener, until a test cuts them. While it is cut, it
// closes each new connection at once: the runner cannot reach the gateway.
type cutLink struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	down   bool
	conns  []net.Conn
}

func newCutLink(t *testing.T, target string) *cutLink {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	must(t, err)
	l := &cutLink{ln: ln, target: target}
	go l.accept()
	t.Cleanup(func() {
		_ = ln.Close()
		l.cut()
	})
	return l
}

func (l *cutLink) accept() {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			return
		}
		var d net.Dialer
		up, err := d.DialContext(context.Background(), "tcp", l.target)
		l.mu.Lock()
		if l.down || err != nil {
			l.mu.Unlock()
			_ = c.Close()
			if up != nil {
				_ = up.Close()
			}
			continue
		}
		l.conns = append(l.conns, c, up)
		l.mu.Unlock()
		go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
		go func() { _, _ = io.Copy(c, up); _ = c.Close() }()
	}
}

// cut closes each connection, and keeps the runner out until mend.
func (l *cutLink) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = true
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

func (l *cutLink) mend() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = false
}

// startRunnerThrough runs a runner with cfg and grace that reaches the gateway through a cutLink.
func (e *remoteEnv) startRunnerThrough(t *testing.T, grace time.Duration) (*cutLink, remote.Config) {
	t.Helper()
	l := newCutLink(t, e.ln.Addr().String())
	rc := e.runnerConfig(t)
	rc.Gateway = "http://" + l.ln.Addr().String()
	rc.ReconnectGrace = conf.Duration(grace)
	_ = startRunner(t, rc)
	return l, rc
}

// serverPid is the process id of a session's server unit, from the runner's fake systemd-run.
func serverPid(t *testing.T, rc remote.Config, sid string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(filepath.Dir(rc.SystemdRun), "switchboard-"+strings.ToLower(sid)+".service.pid"))
	must(t, err)
	return string(b)
}

func TestSessionGoesOnWhenItsRunnerComesBackWithinTheGrace(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	l, rc := e.startRunnerThrough(t, time.Minute)
	sid := e.openWhenReady(t)
	e.tool(sid, "whoami")
	pid := serverPid(t, rc, sid)

	l.cut()
	away := e.call(sid, "tools/list", `{}`)
	l.mend()

	if away.Error == nil || away.Error.Code != CodeRunnerAway {
		t.Fatalf("a call while the runner is away: %+v, want code %d", away, CodeRunnerAway)
	}
	waitFor(t, "the session to answer again", func() bool { return e.call(sid, "tools/list", `{}`).Error == nil })
	e.tool(sid, "whoami")
	if got := serverPid(t, rc, sid); got != pid {
		t.Fatalf("the server is %s after the drop, want the same server %s", got, pid)
	}
	if info, err := e.srv.SessionByID(sid); err != nil || info.State == StateParked {
		t.Fatalf("session = %+v, %v", info, err)
	}
}

func TestSessionIsParkedWhenItsRunnerStaysAwayPastTheGrace(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	l, _ := e.startRunnerThrough(t, 50*time.Millisecond)
	sid := e.openWhenReady(t)
	e.tool(sid, "whoami")

	l.cut()

	waitFor(t, "the session to be parked", func() bool {
		info, err := e.srv.SessionByID(sid)
		return err == nil && info.State == StateParked
	})
	info, err := e.srv.SessionByID(sid)
	must(t, err)
	if info.Reason != "runner lost" {
		t.Fatalf("parked = %+v, want the reason runner lost", info)
	}
}

func TestRunnerThatStopsEndsItsSessionsAtOnce(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	stop := startRunner(t, e.runnerConfig(t))
	sid := e.openWhenReady(t)
	e.tool(sid, "whoami")

	stop()

	waitFor(t, "the session to lose its server", func() bool {
		info, err := e.srv.SessionByID(sid)
		return err == nil && info.State == StateBroken
	})
}

func TestReadyzFailsWhileARunnerIsAwayWithinItsGraceAndPassesWhenItIsBack(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	l, _ := e.startRunnerThrough(t, time.Minute)
	sid := e.openWhenReady(t)
	runnersOK := func() bool {
		_, rd, _ := readyz(t, e.env, "")
		return checkOf(t, rd, CheckRunners).OK
	}

	l.cut()
	waitFor(t, "the runners check to fail", func() bool { return !runnersOK() })
	l.mend()

	waitFor(t, "the runners check to pass again", runnersOK)
	if info, err := e.srv.SessionByID(sid); err != nil || info.State == StateParked {
		t.Fatalf("session = %+v, %v", info, err)
	}
}

func TestDialSidecarOfAnUnknownSessionIsRefused(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)

	_, err := e.srv.DialSidecar(context.Background(), "S9", "display")

	if !errors.Is(err, ErrNoSession) {
		t.Fatalf("err = %v, want ErrNoSession", err)
	}
}

// The sidecar's name builds the path of a socket. A name with ".." must not reach a socket outside the session's.
func TestDialSidecarRefusesANameThatLeavesTheSessionsSockets(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	other := filepath.Join(e.cfg.StateDir, "sock", "other.sock")
	must(t, os.MkdirAll(filepath.Dir(other), 0o700))
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "unix", other)
	must(t, err)
	t.Cleanup(func() { _ = l.Close() })

	c, err := e.srv.DialSidecar(t.Context(), sid, "../other")

	if err == nil {
		_ = c.Close()
		t.Fatal("DialSidecar reached a socket outside the session's folder of sockets")
	}
}

// A unit of the session can write in the folder of the sockets, so a link there must not lead to another socket.
func TestDialSidecarDoesNotFollowALink(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	sid := e.open()
	sockets := filepath.Join(e.cfg.StateDir, "sock", sid)
	must(t, os.MkdirAll(sockets, 0o700))
	other := filepath.Join(e.cfg.StateDir, "sock", "other.sock")
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "unix", other)
	must(t, err)
	t.Cleanup(func() { _ = l.Close() })
	must(t, os.Symlink(other, runner.SocketPath(sockets, "display")))

	c, err := e.srv.DialSidecar(t.Context(), sid, "display")

	if err == nil {
		_ = c.Close()
		t.Fatal("DialSidecar followed a link to another socket")
	}
}

func TestDialSidecarOfARemoteSessionWhoseRunnerIsAwayIsRefused(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	stop := startRunner(t, e.runnerConfig(t))
	sid := e.openWhenReady(t)
	e.tool(sid, "whoami")
	stop()
	waitFor(t, "the runner to go", func() bool { return !e.srv.Runners()[0].Connected })

	_, err := e.srv.DialSidecar(context.Background(), sid, "display")

	if !errors.Is(err, errRunnerAway) {
		t.Fatalf("err = %v, want the retryable error of a runner that is away", err)
	}
}

func TestRunnerInfoCountsTheUseOfItsSessions(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	cgroups := t.TempDir()
	startRunnerWith(t, e.runnerConfig(t), func(a *remote.Agent) { a.CgroupRoot = cgroups })
	sid := e.openWhenReady(t)
	e.tool(sid, "whoami")
	unit := filepath.Join(cgroups, "switchboard-"+strings.ToLower(sid)+".service")
	must(t, os.MkdirAll(unit, 0o700))
	writeFile(t, filepath.Join(unit, "memory.current"), "4096\n")
	writeFile(t, filepath.Join(unit, "cpu.stat"), "usage_usec 1000\n")

	e.srv.Sample()

	info := e.srv.Runners()[0]
	if info.Sessions != 1 || info.Memory != 4096 {
		t.Fatalf("runner = %+v, want one session of 4096 bytes", info)
	}
}

func TestRunnerInfoCountsTheCPUOfItsSessionsBetweenSamples(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	cgroups := t.TempDir()
	startRunnerWith(t, e.runnerConfig(t), func(a *remote.Agent) { a.CgroupRoot = cgroups })
	sid := e.openWhenReady(t)
	e.tool(sid, "whoami")
	unit := filepath.Join(cgroups, "switchboard-"+strings.ToLower(sid)+".service")
	must(t, os.MkdirAll(unit, 0o700))
	writeFile(t, filepath.Join(unit, "memory.current"), "4096\n")
	writeFile(t, filepath.Join(unit, "cpu.stat"), "usage_usec 1000000\n")
	e.srv.Sample()
	e.clock.Add(2 * time.Second)
	writeFile(t, filepath.Join(unit, "cpu.stat"), "usage_usec 2000000\n")

	e.srv.Sample()

	if got := e.srv.Runners()[0].CPU; got != 0.5 {
		t.Fatalf("runner CPU = %v cores, want 0.5 (one second of CPU over two seconds)", got)
	}
}

func TestASessionThatEndsWhileItsRunnerIsAwayEndsOnTheRunnerToo(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, `{"stopGrace":"100ms"}`)
	l, rc := e.startRunnerThrough(t, time.Minute)
	sid := e.openWhenReady(t)
	e.tool(sid, "whoami")
	l.cut()
	waitFor(t, "the runner to go", func() bool { return !e.srv.Runners()[0].Connected })

	e.srv.session(sid).end("test")
	l.mend()

	waitFor(t, "the runner's session folder to go", func() bool {
		_, err := os.Stat(filepath.Join(rc.StateDir, "sessions", sid))
		return os.IsNotExist(err)
	})
}

func TestAFailedProbeOnARunnerRunsAgain(t *testing.T) {
	t.Parallel()
	e := newRemoteEnv(t, remoteKind)
	e.srv.probeRetry = 10 * time.Millisecond
	rc := e.runnerConfig(t)
	// The server is a link to a program that is not there until the first probe has failed.
	program := filepath.Join(t.TempDir(), "server")
	k := rc.Kinds["p"]
	k.Server.Command = []string{program}
	rc.Kinds["p"] = k
	startRunner(t, rc)
	waitFor(t, "a probe to fail twice", func() bool { return strings.Count(e.log.String(), "level=ERROR msg=probe") >= 2 })

	must(t, os.Symlink(os.Args[0], program))

	e.openWhenReady(t)
}
