// Command designreview writes the review sheets of the design screens (design/README.md). Run it from the
// repository root, with make design-review.
//
//	designreview [-screens a,b] [-themes light,dark] [-base ref] [-notes file] [-out dir] [-no-before] [-reuse-after]
//	designreview compose <sheet.json>...
//
// The first form writes a sheet for each screen of design/screens.json: Before (the base commit), After (this
// checkout) and Board, a row per theme. The second draws any sheet from a sheet file. The settings are in
// design/review.config.json.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Altirix/switchboard/ci/cliutil"
	"github.com/Altirix/switchboard/ci/designreview"
)

// port is the port of the demo portal while the pictures are taken. It is not the default port of make e2e.
const port = "8414"

const usage = `usage:
  designreview [-screens a,b] [-themes light,dark] [-base ref] [-notes file] [-out dir] [-no-before] [-reuse-after]
      Before (base) | After (this checkout) | Board sheets of the design screens.
  designreview compose <sheet.json>...
      Any sheet: rows of labelled pictures, with areas outlined by pixel comparison or by hand.
Settings: design/review.config.json. More: design/README.md`

// tools take the pictures and draw the sheets.
type tools struct {
	// shoot makes the shooter of the pictures, from the board folders.
	shoot func(boardDirs []string) designreview.Shooter
	// render makes the renderer of the sheets, from the repository root.
	render func(root string) designreview.Renderer
}

func main() {
	t := tools{
		shoot: func(boardDirs []string) designreview.Shooter {
			return designreview.Playwright(port, boardDirs, os.Stderr)
		},
		render: func(root string) designreview.Renderer { return designreview.Chromium(root, os.Stderr) },
	}
	cliutil.Exit("designreview", run(context.Background(), os.Args[1:], ".", os.Stdout, t), nil)
}

// run runs the command in the repository root.
func run(ctx context.Context, args []string, root string, out io.Writer, t tools) error {
	// Playwright and the sheet page run in ci/e2e, so every path they get is absolute.
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	c, err := designreview.LoadConfig(filepath.Join(root, "design", "review.config.json"))
	if err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "compose" {
		return compose(ctx, args[1:], c, out, t.render(root))
	}
	f := flag.NewFlagSet("designreview", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	screens := f.String("screens", "", "screen ids of design/screens.json, with commas; none means all")
	themes := f.String("themes", strings.Join(c.Themes, ","), "themes, with commas")
	base := f.String("base", c.Base, "the commit of the Before pictures")
	notes := f.String("notes", "", "a JSON file of Changed lines and boxes by hand")
	outDir := f.String("out", designreview.Path(root, c.OutDir), "the folder of the sheets")
	noBefore := f.Bool("no-before", false, "page and board only")
	reuseAfter := f.Bool("reuse-after", false, "use the After pictures of the last run")
	if err := f.Parse(args); err != nil || f.NArg() > 0 {
		return errors.New(usage)
	}
	sheets, err := filepath.Abs(*outDir)
	if err != nil {
		return err
	}
	o := designreview.Options{
		Root: root, Base: *base, Themes: list(*themes), Screens: list(*screens), Out: sheets,
		Before: !*noBefore, After: !*reuseAfter, Log: out, Render: t.render(root),
	}
	if err := designreview.CheckThemes(o.Themes); err != nil {
		return fmt.Errorf("-themes: %w", err)
	}
	if *notes != "" {
		if err := cliutil.ReadJSON(*notes, &o.Notes); err != nil {
			return err
		}
	}
	dirs := make([]string, len(c.BoardDirs))
	for i, d := range c.BoardDirs {
		dirs[i] = designreview.Path(root, d)
	}
	o.Shoot = t.shoot(dirs)
	_, err = designreview.Review(ctx, o, c)
	return err
}

func compose(ctx context.Context, files []string, c designreview.Config, out io.Writer, render designreview.Renderer) error {
	if len(files) == 0 {
		return errors.New(usage)
	}
	var all []designreview.Sheet
	for _, file := range files {
		sheets, err := designreview.ReadSheets(file)
		if err != nil {
			return err
		}
		all = append(all, sheets...)
	}
	if _, err := designreview.WriteSheets(ctx, all, c, render); err != nil {
		return err
	}
	for _, s := range all {
		fmt.Fprintln(out, s.Out)
	}
	return nil
}

func list(s string) []string {
	var items []string
	for v := range strings.SplitSeq(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			items = append(items, v)
		}
	}
	return items
}
