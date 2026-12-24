package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// module makes a module of two packages: a store, and code that uses it with body in a transaction. It gives the
// flags that point at it.
func module(t *testing.T, body string) []string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{
		"go.mod":         "module m\n\ngo 1.24\n",
		"state/state.go": "package state\n\ntype Tx struct{}\n",
		"use/use.go":     "package use\n\nimport (\n\t\"os\"\n\n\t\"m/state\"\n)\n\nfunc F(tx *state.Tx) { " + body + " }\n\nvar _ = os.Args\n",
		"txcheck.json":   `{"tx": "m/state.Tx", "forbidden": [{"func": "os.Getwd", "reason": "it is slow"}]}`,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return []string{"-root", dir, "-config", filepath.Join(dir, "txcheck.json")}
}

func TestATransactionWithoutSlowWorkPasses(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer

	err := run(t.Context(), module(t, ""), &out)

	if err != nil || !strings.Contains(out.String(), "no transaction does slow work") {
		t.Errorf("run = %v, out:\n%s", err, out.String())
	}
}

func TestATransactionWithSlowWorkFails(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer

	err := run(t.Context(), module(t, "_, _ = os.Getwd()"), &out)

	if !errors.Is(err, errFailed) || !strings.Contains(out.String(), "m/use.F -> os.Getwd: it is slow") {
		t.Errorf("run = %v, out:\n%s", err, out.String())
	}
}

func TestBadUse(t *testing.T) {
	t.Parallel()
	good := module(t, "")
	broken := module(t, "not go")
	for name, args := range map[string][]string{
		"unknown flag":        {"-x"},
		"missing config":      {"-config", filepath.Join(t.TempDir(), "none.json")},
		"no module":           {"-root", t.TempDir(), "-config", good[3]},
		"code that is broken": broken,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := run(t.Context(), args, io.Discard)

			if err == nil || errors.Is(err, errFailed) {
				t.Errorf("run = %v, want an error of its own", err)
			}
		})
	}
}
