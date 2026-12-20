package guard

import (
	"fmt"
	"os"
	"path/filepath"
)

// WriteFile writes a file through a temporary file, a sync and a rename, so that a crash leaves the old file or
// the new one, never a part. The file has mode 0600.
func WriteFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := writeSyncRename(f, b, path); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func writeSyncRename(f *os.File, b []byte, path string) error {
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
