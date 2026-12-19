// Command nolintcheck counts the lint suppressions of the Go files that git tracks, and checks the count against
// ci/nolint.json. The count may only go down (docs/developer-guide.md, section 14).
//
//	nolintcheck [-config ci/nolint.json] [-root .]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Altirix/switchboard/ci/cliutil"
	"github.com/Altirix/switchboard/ci/nolint"
	"github.com/Altirix/switchboard/internal/guard"
)

var errFailed = errors.New("the lint suppression count is not the maximum")

func main() {
	cliutil.Exit("nolintcheck", run(context.Background(), os.Args[1:], os.Stdout), errFailed)
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("nolintcheck", flag.ContinueOnError)
	configPath := fs.String("config", "ci/nolint.json", "the maximum count")
	root := fs.String("root", ".", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var cfg nolint.Config
	if err := cliutil.ReadJSON(*configPath, &cfg); err != nil {
		return err
	}
	files, err := goFiles(ctx, *root)
	if err != nil {
		return err
	}
	n, err := nolint.Count(*root, files)
	if err != nil {
		return err
	}
	if err := nolint.Check(n, cfg); err != nil {
		fmt.Fprintln(stdout, err)
		return errFailed
	}
	fmt.Fprintf(stdout, "%d lint suppressions, the maximum\n", n)
	return nil
}

// goFiles gives the Go files that git tracks below root.
func goFiles(ctx context.Context, root string) ([]string, error) {
	cmd := guard.Command(ctx, os.Environ(), "git", "ls-files", "-z", "--", "*.go")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }), nil
}
