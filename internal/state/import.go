package state

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// Import moves an old JSON file of the state folder dir into the store, once. name is the file's path in dir. When
// the file is there, Import runs load with its bytes in one transaction, then renames the file to name + ".imported",
// so that the next start does not read it again. A missing file is not an error. Import reads through an os.Root, so
// that a link cannot lead out of dir.
func (s *Store) Import(ctx context.Context, dir, name string, load func(tx *Tx, b []byte) error) error {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("import %s: %w", name, err)
	}
	defer root.Close()
	b, err := root.ReadFile(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("import %s: %w", name, err)
	}
	if err := s.Update(ctx, func(tx *Tx) error { return load(tx, b) }); err != nil {
		return fmt.Errorf("import %s: %w", name, err)
	}
	return root.Rename(name, name+".imported")
}
