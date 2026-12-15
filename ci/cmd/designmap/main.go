// Command designmap checks design/screens.json against the board pictures. It prints each problem and exits 1 when
// there is one.
//
//	designmap [-dir design]
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/Altirix/switchboard/ci/designmap"
)

var errProblems = errors.New("the design map has problems")

func main() {
	err := run(os.Args[1:], os.Stdout)
	switch {
	case errors.Is(err, errProblems):
		os.Exit(1)
	case err != nil:
		fmt.Fprintln(os.Stderr, "designmap:", err)
		os.Exit(2)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("designmap", flag.ContinueOnError)
	dir := fs.String("dir", "design", "design folder")
	if err := fs.Parse(args); err != nil {
		return err
	}
	problems, err := designmap.Check(os.DirFS(*dir))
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
