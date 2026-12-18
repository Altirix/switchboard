package portal

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/Altirix/switchboard/internal/gateway"
)

// This file is the token files of the hosts that the owner adds in the portal (docs/gateway.md, section 10.1). Each
// file is in portal.hostTokenDir and holds one token. The hub reads a file each time it calls the host, so a new
// token in the file is used at once. No error of this file holds a token.

// tokenName is the name of a token file: 1 to 64 of a-z, 0-9, "-", "_" and ".", but not a dot first.
var tokenName = regexp.MustCompile(`^[a-z0-9_-][a-z0-9._-]{0,63}$`)

// errTokenFile starts each problem of a token file, so the Hosts page can tell it from a peer that does not answer.
var errTokenFile = errors.New("token file")

func checkTokenName(name string) error {
	if !tokenName.MatchString(name) {
		return badRequest("token file: give a file name of 1 to 64 of a-z, 0-9, -, _ and ., not starting with a dot")
	}
	return nil
}

// tokenProblem is a problem of a token file. It is a bad request, so an add or a change with it gives 400.
func tokenProblem(name, format string, args ...any) error {
	return fmt.Errorf("%w: %w %s: %s", errBadRequest, errTokenFile, name, fmt.Sprintf(format, args...))
}

// readTokenFile reads the token file name in dir. The folder must be the gateway's or root's, and only its owner may
// write to it. The file may be a link, also to a file outside the folder, as a secrets tool makes. The file that it
// names must be a regular file of the gateway's user or root, and the group and other users must have no access to
// it. It gives the token, trimmed.
func readTokenFile(dir, name string) ([]byte, error) {
	if err := checkTokenName(name); err != nil {
		return nil, err
	}
	if err := checkTokenDir(dir, name); err != nil {
		return nil, err
	}
	// The name has no "/" and no dot first, so the path stays in dir. O_NONBLOCK keeps a named pipe from stopping
	// the read. The checks below refuse it.
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: a checked name.
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, tokenProblem(name, "there is no such file in %s, or its link points to no file", dir)
	case err != nil:
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return nil, tokenProblem(name, "cannot open it: %s", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, tokenProblem(name, "cannot read it")
	}
	uid, mine := ownedByGateway(info)
	switch {
	case !info.Mode().IsRegular():
		return nil, tokenProblem(name, "it is not a regular file")
	case info.Mode().Perm()&0o077 != 0:
		return nil, tokenProblem(name, "its mode %04o lets the group or other users use it: use 0600 or 0400", info.Mode().Perm())
	case !mine:
		return nil, tokenProblem(name, "user %d owns it: the gateway's user or root must own it", uid)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxToken+2))
	if err != nil {
		return nil, tokenProblem(name, "cannot read it")
	}
	token, err := checkToken(b)
	if err != nil {
		return nil, tokenProblem(name, "%s", problemText(err))
	}
	return token, nil
}

// checkTokenDir checks the token folder: a folder of the gateway's user or root, which the group and other users
// cannot write to. Then only its owner can put a file or a link in it.
func checkTokenDir(dir, name string) error {
	info, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return tokenProblem(name, "there is no token folder %s", dir)
	}
	if err != nil {
		return tokenProblem(name, "cannot read the token folder %s", dir)
	}
	uid, mine := ownedByGateway(info)
	switch {
	case !info.IsDir():
		return tokenProblem(name, "the token folder %s is not a folder", dir)
	case info.Mode().Perm()&0o022 != 0:
		return tokenProblem(name, "the token folder %s has mode %04o, which lets the group or other users write to it: use 0700",
			dir, info.Mode().Perm())
	case !mine:
		return tokenProblem(name, "user %d owns the token folder %s: the gateway's user or root must own it", uid, dir)
	}
	return nil
}

// ownedByGateway gives the owner of a file, and reports whether it is the gateway's user or root.
func ownedByGateway(info fs.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, st.Uid == 0 || int(st.Uid) == os.Geteuid()
}

// checkToken checks a token: at least 16 characters, and no white space or control character, as it goes in a header.
func checkToken(b []byte) ([]byte, error) {
	b, err := gateway.CheckSecret(b, "token")
	if err != nil {
		return nil, badRequest("%s", err.Error())
	}
	if len(b) > maxToken || strings.ContainsFunc(string(b), func(c rune) bool { return c <= ' ' || c == 0x7f }) {
		return nil, badRequest("token: use at most %d characters, with no spaces or control characters", maxToken)
	}
	return b, nil
}

// writeTokenFile makes the token file name in dir, with mode 0600. A file that is there already must hold the
// same token.
func writeTokenFile(dir, name string, token []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tokenProblem(name, "cannot make the token folder %s", dir)
	}
	if err := checkTokenDir(dir, name); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return tokenProblem(name, "cannot open the token folder %s", dir)
	}
	defer func() { _ = root.Close() }()
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		old, err := readTokenFile(dir, name)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(old, token) != 1 {
			return tokenProblem(name, "the file is there already with another token: move it away and start again")
		}
		return nil
	}
	if err != nil {
		return tokenProblem(name, "cannot make it in %s", dir)
	}
	_, err = f.Write(append(token, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return tokenProblem(name, "cannot write it")
	}
	return nil
}
