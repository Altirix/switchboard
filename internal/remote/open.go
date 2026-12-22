package remote

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"github.com/Altirix/switchboard/internal/logtext"
	"github.com/Altirix/switchboard/internal/runner"
)

// This file opens the files of a session to the gateway. The units of a shared runner have another user than the
// gateway. The gateway shares their files through the units' group, but a server can close a folder or a file to its
// group, as mkdir -m 700 does. The gateway could then not save the session's work, or delete its folder.

// openFolder gives the units' group its rights on what the units made in dir, a folder of the state folder. A folder
// that is gone needs nothing. It does not follow a link: a unit may still run.
func (a *Agent) openFolder(dir string) {
	err := runner.RealDir(a.cfg.StateDir, dir)
	if err == nil {
		err = openTree(dir, ownerOf)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// A unit chose the name of the file in the error.
		a.log.Warn("cannot open all files of the session to the gateway", "folder", logtext.Clean(dir), "error", logtext.Clean(err.Error()))
	}
}

// ownerOf gives the user who owns a file.
func ownerOf(fi fs.FileInfo) uint32 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Uid
	}
	return 0
}

// openTree opens each folder and file below dir to its group. It leaves alone what the owner of dir made: the gateway
// can use its own files, and a unit gets no rights on them here. It goes on after an error, and gives the first one.
func openTree(dir string, owner func(fs.FileInfo) uint32) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	top, err := root.Stat(".")
	if err != nil {
		return err
	}
	var first error
	keep := func(err error) { first = firstError(first, err) }
	_ = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			keep(err)
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			keep(err)
			return nil
		}
		if mode, ok := openMode(fi.Mode()); ok && owner(fi) != owner(top) {
			keep(root.Chmod(path, mode))
		}
		return nil
	})
	return first
}

// firstError gives the first error of two. A file that is gone is no error: a unit deleted it meanwhile.
func firstError(first, next error) error {
	if first != nil || errors.Is(next, fs.ErrNotExist) {
		return first
	}
	return next
}

// openMode gives the mode that opens a folder or a file to its group, and whether it differs from mode. A sticky
// folder keeps the gateway from deleting the files of the units, so it loses that bit.
func openMode(mode fs.FileMode) (fs.FileMode, bool) {
	var group fs.FileMode
	switch {
	case mode.IsDir():
		group = 0o070
	case mode.IsRegular():
		group = 0o060
	default:
		return 0, false
	}
	open := mode.Perm() | group
	return open, open != mode.Perm() || mode&fs.ModeSticky != 0
}
