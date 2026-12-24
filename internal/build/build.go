// Package build runs the builders of the gateway: the analysis cache of a sample, and the render of a commit. A
// build works in its own folder under <project>/cache/.build. With the runner, it runs in a unit of its own, with no
// network but loopback. Without the runner, the builder is a child of the gateway.
package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/runner"
)

// Exec runs the job's builder for the build id, in its folder work. With a runner, the job names the builder and its
// vars, and the runner takes the command from its own config. Without one, the builder is a child of the gateway.
func Exec(ctx context.Context, run gateway.BuildRunner, j *Job, id, work string) error {
	if run == nil {
		cmd, env := runner.Expand(j.Command, j.Env, runner.BuildValues(work, j.Vars), nil)
		return local(ctx, work, cmd, env)
	}
	req := remote.BuildRequest{Kind: j.Project.Kind, Project: j.Project.Name, ID: id, Builder: j.Builder, Vars: j.Vars}
	code, err := run(ctx, req)
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("the build took longer than its timeout: %w", errors.Join(ctx.Err(), err))
	case err != nil:
		return err
	case code != 0:
		return fmt.Errorf("the builder ended with code %d. Its output is in the journal of unit switchboard-build-%s", code, strings.ToLower(id))
	}
	return nil
}

// Files checks a build's output and gives the sha256 of each file, by its slash path, and their total size. A link,
// or more than maxBytes in all, fails it.
func Files(out string, maxBytes int64) (map[string]string, int64, error) {
	files := map[string]string{}
	var total int64
	err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(out, path)
		switch {
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("the build made %s, which is not a regular file", rel)
		}
		f, err := os.Open(path) //nolint:gosec // G304: the path is in the build's folder.
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		// The size comes first: a file with holes can be far larger than the disk, and its read would not end.
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		if fi.Size() > maxBytes-total {
			return fmt.Errorf("the build made more than %d bytes", maxBytes)
		}
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(f, fi.Size()))
		if err != nil {
			return err
		}
		total += n
		files[filepath.ToSlash(rel)] = hex.EncodeToString(h.Sum(nil))
		return nil
	})
	return files, total, err
}
