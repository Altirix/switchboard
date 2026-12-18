package designreview

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Altirix/switchboard/ci/designmap"
	"github.com/Altirix/switchboard/internal/gitx"
)

// Shooter takes the bare pictures of the design screens in a checkout: <screen id>.<theme>.png in shots, for each of
// themes. Screens are the screen ids to take; none means all. Playwright is the shooter of make design-review. A
// shooter that fails may still leave pictures.
type Shooter func(ctx context.Context, checkout, shots string, themes, screens []string) error

// Options are the choices of one review run.
type Options struct {
	// Root is the checkout of the After pictures. It holds design/ and the git repository.
	Root string
	// Base is the commit of the Before pictures.
	Base   string
	Themes []string
	// Screens are the screen ids of design/screens.json to review. None means all.
	Screens []string
	// Out is the folder of the sheets.
	Out string
	// Before adds the Before panels. After takes new After pictures, else the run uses those of the last run.
	Before, After bool
	Notes         Notes
	Shoot         Shooter
	Render        Renderer
	// Log gets what the run does, and its warnings.
	Log io.Writer
}

// Notes are, by screen id, what changed in words, and boxes by hand.
type Notes map[string]Note

// Note is what changed on one screen, and boxes by hand per theme, by panel: Before, After or Board.
type Note struct {
	Changed string           `json:"changed"`
	Light   map[string][]Box `json:"light"`
	Dark    map[string][]Box `json:"dark"`
}

func (n Note) boxes(theme, panel string) []Box {
	if theme == "dark" {
		return n.Dark[panel]
	}
	return n.Light[panel]
}

// Review takes the pictures and writes a sheet for each screen, with a row per theme: Before (the base commit),
// After (this checkout) and Board. Areas where Before and After differ are outlined on both. The Before pictures of
// each base commit are kept in the cache, so a second run on the same base takes no new ones. It gives the paths of
// the sheets.
func Review(ctx context.Context, o Options, c Config) ([]string, error) {
	m, err := designmap.Load(os.DirFS(filepath.Join(o.Root, "design")))
	if err != nil {
		return nil, err
	}
	screens, err := pick(m.Screens, o.Screens)
	if err != nil {
		return nil, err
	}
	after := filepath.Join(o.Out, "shots", "after")
	if o.After || len(pngsIn(after)) == 0 {
		if err := o.takeShots(ctx, o.Root, after); err != nil {
			return nil, err
		}
	}
	labels := map[string]string{}
	var before string
	if o.Before {
		sha, dir, err := o.beforeShots(ctx, c)
		if err != nil {
			return nil, err
		}
		before = dir
		labels["Before"] = "Before: " + o.Base
		if sha != o.Base {
			labels["Before"] += " @ " + sha
		}
	}
	if labels["After"], err = afterLabel(ctx, o.Root); err != nil {
		return nil, err
	}
	var sheets []Sheet
	for _, s := range screens {
		if exists(shot(after, s.ID, o.Themes[0])) {
			sheets = append(sheets, o.sheetFor(s, before, after, labels, c))
		}
	}
	counts, err := WriteSheets(ctx, sheets, c, o.Render)
	if err != nil {
		return nil, err
	}
	written := make([]string, len(sheets))
	for i, sheet := range sheets {
		fmt.Fprintln(o.Log, sheet.Out+summary(counts[i], before != ""))
		written[i] = sheet.Out
	}
	return written, nil
}

func pick(all []designmap.Screen, ids []string) ([]designmap.Screen, error) {
	var unknown []string
	for _, id := range ids {
		if !slices.ContainsFunc(all, func(s designmap.Screen) bool { return s.ID == id }) {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("not in design/screens.json: %s", strings.Join(unknown, ", "))
	}
	if len(ids) == 0 {
		return all, nil
	}
	return slices.DeleteFunc(slices.Clone(all), func(s designmap.Screen) bool { return !slices.Contains(ids, s.ID) }), nil
}

// summary is the changed area counts of the Before panels, row by row.
func summary(counts [][]int, before bool) string {
	if !before {
		return ""
	}
	areas := make([]string, len(counts))
	for i, row := range counts {
		areas[i] = strconv.Itoa(row[0])
	}
	return "  (changed areas: " + strings.Join(areas, " / ") + ")"
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := (gitx.Git{}).Run(ctx, dir, args...)
	return strings.TrimSpace(out), err
}

func afterLabel(ctx context.Context, root string) (string, error) {
	head, err := git(ctx, root, "rev-parse", "--short=10", "HEAD")
	if err != nil {
		return "", err
	}
	branch, err := git(ctx, root, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	status, err := git(ctx, root, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	label := "After: " + branch + " @ " + head
	if status != "" {
		label += " + changes"
	}
	return label, nil
}

// takeShots runs the shooter in checkout, into a new shots folder. A failing design check still leaves its
// pictures, and the sheet is what a person reviews, so a failure is a warning.
func (o Options) takeShots(ctx context.Context, checkout, shots string) error {
	if err := os.RemoveAll(shots); err != nil {
		return err
	}
	if err := os.MkdirAll(shots, 0o750); err != nil {
		return err
	}
	if err := o.Shoot(ctx, checkout, shots, o.Themes, o.Screens); err != nil {
		fmt.Fprintf(o.Log, "warning: the pictures of %s: %v. The sheets use the pictures it took.\n", checkout, err)
	}
	if len(pngsIn(shots)) == 0 {
		fmt.Fprintf(o.Log, "warning: no pictures from %s. Its design check may not take pictures yet.\n", checkout)
	}
	return nil
}

// beforeShots gives the base commit and the folder of its pictures: from the cache, or taken in a new worktree.
func (o Options) beforeShots(ctx context.Context, c Config) (sha, dir string, err error) {
	if sha, err = git(ctx, o.Root, "rev-parse", "--short=10", o.Base+"^{commit}"); err != nil {
		return "", "", err
	}
	dir = filepath.Join(Path(o.Root, c.CacheDir), sha, "shots")
	have := pngsIn(dir)
	if !slices.ContainsFunc(o.Themes, func(t string) bool {
		return !slices.ContainsFunc(have, func(f string) bool { return strings.HasSuffix(f, "."+t+".png") })
	}) {
		fmt.Fprintf(o.Log, "Before: the pictures of %s (%s) from %s\n", o.Base, sha, dir)
		return sha, dir, nil
	}
	tmp, err := os.MkdirTemp("", "switchboard-design-review-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(tmp)
	tree := filepath.Join(tmp, sha)
	if _, err := git(ctx, o.Root, "worktree", "add", "--detach", tree, sha); err != nil {
		return "", "", err
	}
	defer git(ctx, o.Root, "worktree", "remove", "--force", tree) //nolint:errcheck // the folder goes with tmp
	return sha, dir, o.takeShots(ctx, tree, dir)
}

func (o Options) sheetFor(s designmap.Screen, before, after string, labels map[string]string, c Config) Sheet {
	note := o.Notes[s.ID]
	sheet := Sheet{Title: s.ID + " (" + s.Route + ")", Out: filepath.Join(o.Out, s.ID+".png")}
	for _, theme := range o.Themes {
		var panels []Panel
		if before != "" {
			panels = append(panels, Panel{
				Label: labels["Before"], Image: ifExists(shot(before, s.ID, theme)), DiffWith: labels["After"],
				Missing: "No " + s.ID + " screen on " + o.Base, Boxes: note.boxes(theme, "Before"),
			})
		}
		panel := Panel{
			Label: labels["After"], Image: ifExists(shot(after, s.ID, theme)),
			Missing: "Not reached by the design check", Boxes: note.boxes(theme, "After"),
		}
		if before != "" {
			panel.DiffWith = labels["Before"]
		}
		board := boardFor(s, theme)
		panels = append(panels, panel, Panel{
			Label: "Board: " + orDash(board), Image: boardPicture(board, o.Root, c),
			Missing: "No picture of board " + orDash(board), Boxes: note.boxes(theme, "Board"),
		})
		title := "Light"
		if theme == "dark" {
			title = "Dark"
		}
		sheet.Rows = append(sheet.Rows, Row{Title: title, Changed: note.Changed, Panels: panels})
	}
	return sheet
}

// boardFor is the board of a theme: the dark board, or the desktop board.
func boardFor(s designmap.Screen, theme string) string {
	if theme == "dark" {
		return s.Boards["dark"]
	}
	return s.Boards["desktop"]
}

func boardPicture(title, root string, c Config) string {
	if title == "" {
		return ""
	}
	for _, dir := range append([]string{filepath.Join("design", "boards")}, c.BoardDirs...) {
		if p := filepath.Join(Path(root, dir), designmap.PictureName(title)); exists(p) {
			return p
		}
	}
	return ""
}

func orDash(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func shot(dir, id, theme string) string { return filepath.Join(dir, id+"."+theme+".png") }

func ifExists(path string) string {
	if exists(path) {
		return path
	}
	return ""
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func pngsIn(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".png") {
			names = append(names, e.Name())
		}
	}
	return names
}
