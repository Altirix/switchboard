package workspace

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/Altirix/switchboard/internal/guard"
)

// The session writes its work tree, so a file there may be anything: a named pipe that blocks a reader, a link, or
// a file of many gigabytes. The gateway opens a file of a work tree only with these functions. root keeps the file
// in the tree.

// errNotRegular refuses a file of a work tree that is not a regular file.
var errNotRegular = errors.New("is not a regular file")

// OpenFile opens a regular file of a work tree. It does not block on a named pipe, and it refuses any file that is
// not regular.
func OpenFile(root *os.Root, name string, flag int, perm os.FileMode) (*os.File, error) {
	f, err := root.OpenFile(name, flag|syscall.O_NONBLOCK, perm)
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.Join(fmt.Errorf("%s %w", name, errNotRegular), err)
	}
	return f, nil
}

// ReadFile reads a regular file of a work tree, of at most limit bytes.
func ReadFile(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := OpenFile(root, name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := guard.ReadAll(f, limit)
	switch {
	case errors.Is(err, guard.ErrTooLarge):
		return nil, fmt.Errorf("%s is larger than %d bytes", name, limit)
	case err != nil:
		return nil, err
	}
	return b, nil
}

// WriteFile writes a regular file of a work tree, in place of its content.
func WriteFile(root *os.Root, name string, data []byte, perm os.FileMode) error {
	f, err := OpenFile(root, name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}
