package designreview

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Playwright is the shooter of make design-review: the design check of ci/e2e with DESIGN_SHOTS_DIR set. It installs
// the packages of ci/e2e first in a checkout that has none, such as the worktree of the base commit. The demo portal
// listens on port, so that a portal of another check on the default port is not used. boardDirs go to the check as
// DESIGN_BOARD_DIRS.
func Playwright(port string, boardDirs []string, log *os.File) Shooter {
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

func command(ctx context.Context, dir string, log *os.File, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // npm and npx, with the arguments of this file
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	cmd.Env = append(os.Environ(), env...)
	_, _ = log.WriteString("$ " + name + " " + strings.Join(args, " ") + "   (in " + dir + ")\n")
	return cmd.Run()
}
