package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestParseLimitsReadsSizesAsSystemdWritesThem(t *testing.T) {
	t.Parallel()
	for in, want := range map[[2]string]Limits{
		{"", ""}:       {},
		{"512", "1"}:   {MemoryMax: 512, TasksMax: 1},
		{"2K", ""}:     {MemoryMax: 2 << 10},
		{"512M", "64"}: {MemoryMax: 512 << 20, TasksMax: 64},
		{"1G", ""}:     {MemoryMax: 1 << 30},
		{"3T", ""}:     {MemoryMax: 3 << 40},
	} {
		got, err := ParseLimits(in[0], in[1])
		if err != nil || got != want {
			t.Errorf("ParseLimits(%q, %q) = %+v, %v; want %+v", in[0], in[1], got, err, want)
		}
	}
}

func TestParseLimitsRefusesWhatSystemdWouldNotRead(t *testing.T) {
	t.Parallel()
	for _, in := range [][2]string{
		{"0", ""},
		{"-1G", ""},
		{"1.5G", ""},
		{"G", ""},
		{"1g", ""},
		{"1P", ""},
		{"9000000000T", ""},
		{"", "0"},
		{"", "-3"},
		{"", "many"},
		{"", "64K"},
	} {
		if got, err := ParseLimits(in[0], in[1]); err == nil {
			t.Errorf("ParseLimits(%q, %q) = %+v, want an error", in[0], in[1], got)
		}
	}
}

func TestAllowsKeepsLimitsAtOrBelowTheCap(t *testing.T) {
	t.Parallel()
	capped := Limits{MemoryMax: 1 << 30, TasksMax: 64}
	for _, l := range []Limits{{}, {MemoryMax: 1 << 30, TasksMax: 64}, {MemoryMax: 256 << 20}, {TasksMax: 1}} {
		if err := capped.Allows(l); err != nil {
			t.Errorf("cap %v refuses %+v: %v", capped, l, err)
		}
	}
	for _, l := range []Limits{{MemoryMax: 1<<30 + 1}, {TasksMax: 65}, {MemoryMax: -1}, {TasksMax: -1}} {
		if err := capped.Allows(l); err == nil || !strings.Contains(err.Error(), "that Nix sets") {
			t.Errorf("cap %v allows %+v: %v", capped, l, err)
		}
	}
	if err := (Limits{}).Allows(Limits{MemoryMax: 1 << 40, TasksMax: 1 << 20}); err != nil {
		t.Errorf("no cap refuses a limit: %v", err)
	}
}

func TestApplyTakesTheCapWhereNoLimitIsSet(t *testing.T) {
	t.Parallel()
	capped := Limits{MemoryMax: 1 << 30, TasksMax: 64}
	if got := capped.Apply(Limits{TasksMax: 8}); got != (Limits{MemoryMax: 1 << 30, TasksMax: 8}) {
		t.Errorf("Apply = %+v", got)
	}
	if got := capped.Apply(Limits{MemoryMax: 1 << 20}); got != (Limits{MemoryMax: 1 << 20, TasksMax: 64}) {
		t.Errorf("Apply = %+v", got)
	}
}

func TestLimitsReadForAPerson(t *testing.T) {
	t.Parallel()
	for l, want := range map[Limits]string{
		{}:                                  "no limit",
		{MemoryMax: 2 << 30, TasksMax: 512}: "memory 2G, 512 tasks",
		{MemoryMax: 1536 << 10}:             "memory 1536K",
		{MemoryMax: 1000}:                   "memory 1000",
		{TasksMax: 7}:                       "7 tasks",
		{MemoryMax: 4 << 40}:                "memory 4T",
		{MemoryMax: 3 << 20}:                "memory 3M",
	} {
		if got := l.String(); got != want {
			t.Errorf("%+v reads %q, want %q", l, got, want)
		}
	}
}

func TestASessionGetsItsLowerLimits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req := e.request(testmcp.ModeServe)
	req.Limits = Limits{MemoryMax: 256 << 20}
	args, err := e.srv.spawnArgs(&req)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--property=MemoryMax=268435456", "--property=TasksMax=64"} {
		if !slices.Contains(args, want) {
			t.Errorf("no %s in %v", want, args)
		}
	}
}

func TestASpawnAboveTheCapIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req := e.request(testmcp.ModeServe)
	req.Limits = Limits{TasksMax: 65}
	if _, err := e.srv.spawnArgs(&req); err == nil || !strings.Contains(err.Error(), "tasksMax 65") {
		t.Fatalf("spawn above the cap: %v", err)
	}
}

func TestAProbeGetsTheCapWhateverItAsks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	req := Request{Kind: "code", Probe: true, Dir: filepath.Join(e.cfg.StateDir, "probe", "code"), Command: []string{os.Args[0]}, Limits: Limits{TasksMax: 1 << 20}}
	args, err := e.srv.spawnArgs(&req)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "--property=MemoryMax=1073741824") || !slices.Contains(args, "--property=TasksMax=64") {
		t.Errorf("a probe does not get the cap: %v", args)
	}
}
