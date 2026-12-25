package designreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Altirix/switchboard/internal/guard"
)

// Playwright is the shooter of make design-review: the design check of ci/e2e with DESIGN_SHOTS_DIR set. It installs
// the packages of ci/e2e first in a checkout that has none, such as the worktree of the base commit. The demo portal
// listens on port, so that a portal of another check on the default port is not used. boardDirs go to the check as
// DESIGN_BOARD_DIRS.
func Playwright(port string, boardDirs []string, log io.Writer) Shooter {
	return func(ctx context.Context, checkout, shots string, themes, screens []string) error {
		e2e := filepath.Join(checkout, "ci", "e2e")
		if !exists(filepath.Join(e2e, "node_modules")) {
			if err := command(ctx, e2e, log, nil, "npm", "ci", "--prefer-offline", "--no-audit", "--no-fund"); err != nil {
				return err
			}
		}
		env := []string{
			"DESIGN_SHOTS_DIR=" + shots,
			"DESIGN_THEMES=" + strings.Join(themes, ","),
			"DESIGN_BOARD_DIRS=" + strings.Join(boardDirs, string(os.PathListSeparator)),
			"DESIGN_COMPARE_DIR=",
			"E2E_PORT=" + port,
			// CI makes Playwright start its own demo portal: a portal of another checkout must not answer.
			"CI=1",
		}
		args := []string{"playwright", "test", "--project", "design", "--trace", "off", "--reporter", "line"}
		if len(screens) > 0 {
			// The test of a screen is named by its id, at the end of its title.
			args = append(args, "--grep", " ("+strings.Join(screens, "|")+")$")
		}
		return command(ctx, e2e, log, env, "npx", args...)
	}
}

// Fonts are the font files of the sheets: the two weights of the portal's font.
type Fonts struct {
	Regular string `json:"regular"`
	Bold    string `json:"bold"`
}

// FindFonts gives the font files of the sheets: the portal's own, in internal/portal/static/fonts of the
// checkout root. The sheets never use a font of the system.
func FindFonts(root string) (Fonts, error) {
	dir := filepath.Join(root, "internal", "portal", "static", "fonts")
	f := Fonts{Regular: filepath.Join(dir, "pragmasevka-regular.woff2"), Bold: filepath.Join(dir, "pragmasevka-bold.woff2")}
	for _, path := range []string{f.Regular, f.Bold} {
		if !exists(path) {
			return Fonts{}, fmt.Errorf("no font file %s: the sheets use only the portal's font", path)
		}
	}
	return f, nil
}

// Chromium is the renderer of make design-review: the sheet page of ci/e2e/sheet.ts, in the Chromium of Playwright,
// with the fonts of FindFonts.
func Chromium(root string, log io.Writer) Renderer {
	return func(ctx context.Context, look SheetSettings, sheets []Layout) error {
		fonts, err := FindFonts(root)
		if err != nil {
			return err
		}
		job, err := os.CreateTemp("", "switchboard-sheets-*.json")
		if err != nil {
			return err
		}
		defer os.Remove(job.Name())
		err = json.NewEncoder(job).Encode(struct {
			Look   SheetSettings `json:"look"`
			Fonts  Fonts         `json:"fonts"`
			Sheets []Layout      `json:"sheets"`
		}{look, fonts, sheets})
		if err := errors.Join(err, job.Close()); err != nil {
			return err
		}
		return command(ctx, filepath.Join(root, "ci", "e2e"), log, nil, "node", "--experimental-strip-types",
			"--no-warnings", "sheet.ts", job.Name())
	}
}

func command(ctx context.Context, dir string, log io.Writer, env []string, name string, args ...string) error {
	// npm, npx and node, with the arguments of this file.
	cmd := guard.Command(ctx, append(os.Environ(), env...), name, args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	_, _ = io.WriteString(log, "$ "+name+" "+strings.Join(args, " ")+"   (in "+dir+")\n")
	return cmd.Run()
}
