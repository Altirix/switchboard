package records

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Altirix/switchboard/internal/cap/kit"
	unitscap "github.com/Altirix/switchboard/internal/cap/units"
	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/store"
)

// errNoSample says that a record needs a sample for its folder.
var errNoSample = errors.New("no unit of a sample is held")

// folder gives the records folder of a sample. Without a template in the config, every sample shares one folder.
func (c *Capability) folder(project, sample string) (string, error) {
	switch {
	case c.store == nil:
		return c.cfg.Dir, nil
	case sample == "":
		return "", errNoSample
	}
	smp, err := c.store.Get(project, sample)
	if err != nil {
		return "", err
	}
	return c.folderOf(smp), nil
}

// folderOf gives the records folder of a sample, from the template of the config.
func (c *Capability) folderOf(smp store.Sample) string {
	base, _ := gateway.RecordsBase(c.cfg.Dir)
	if strings.HasSuffix(c.cfg.Dir, gateway.SHA8Template+"/") {
		return base + smp.SHA256[:8] + "/"
	}
	return base + smp.Name + "/"
}

// folders gives the records folders in a work tree. With withBase, the base folder of a template is in the list too,
// for the records without a sample.
func (c *Capability) folders(root *os.Root, withBase bool) []string {
	base, templated := gateway.RecordsBase(c.cfg.Dir)
	if !templated {
		return []string{c.cfg.Dir}
	}
	var out []string
	if withBase {
		out = append(out, base)
	}
	entries, err := fs.ReadDir(root.FS(), cleanDir(base))
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, base+e.Name()+"/")
		}
	}
	return out
}

// cleanDir gives a folder as fs.FS takes it: no slash at the end, and "." for the root.
func cleanDir(dir string) string {
	if dir = strings.TrimSuffix(dir, "/"); dir == "" {
		return "."
	}
	return dir
}

// Policy denies the reducer's files to every branch but the lead's.
func (c *Capability) Policy(ctx context.Context, p gateway.Project, branch string, pol *gate.Policy) error {
	l, err := c.units.LeadOf(ctx, p.Name)
	if err != nil || (l != nil && l.Branch == branch) {
		return err
	}
	dirs := []string{c.cfg.Dir}
	if c.store != nil {
		samples, err := c.store.List(p.Name)
		if err != nil {
			return err
		}
		dirs = dirs[:0]
		for _, smp := range samples {
			dirs = append(dirs, c.folderOf(smp))
		}
	}
	for _, dir := range dirs {
		pol.DeniedPaths = append(pol.DeniedPaths, dir+MergedFile, dir+ConflictsFile)
	}
	return nil
}

// Started loads each merged file of the work tree into a new server process, before the agent's first call reaches
// it (docs/design.md, section 9.2, rule 5). A load that fails gives the agent a notice. It does not stop the call.
func (c *Capability) Started(ctx context.Context, s *gateway.Session) {
	if c.cfg.Import == nil {
		return
	}
	root, err := os.OpenRoot(s.Workdir())
	if err != nil {
		return
	}
	defer root.Close()
	for _, dir := range c.folders(root, false) {
		if _, err := root.Stat(dir + MergedFile); err != nil {
			continue
		}
		args := unitscap.Expand(c.cfg.Import.Arguments, "{path}", filepath.Join(s.Workdir(), dir+MergedFile), "{dir}", dir)
		text, isErr, err := s.CallServer(ctx, c.cfg.Import.Tool, args)
		if err != nil || isErr {
			s.Notify(fmt.Sprintf("loading %s%s with %s failed: %s", dir, MergedFile, c.cfg.Import.Tool, errors.Join(err, errText(text))))
		}
	}
}

// errText makes a tool's error text an error, cut to a length that a notice can hold.
func errText(text string) error {
	if text == "" {
		return nil
	}
	return errors.New(kit.Clip(text, 500))
}
