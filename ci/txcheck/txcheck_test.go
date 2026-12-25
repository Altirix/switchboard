package txcheck_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/ci/txcheck"
)

// base is a store with one kind of slow work. Each case adds the code that uses it.
const base = `package m

type Tx struct{}
type Store struct{}

func (s *Store) Update(f func(*Tx) error) error { return f(&Tx{}) }

func slow() {}
func each(f func()) { f() }

type worker interface{ work() }
type busy struct{}

func (busy) work() { slow() }

type hooks struct{ first func() }
`

// check gives the findings of base with code after it.
func check(t *testing.T, code string) []txcheck.Finding {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "m.go", base+code, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	pkg, err := (&types.Config{}).Check("m", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := txcheck.Check(fset, []txcheck.Package{{Files: []*ast.File{file}, Info: info, Types: pkg}}, txcheck.Config{
		Tx: "m.Tx", Forbidden: []txcheck.Rule{{Func: "m.slow", Reason: "it is slow"}, {Func: "(*m.Store).", Reason: "one at a time"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

func TestSlowWorkInATransactionIsFound(t *testing.T) {
	t.Parallel()
	for name, code := range map[string]string{
		"in the function of the transaction": `func f(s *Store) { s.Update(func(*Tx) error { slow(); return nil }) }`,
		"in a function with the transaction": `func f(tx *Tx) { slow() }`,
		"in a function that it calls":        `func g() { slow() }; func f(tx *Tx) { g() }`,
		"through a parameter":                `func in(tx *Tx, g func()) { g() }; func f(tx *Tx) { in(tx, func() { slow() }) }`,
		"through two parameters":             `func in(tx *Tx, g func()) { g() }; func out(s *Store, h func()) { s.Update(func(tx *Tx) error { in(tx, h); return nil }) }; func f(s *Store) { out(s, slow) }`,
		"through a variable of the function": `func f(s *Store) { g := func() { slow() }; s.Update(func(*Tx) error { g(); return nil }) }`,
		"through a declared variable":        `var g = slow; func f(tx *Tx) { g() }`,
		"through a field":                    `func f(tx *Tx, h hooks) { h.first() }; var h = hooks{first: slow}`,
		"through an interface":               `func f(tx *Tx, w worker) { w.work() }`,
		"in a deferred function":             `func f(tx *Tx) { defer func() { slow() }() }`,
		"with a generic function":            `func g[T any](v T) { slow() }; func f(tx *Tx) { g[int](1) }`,
		"in an argument":                     `func one() int { slow(); return 1 }; func g(int) {}; func f(tx *Tx) { g(one()) }`,
		"in a second transaction":            `func f(tx *Tx, s *Store) { s.Update(nil) }`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			findings := check(t, code)

			if len(findings) != 1 {
				t.Errorf("findings = %v, want one", findings)
			}
		})
	}
}

func TestWorkOutsideATransactionIsNotFound(t *testing.T) {
	t.Parallel()
	for name, code := range map[string]string{
		"before it":                         `func f(s *Store) { slow(); s.Update(func(*Tx) error { return nil }) }`,
		"in another goroutine":              `func f(tx *Tx) { go slow(); go func() { slow() }() }`,
		"in a variable that it leaves":      `func f(s *Store) { g := func() { slow() }; s.Update(func(*Tx) error { _ = g; return nil }); g() }`,
		"in a function that others get too": `func f(tx *Tx, g func()) { g() }; func h(tx *Tx) { f(tx, func() {}) }; func i() { each(slow) }`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			findings := check(t, code)

			if len(findings) != 0 {
				t.Errorf("findings = %v, want none", findings)
			}
		})
	}
}

func TestAFindingSaysWhereAndHowAndWhy(t *testing.T) {
	t.Parallel()

	findings := check(t, "\nfunc g() { slow() }\nfunc f(tx *Tx) { g() }\n")

	if len(findings) != 1 {
		t.Fatalf("findings = %v, want one", findings)
	}
	if got, line := findings[0].String(), strings.Count(base, "\n")+3; findings[0].Pos.Line != line || !strings.HasSuffix(got, "m.f -> m.g -> m.slow: it is slow") {
		t.Errorf("finding = %q, want line %d, the path and the reason", got, line)
	}
}

func TestATransactionTypeThatIsGoneIsAnError(t *testing.T) {
	t.Parallel()

	_, err := txcheck.Check(token.NewFileSet(), nil, txcheck.Config{Tx: "m.Gone"})

	if err == nil || !strings.Contains(err.Error(), "m.Gone") {
		t.Errorf("Check = %v, want an error that names the type", err)
	}
}
