package sidecar

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/testcmd"
	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestMain(m *testing.M) {
	testcmd.Main(testcmd.Tools, localCommands)
	testmcp.MainIfChild()
	os.Exit(m.Run())
}

const grace = 5 * time.Second

func spec(t *testing.T, name string, wait bool) Spec {
	t.Helper()
	sock := filepath.Join(t.TempDir(), name+".sock")
	return Spec{
		Name: name, Path: os.Args[0], Dir: t.TempDir(), Socket: sock, WaitSocket: wait, Timeout: 30 * time.Second,
		Env: []string{testmcp.EnvVar + "=" + testmcp.ModeSidecar, testmcp.SocketVar + "=" + sock},
	}
}

func readLine(t *testing.T, path string) string {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(context.Background(), "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(line)
}

func TestStartWaitsForEachSocketThenStops(t *testing.T) {
	t.Parallel()
	a, b := spec(t, "a", true), spec(t, "b", true)
	if err := os.WriteFile(a.Socket, nil, 0o600); err != nil { // an old socket from a crash
		t.Fatal(err)
	}
	g, err := Start(context.Background(), []Spec{a, b}, grace, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []Spec{a, b} {
		if line := readLine(t, s.Socket); !strings.HasPrefix(line, "sidecar ") {
			t.Fatalf("%s answered %q", s.Name, line)
		}
	}
	if !g.Alive() {
		t.Fatal("not alive")
	}
	g.Stop(grace)
	if g.Alive() {
		t.Fatal("alive after Stop")
	}
	want := []Status{{"a", false}, {"b", false}}
	if got := g.Status(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("status = %+v", got)
	}
}

func TestAliveIsFalseWhenOneExits(t *testing.T) {
	t.Parallel()
	g, err := Start(context.Background(), []Spec{spec(t, "a", true)}, grace, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Stop(grace)
	p := g.procs[0]
	p.Signal(true)
	<-p.Done()
	if g.Alive() || g.Status()[0].Running {
		t.Fatal("alive after the sidecar died")
	}
}

func TestStartFailsAndStopsTheOthers(t *testing.T) {
	t.Parallel()
	a := spec(t, "a", true)
	// A socket in a folder that does not exist: the sidecar cannot listen and exits.
	bad := spec(t, "bad", true)
	bad.Socket = filepath.Join(t.TempDir(), "none", "bad.sock")
	bad.Env[1] = testmcp.SocketVar + "=" + bad.Socket
	_, err := Start(context.Background(), []Spec{a, bad}, grace, nil)
	if err == nil || !strings.Contains(err.Error(), "sidecar bad: it exited before it listened") {
		t.Fatalf("err = %v", err)
	}
	var d net.Dialer
	if _, err := d.DialContext(context.Background(), "unix", a.Socket); err == nil {
		t.Fatal("sidecar a still listens")
	}
}

func TestStartTimesOutWithoutASocket(t *testing.T) {
	t.Parallel()
	s := spec(t, "quiet", true)
	// The sidecar listens elsewhere, so its socket never appears.
	s.Env[1] = testmcp.SocketVar + "=" + filepath.Join(t.TempDir(), "elsewhere.sock")
	s.Timeout = 200 * time.Millisecond
	_, err := Start(context.Background(), []Spec{s}, grace, nil)
	if err == nil || !strings.Contains(err.Error(), "no socket at") {
		t.Fatalf("err = %v", err)
	}
}

func TestStartWithoutWaitAndABadCommand(t *testing.T) {
	t.Parallel()
	s := spec(t, "nowait", false)
	g, err := Start(context.Background(), []Spec{s}, grace, nil)
	if err != nil {
		t.Fatal(err)
	}
	g.Stop(grace)
	s.Path = filepath.Join(t.TempDir(), "missing")
	if _, err := Start(context.Background(), []Spec{s}, grace, nil); err == nil || !strings.Contains(err.Error(), "start:") {
		t.Fatalf("err = %v", err)
	}
}

func TestStopKillsAfterGrace(t *testing.T) {
	t.Parallel()
	// A stubborn sidecar ignores SIGTERM: only SIGKILL ends it. It handles SIGTERM before it listens, so the wait
	// for its socket is a wait for the handler too.
	s := spec(t, "stubborn", true)
	s.Env = append(s.Env, testmcp.StubbornVar+"=1")
	g, err := Start(context.Background(), []Spec{s}, grace, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	g.Stop(50 * time.Millisecond)
	if took := time.Since(start); g.Alive() || took < 50*time.Millisecond || took > grace {
		t.Fatal("not killed")
	}
}
