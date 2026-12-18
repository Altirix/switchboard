package runner

import (
	"os"
	"slices"
	"testing"

	"github.com/Altirix/switchboard/internal/testmcp"
)

func TestTheSessionsTmpFolderIsBoundAtTmp(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tmp := TmpDir(e.cfg.StateDir, "S1")
	if err := os.MkdirAll(tmp, 0o750); err != nil {
		t.Fatal(err)
	}
	req := e.request(testmcp.ModeServe)

	args, err := e.srv.spawnArgs(&req)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"--property=BindPaths=" + tmp + ":/tmp", "--property=BindPaths=" + tmp + ":/var/tmp"} {
		if !slices.Contains(args, want) {
			t.Errorf("no %s in %v", want, args)
		}
	}
	if slices.Contains(args, "--property=PrivateTmp=yes") {
		t.Errorf("the unit still gets a /tmp of its own: %v", args)
	}
}

func TestATmpThatIsALinkIsNotBound(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sockets := SocketDir(e.cfg.StateDir, "S1")
	if err := os.MkdirAll(sockets, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", TmpDir(e.cfg.StateDir, "S1")); err != nil {
		t.Fatal(err)
	}
	req := e.request(testmcp.ModeServe)

	args, err := e.srv.spawnArgs(&req)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(args, "--property=PrivateTmp=yes") || slices.ContainsFunc(args, func(a string) bool {
		return a == "--property=BindPaths=/etc:/tmp" || a == "--property=BindPaths="+TmpDir(e.cfg.StateDir, "S1")+":/tmp"
	}) {
		t.Errorf("a linked tmp folder is bound: %v", args)
	}
}
