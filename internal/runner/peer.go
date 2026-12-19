package runner

import (
	"errors"
	"net"
	"syscall"
)

// peerListener gives only the connections of one user. The units of the servers share the socket's group with the
// gateway, so the mode of the socket alone does not keep a server out: the kernel's peer credentials do.
type peerListener struct {
	net.Listener
	uid int
}

// Accept gives the next connection of the allowed user. It closes the connections of every other user.
func (l *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if uid, err := peerUID(c); err == nil && int(uid) == l.uid {
			return c, nil
		}
		_ = c.Close()
	}
}

// peerUID gives the user of the process at the other end of a unix connection.
func peerUID(c net.Conn) (uint32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix connection")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}
