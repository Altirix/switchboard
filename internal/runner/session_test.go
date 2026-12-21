package runner

import (
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
)

func TestSessionExpand(t *testing.T) {
	t.Parallel()
	s := Session{
		ID: "S1", Project: "app", Endpoint: "cli", Client: "claude", Workdir: "/w", Home: "/h", Samples: "/samples",
		Sockets: "/sock/S1", Sidecars: map[string]Sidecar{"my-engine": {}},
	}

	argv, env := s.Expand([]string{"/bin/{home}", "{session}", "{project}:{workspace}:{home}", "{sidecar.my-engine.socket}"},
		map[string]string{"OWN": "{session}", "SWITCHBOARD_CLIENT": "own"})

	if want := []string{"/bin/{home}", "S1", "app:/w:/h", "/sock/S1/my-engine.sock"}; !slices.Equal(argv, want) {
		t.Errorf("argv = %q, want %q", argv, want)
	}
	want := []string{
		"OWN=S1", "SWITCHBOARD_CLIENT=own", "SWITCHBOARD_ENDPOINT=cli", "SWITCHBOARD_HOME=/h", "SWITCHBOARD_PROJECT=app",
		"SWITCHBOARD_SAMPLES=/samples", "SWITCHBOARD_SESSION=S1", "SWITCHBOARD_SIDECAR_MY_ENGINE=/sock/S1/my-engine.sock", "SWITCHBOARD_WORKDIR=/w",
	}
	if !slices.Equal(env, want) {
		t.Errorf("env = %q, want %q", env, want)
	}
}

func TestAProbeHasNoClientSamplesOrEndpoint(t *testing.T) {
	t.Parallel()
	s := Session{ID: "probe", Project: "p", Client: "ignored", Probe: true, Workdir: "/w", Home: "/h"}

	_, env := s.Expand([]string{"/x"}, nil)

	want := []string{"SWITCHBOARD_HOME=/h", "SWITCHBOARD_PROBE=1", "SWITCHBOARD_PROJECT=p", "SWITCHBOARD_SESSION=probe", "SWITCHBOARD_WORKDIR=/w"}
	if !slices.Equal(env, want) {
		t.Errorf("env = %q, want %q", env, want)
	}
}

func TestSidecarSpecs(t *testing.T) {
	t.Parallel()
	s := Session{Workdir: "/w", Sockets: "/s", Sidecars: map[string]Sidecar{
		"b": {Command: []string{"/b", "{workspace}"}, Ready: ReadyStart},
		"a": {Command: []string{"/a"}, Ready: ReadySocket, StartTimeout: conf.Duration(time.Second)},
	}}

	specs := s.SidecarSpecs(io.Discard)

	if len(specs) != 2 || specs[0].Name != "a" || specs[1].Name != "b" {
		t.Fatalf("specs = %+v, want a then b", specs)
	}
	a, b := specs[0], specs[1]
	if a.Path != "/a" || len(a.Args) != 0 || !a.WaitSocket || a.Timeout != time.Second || a.Socket != "/s/a.sock" || a.Dir != "/w" || a.Stderr != io.Discard {
		t.Errorf("a = %+v", a)
	}
	if b.WaitSocket || !slices.Equal(b.Args, []string{"/w"}) {
		t.Errorf("b = %+v, want no wait for its socket", b)
	}
}

func TestCompleteSidecars(t *testing.T) {
	t.Parallel()
	ok := map[string]Sidecar{"e": {Command: []string{"/e"}}, "set": {Command: []string{"/e"}, Ready: ReadyStart, StartTimeout: 5}}
	if err := CompleteSidecars(ok, "/state", "S"); err != nil {
		t.Fatal(err)
	}
	if e := ok["e"]; e.Ready != ReadySocket || time.Duration(e.StartTimeout) != time.Minute {
		t.Errorf("defaults = %+v", e)
	}
	if e := ok["set"]; e.Ready != ReadyStart || e.StartTimeout != 5 {
		t.Errorf("own values = %+v", e)
	}
	abs := []string{"/e"}
	for want, sidecars := range map[string]map[string]Sidecar{
		`sidecar "E": use 1 to 32`:                            {"E": {Command: abs}},
		"sidecar e: command must start with an absolute path": {"e": {Command: []string{"e"}}},
		`sidecar e: ready "soon": use socket or start`:        {"e": {Command: abs, Ready: "soon"}},
		"sidecar e: startTimeout -1s is below zero":           {"e": {Command: abs, StartTimeout: conf.Duration(-time.Second)}},
	} {
		if err := CompleteSidecars(sidecars, "/state", "S"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
}

func TestASocketPathMustFit(t *testing.T) {
	t.Parallel()
	// The path is <state>/sock/S/e.sock.
	state := func(n int) string { return "/" + strings.Repeat("s", n-len("//sock/S/e.sock")) }
	for length, fits := range map[int]bool{maxSocketPath: true, maxSocketPath + 1: false} {
		err := CompleteSidecars(map[string]Sidecar{"e": {Command: []string{"/e"}}}, state(length), "S")
		if (err == nil) != fits {
			t.Errorf("a socket path of %d bytes: %v", length, err)
		}
	}
}
