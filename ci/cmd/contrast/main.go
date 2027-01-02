// Command contrast checks the colour tokens of the portal and the contrast of its text. It prints each problem and
// exits 1 when there is one.
//
//	contrast [-dir internal/portal/static]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/Altirix/switchboard/ci/cliutil"
	"github.com/Altirix/switchboard/ci/contrast"
)

var errProblems = errors.New("the portal's colours have problems")

func main() {
	cliutil.Exit("contrast", run(os.Args[1:], os.Stdout), errProblems)
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("contrast", flag.ContinueOnError)
	dir := fs.String("dir", "internal/portal/static", "folder of theme.css and portal.css")
	if err := fs.Parse(args); err != nil {
		return err
	}
	problems, err := contrast.Check(os.DirFS(*dir), contrast.Portal)
	if err != nil {
		return err
	}
	for _, p := range problems {
		fmt.Fprintln(stdout, p)
	}
	if len(problems) > 0 {
		return errProblems
	}
	return nil
}
