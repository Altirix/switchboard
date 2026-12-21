package shared

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/Altirix/switchboard/internal/cap/workspace"
	"github.com/Altirix/switchboard/internal/gitx"
)

// Limits of one version of a shared unit (docs/design.md, section 16).
const (
	maxFiles = 2000
	maxBytes = 64 << 20
)

// entry is one file of a tree.
type entry struct {
	id   string
	exec bool
}

// errTooLarge says that a shared unit is over the limits.
var errTooLarge = fmt.Errorf("a shared unit has at most %d files and %d MiB", maxFiles, maxBytes>>20)

// tree lists the regular files under paths at a commit of the cache. A commit that is "" lists nothing.
func tree(ctx context.Context, g gitx.Git, cache, commit string, paths []string) (map[string]entry, error) {
	out := map[string]entry{}
	if commit == "" || len(paths) == 0 {
		return out, nil
	}
	// The paths are literal: a unit path such as ":(glob)**" must not reach files of other units.
	args := append([]string{"--literal-pathspecs", "ls-tree", "-r", "-l", "-z", "--full-tree", commit, "--"}, paths...)
	text, err := g.Run(ctx, cache, args...)
	if err != nil {
		return nil, err
	}
	var total int64
	for line := range strings.SplitSeq(strings.TrimSuffix(text, "\x00"), "\x00") {
		if line == "" {
			continue
		}
		// "<mode> SP <type> SP <id> SP+ <size> TAB <path>"
		meta, name, ok := strings.Cut(line, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 4 || f[1] != "blob" || (f[0] != "100644" && f[0] != "100755") {
			continue // links and submodules are not shared state
		}
		size, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("ls-tree %q: %w", line, err)
		}
		total += size
		out[name] = entry{id: f[2], exec: f[0] == "100755"}
		if len(out) > maxFiles || total > maxBytes {
			return nil, errTooLarge
		}
	}
	return out, nil
}

// ids gives the object id of each file.
func ids(files map[string]entry) map[string]string {
	out := make(map[string]string, len(files))
	for p, e := range files {
		out[p] = e.id
	}
	return out
}

// contents reads the blobs of files with one git process, by object id. The limits of tree bound them.
func contents(ctx context.Context, g gitx.Git, cache string, files map[string]entry) (map[string]string, error) {
	var ask strings.Builder
	for _, e := range files {
		ask.WriteString(e.id + "\n")
	}
	text, err := g.RunInput(ctx, cache, nil, strings.NewReader(ask.String()), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(files))
	for text != "" {
		// "<id> SP blob SP <size> LF <content> LF", or "<id> SP missing LF"
		head, rest, _ := strings.Cut(text, "\n")
		f := strings.Fields(head)
		if len(f) != 3 || f[1] != "blob" {
			return nil, fmt.Errorf("cat-file: %q is not a blob", head)
		}
		size, err := strconv.Atoi(f[2])
		if err != nil || size < 0 || size >= len(rest) {
			return nil, fmt.Errorf("cat-file: %q is cut off", head)
		}
		out[f[0]], text = rest[:size], rest[size+1:]
	}
	return out, nil
}

// write puts the files of a version into the work tree, in place of what is under paths. It reads all of them first,
// so a read that fails leaves the work tree as it is. root keeps every write in the work tree, so a link that the
// agent made cannot lead the gateway out of it.
func write(ctx context.Context, g gitx.Git, cache string, root *os.Root, paths []string, files map[string]entry) error {
	content, err := contents(ctx, g, cache, files)
	if err != nil {
		return err
	}
	for _, p := range paths {
		if err := root.RemoveAll(strings.TrimSuffix(p, "/")); err != nil {
			return err
		}
	}
	for name, e := range files {
		if dir := path.Dir(name); dir != "." {
			if err := root.MkdirAll(dir, 0o770); err != nil {
				return err
			}
		}
		mode := os.FileMode(0o660)
		if e.exec {
			mode = 0o770
		}
		if err := workspace.WriteFile(root, name, []byte(content[e.id]), mode); err != nil {
			return errors.Join(fmt.Errorf("write %s", name), err)
		}
	}
	return nil
}
