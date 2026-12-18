package runner

import (
	"os"
	"slices"
	"strings"
	"syscall"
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

func TestATmpThatIsALinkIsRefused(t *testing.T) {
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

	_, err := e.srv.spawnArgs(&req)

	if err == nil || !strings.Contains(err.Error(), "is not a folder of the socket folder's owner") {
		t.Errorf("a linked tmp folder: %v", err)
	}
}

// The units of a session write in its socket folder. Without its sticky bit, one of them could swap tmp for a link
// after the runner's check, before systemd binds it.
func TestATmpInASocketFolderWithoutTheStickyBitIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tmp := TmpDir(e.cfg.StateDir, "S1")
	sockets := SocketDir(e.cfg.StateDir, "S1")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	req := e.request(testmcp.ModeServe)

	for mode, ok := range map[uint32]bool{0o770: false, 0o1770: true, 0o750: true} {
		if err := syscall.Chmod(sockets, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := e.srv.spawnArgs(&req); (err == nil) != ok {
			t.Errorf("mode %o: err = %v", mode, err)
		}
	}
}
