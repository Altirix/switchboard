package child

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// userHZ is the unit of the CPU times in /proc/<pid>/stat. Linux gives 100 to every program.
const userHZ = 100

// ErrNoMeter says that a child's backend cannot read its use.
var ErrNoMeter = errors.New("child: the backend cannot read its use")

// Usage is what a child uses: its memory now, and its CPU time since it started.
type Usage struct {
	Memory int64
	CPU    time.Duration
}

// Meter is a backend that can read its use.
type Meter interface {
	Usage() (Usage, error)
}

// Usage reads the child's use, when its backend can.
func (p *Process) Usage() (Usage, error) {
	m, ok := p.backend.(Meter)
	if !ok {
		return Usage{}, ErrNoMeter
	}
	return m.Usage()
}

// Usage reads the resident memory and the CPU time of the process, with the CPU time of its children that ended.
// The memory of a child that still runs is not in it.
func (l *local) Usage() (Usage, error) {
	return procUsage("/proc", l.cmd.Process.Pid)
}

// procUsage reads /proc/<pid>/stat under root.
func procUsage(root string, pid int) (Usage, error) {
	b, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat")) //nolint:gosec // G304: the path is /proc and a pid.
	if err != nil {
		return Usage{}, err
	}
	// The command name, in brackets, may hold spaces: the fields start after its last bracket, at field 3.
	stat := string(b)
	i := strings.LastIndexByte(stat, ')')
	f := strings.Fields(stat[i+1:])
	if i < 0 || len(f) < 22 {
		return Usage{}, fmt.Errorf("child: a short stat for pid %d", pid)
	}
	var ticks int64
	for _, n := range f[11:15] { // utime, stime, cutime, cstime
		v, _ := strconv.ParseInt(n, 10, 64)
		ticks += v
	}
	pages, _ := strconv.ParseInt(f[21], 10, 64)
	return Usage{Memory: pages * int64(os.Getpagesize()), CPU: time.Duration(ticks) * time.Second / userHZ}, nil
}

// CgroupUsage reads the use of a cgroup v2 folder: memory.current, and usage_usec of cpu.stat.
func CgroupUsage(dir string) (Usage, error) {
	mem, err := os.ReadFile(filepath.Join(dir, "memory.current")) //nolint:gosec // G304: the folder is a unit's cgroup.
	if err != nil {
		return Usage{}, err
	}
	cpu, err := os.ReadFile(filepath.Join(dir, "cpu.stat")) //nolint:gosec // G304: the folder is a unit's cgroup.
	if err != nil {
		return Usage{}, err
	}
	var u Usage
	u.Memory, err = strconv.ParseInt(strings.TrimSpace(string(mem)), 10, 64)
	for line := range strings.Lines(string(cpu)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "usage_usec "); ok {
			usec, _ := strconv.ParseInt(v, 10, 64)
			u.CPU = time.Duration(usec) * time.Microsecond
		}
	}
	return u, err
}
