package child

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/testcmd"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProcUsage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// The name holds a space and a bracket. utime 100, stime 50, cutime 30, cstime 20 ticks; rss 10 pages.
	write(t, filepath.Join(root, "7", "stat"), "7 (my (server)) S 1 7 7 0 -1 0 0 0 0 0 100 50 30 20 20 0 1 0 5 1000 10 0\n")
	u, err := procUsage(root, 7)
	if err != nil {
		t.Fatal(err)
	}
	if u.CPU != 2*time.Second || u.Memory != 10*int64(os.Getpagesize()) {
		t.Errorf("usage = %+v", u)
	}
	write(t, filepath.Join(root, "8", "stat"), "8 (x) S 1\n")
	if _, err := procUsage(root, 8); err == nil {
		t.Error("a short stat must fail")
	}
	if _, err := procUsage(root, 9); err == nil {
		t.Error("a missing process must fail")
	}
}

func TestCgroupUsage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := CgroupUsage(dir); err == nil {
		t.Error("a missing memory.current must fail")
	}
	write(t, filepath.Join(dir, "memory.current"), "4096\n")
	if _, err := CgroupUsage(dir); err == nil {
		t.Error("a missing cpu.stat must fail")
	}
	write(t, filepath.Join(dir, "cpu.stat"), "usage_usec 1500000\nuser_usec 1000000\n")
	u, err := CgroupUsage(dir)
	if err != nil || u.Memory != 4096 || u.CPU != 1500*time.Millisecond {
		t.Errorf("usage = %+v, %v", u, err)
	}
}

func TestProcessUsage(t *testing.T) {
	t.Parallel()
	cmd := testcmd.Command(t, "wait")
	p, err := Start(Spec{Path: cmd[0], Args: cmd[1:]})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop(time.Second)
	// Just after its start the process may hold no memory yet: TestProcUsage checks the values.
	if u, err := p.Usage(); err != nil || u.Memory < 0 {
		t.Errorf("usage = %+v, %v", u, err)
	}
	if _, err := Attach(plain{}, nil, eof{}, Spec{}).Usage(); !errors.Is(err, ErrNoMeter) {
		t.Errorf("a backend without a meter gave %v", err)
	}
}

// plain is a backend without a meter.
type plain struct{}

func (plain) CloseInput() error { return nil }
func (plain) Terminate()        {}
func (plain) Kill()             {}
func (plain) Wait() error       { return nil }

type eof struct{}

func (eof) Read([]byte) (int, error) { return 0, os.ErrClosed }
