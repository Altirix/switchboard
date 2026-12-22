// Command txcheck fails when a transaction of the state store reaches slow work, such as a process, the network or a
// second transaction (docs/developer-guide.md, section 14). ci/txcheck.json names the work.
//
//	txcheck [-config ci/txcheck.json] [-root .] [package patterns]
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"

	"github.com/Altirix/switchboard/ci/cliutil"
	"github.com/Altirix/switchboard/ci/txcheck"
	"github.com/Altirix/switchboard/internal/guard"
)

var errFailed = errors.New("a transaction does slow work")

func main() {
	cliutil.Exit("txcheck", run(context.Background(), os.Args[1:], os.Stdout), errFailed)
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("txcheck", flag.ContinueOnError)
	configPath := fs.String("config", "ci/txcheck.json", "the transaction's type and the forbidden functions")
	root := fs.String("root", ".", "module root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var cfg txcheck.Config
	if err := cliutil.ReadJSON(*configPath, &cfg); err != nil {
		return err
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	fset := token.NewFileSet()
	pkgs, err := load(ctx, fset, *root, patterns)
	if err != nil {
		return err
	}
	findings, err := txcheck.Check(fset, pkgs, cfg)
	if err != nil {
		return err
	}
	for _, f := range findings {
		fmt.Fprintln(stdout, f)
	}
	if len(findings) > 0 {
		return errFailed
	}
	fmt.Fprintln(stdout, "no transaction does slow work")
	return nil
}

// listed is what go list tells about a package.
type listed struct {
	ImportPath string   `json:"ImportPath"`
	Dir        string   `json:"Dir"`
	Export     string   `json:"Export"`
	GoFiles    []string `json:"GoFiles"`
	Module     *struct {
		Main bool `json:"Main"`
	} `json:"Module"`
}

// load reads the packages of the module from source, and what they import from the export data of the build.
func load(ctx context.Context, fset *token.FileSet, root string, patterns []string) ([]txcheck.Package, error) {
	// The flags of a build around this one, such as -mod=vendor, are not for this module.
	cmd := guard.Command(ctx, append(os.Environ(), "GOFLAGS="), "go", append([]string{"list", "-deps", "-export", "-json=ImportPath,Dir,Export,GoFiles,Module", "--"}, patterns...)...)
	var stderr bytes.Buffer
	cmd.Dir, cmd.Stderr = root, &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w: %s", err, stderr.Bytes())
	}
	im := &imports{export: map[string]string{}, source: map[string]*types.Package{}}
	im.next = importer.ForCompiler(fset, "gc", im.open)
	var pkgs []txcheck.Package
	// go list gives a package after all that it imports.
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var l listed
		if err := dec.Decode(&l); err != nil {
			return nil, fmt.Errorf("go list: %w", err)
		}
		im.export[l.ImportPath] = l.Export
		if l.Module == nil || !l.Module.Main {
			continue
		}
		p, err := parse(fset, l, im)
		if err != nil {
			return nil, err
		}
		im.source[l.ImportPath] = p.Types
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

func parse(fset *token.FileSet, l listed, im types.Importer) (txcheck.Package, error) {
	p := txcheck.Package{Info: &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}}
	for _, name := range l.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(l.Dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return p, err
		}
		p.Files = append(p.Files, f)
	}
	var err error
	p.Types, err = (&types.Config{Importer: im}).Check(l.ImportPath, fset, p.Files, p.Info)
	return p, err
}

// imports gives a package of the module from its source, so that a type is the same in each package that uses it.
type imports struct {
	export map[string]string
	source map[string]*types.Package
	next   types.Importer
}

func (im *imports) Import(path string) (*types.Package, error) {
	if p := im.source[path]; p != nil {
		return p, nil
	}
	return im.next.Import(path)
}

func (im *imports) open(path string) (io.ReadCloser, error) {
	return os.Open(im.export[path])
}
