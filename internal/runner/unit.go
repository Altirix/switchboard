package runner

import (
	"context"
	"net"
	"path/filepath"
	"time"

	"github.com/Altirix/switchboard/internal/child"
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

// CgroupRoot is the cgroup folder of the units that the runner starts: systemd-run puts them in system.slice.
var CgroupRoot = "/sys/fs/cgroup/system.slice"

// Usage reads the memory and CPU of the unit's cgroup.
func (u *remote) Usage() (child.Usage, error) {
	return child.CgroupUsage(filepath.Join(CgroupRoot, u.unit))
}
