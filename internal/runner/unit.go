package runner

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/Altirix/switchboard/internal/child"
	"github.com/Altirix/switchboard/internal/sidecar"
)

// signalTimeout bounds one signal request to the runner.
const signalTimeout = 10 * time.Second

// Start asks the runner at socket to spawn a server, and speaks to it as a child process. spec's OnMessage,
// OnBadLine, MaxMessage and WriteTimeout apply. The server's standard error goes to the runner's log.
func Start(ctx context.Context, socket string, req Request, spec child.Spec) (*child.Process, error) {
	conn, unit, err := Spawn(ctx, socket, req)
	if err != nil {
		return nil, err
	}
	u := &remote{conn: conn, socket: socket, unit: unit}
	return child.Attach(u, conn, conn, spec), nil
}

// StartSidecar asks the runner at socket to spawn the sidecar that req names. Its output goes to out. It is done when
// its unit ends: the runner closes the connection then.
func StartSidecar(ctx context.Context, socket string, req Request, out io.Writer) (sidecar.Process, error) {
	conn, unit, err := Spawn(ctx, socket, req)
	if err != nil {
		return nil, err
	}
	// The connection stays open both ways: when it closes, the runner stops the unit.
	if out == nil {
		out = io.Discard
	}
	sc := &remoteSidecar{remote: remote{conn: conn, socket: socket, unit: unit}, done: make(chan struct{})}
	go func() {
		_, _ = io.Copy(out, conn)
		_ = conn.Close()
		close(sc.done)
	}()
	return sc, nil
}

// remoteSidecar is a sidecar in a unit that the runner started.
type remoteSidecar struct {
	remote
	done chan struct{}
}

func (r *remoteSidecar) Done() <-chan struct{} { return r.done }
func (r *remoteSidecar) Err() error            { return fmt.Errorf("its unit %s ended", r.unit) }

// Signal sends SIGTERM or SIGKILL to the unit. After SIGKILL it also closes the connection, so the sidecar is done
// even when the runner cannot be reached.
func (r *remoteSidecar) Signal(kill bool) {
	if kill {
		r.Kill()
		return
	}
	r.Terminate()
}

// remote is a server in a unit that the runner started.
type remote struct {
	conn   *net.UnixConn
	socket string
	unit   string
}

func (u *remote) CloseInput() error { return u.conn.CloseWrite() }
func (u *remote) Terminate()        { u.signal("TERM") }

// Kill sends SIGKILL to the unit. When the runner cannot be reached, closing the connection still closes the
// server's input and output.
func (u *remote) Kill() {
	u.signal("KILL")
	_ = u.conn.Close()
}

// Wait closes the connection. The runner closes its end when the unit's systemd-run exits, which ends the output.
func (u *remote) Wait() error {
	_ = u.conn.Close()
	return nil
}

func (u *remote) signal(sig string) {
	ctx, cancel := context.WithTimeout(context.Background(), signalTimeout)
	defer cancel()
	_ = Signal(ctx, u.socket, u.unit, sig)
}

// Slice is the systemd slice of every unit that the runner starts. The NixOS module sets its total limits, so all
// the units together cannot take the whole machine.
const Slice = "switchboard.slice"

// CgroupRoot is the cgroup folder of the units that the runner starts: the folder of Slice.
var CgroupRoot = filepath.Join("/sys/fs/cgroup", Slice)

// Usage reads the memory and CPU of the unit's cgroup.
func (u *remote) Usage() (child.Usage, error) {
	return child.CgroupUsage(filepath.Join(CgroupRoot, u.unit))
}
