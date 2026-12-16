package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testConfig = `{"branch":"badges","badges":{
	"coverage":{"label":"coverage","colors":[[90,"brightgreen"],[70,"yellow"]]},
	"mutation":{"label":"mutation score","colors":[[90,"brightgreen"],[0,"red"]]},
	"lighthouse-performance":{"label":"lighthouse performance","colors":[[90,"brightgreen"],[0,"red"]]},
	"lighthouse-accessibility":{"label":"lighthouse accessibility","colors":[[95,"brightgreen"],[0,"red"]]}}}`

const manifest = `[
	{"url":"/a","isRepresentativeRun":true,"summary":{"performance":0.97,"accessibility":1}},
	{"url":"/a","isRepresentativeRun":false,"summary":{"performance":0.5,"accessibility":0.5}},
	{"url":"/b","isRepresentativeRun":true,"summary":{"performance":0.92,"accessibility":0.94}}]`

// files writes the inputs of a run into a folder and gives its path.
func files(t *testing.T, extra map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	all := map[string]string{
		"badges.json": testConfig,
		"go.mod":      "module example.com/m\n\ngo 1.27\n",
		"cover.out":   "mode: atomic\nexample.com/m/pkg/a.go:3.10,5.2 3 1\nexample.com/m/pkg/a.go:7.10,9.2 1 0\n",
	}
	for k, v := range extra {
		all[k] = v
	}
	for name, text := range all {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func badge(t *testing.T, dir, name string) string {
	t.Helper()
	root, err := os.OpenRoot(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	b, err := root.ReadFile(name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func runIn(dir string, args ...string) (string, string, error) {
	var out, errOut bytes.Buffer
	base := []string{"-config", filepath.Join(dir, "badges.json"), "-gomod", filepath.Join(dir, "go.mod"), filepath.Join(dir, "out")}
	err := run(append(base, args...), &out, &errOut)
	return out.String(), errOut.String(), err
}

func TestCoverageAndMutation(t *testing.T) {
	t.Parallel()
	dir := files(t, map[string]string{"mutation.json": `{"test_efficacy": 95.5}`})
	out, _, err := runIn(dir, "-coverage", filepath.Join(dir, "cover.out"), "-mutation", filepath.Join(dir, "mutation.json"))
	if err != nil {
		t.Fatal(err)
	}
	if out != "coverage: 75.0% (yellow)\nmutation: 95.5% (brightgreen)\n" {
		t.Errorf("out = %q", out)
	}
	want := "{\n  \"schemaVersion\": 1,\n  \"label\": \"coverage\",\n  \"message\": \"75.0%\",\n  \"color\": \"yellow\"\n}\n"
	if got := badge(t, dir, "coverage"); got != want {
		t.Errorf("coverage.json = %s", got)
	}
	if got := badge(t, dir, "mutation"); !strings.Contains(got, `"label": "mutation score"`) {
		t.Errorf("mutation.json = %s", got)
	}
}

func TestLighthouse(t *testing.T) {
	t.Parallel()
	dir := files(t, map[string]string{"manifest.json": manifest})
	out, _, err := runIn(dir, "-lighthouse", filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if out != "lighthouse-accessibility: 94.0% (red)\nlighthouse-performance: 92.0% (brightgreen)\n" {
		t.Errorf("out = %q", out)
	}
}

func TestMissingInputIsSkipped(t *testing.T) {
	t.Parallel()
	dir := files(t, nil)
	out, warn, err := runIn(dir, "-coverage", filepath.Join(dir, "cover.out"), "-mutation", filepath.Join(dir, "none.json"))
	if err != nil || out != "coverage: 75.0% (yellow)\n" || !strings.Contains(warn, "skipping mutation") {
		t.Errorf("out %q, warn %q, err %v", out, warn, err)
	}
}

func TestColorSteps(t *testing.T) {
	t.Parallel()
	s := style{Colors: []step{{90, "brightgreen"}, {70, "yellow"}}}
	for percent, want := range map[float64]string{100: "brightgreen", 90: "brightgreen", 89.9: "yellow", 70: "yellow", 69.9: "lightgrey"} {
		if got := s.color(percent); got != want {
			t.Errorf("color(%v) = %s, want %s", percent, got, want)
		}
	}
}

func TestErrors(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		extra map[string]string
		args  []string
	}{
		"no out dir":        {args: nil},
		"bad input flag":    {args: []string{"-lcov", "x"}},
		"no efficacy":       {extra: map[string]string{"m.json": `{}`}, args: []string{"-mutation", "m.json"}},
		"bad report":        {extra: map[string]string{"m.json": `{`}, args: []string{"-mutation", "m.json"}},
		"bad profile":       {extra: map[string]string{"c.out": "nonsense"}, args: []string{"-coverage", "c.out"}},
		"badge not in conf": {extra: map[string]string{"badges.json": `{"badges":{}}`}, args: []string{"-coverage", "cover.out"}},
		"bad colour step":   {extra: map[string]string{"badges.json": `{"badges":{"coverage":{"colors":[[90]]}}}`}},
		"bad colour value":  {extra: map[string]string{"badges.json": `{"badges":{"coverage":{"colors":[["x","y"]]}}}`}},
		"no category":       {extra: map[string]string{"l.json": `[{"isRepresentativeRun":true,"summary":{"performance":1}}]`}, args: []string{"-lighthouse", "l.json"}},
		"bad manifest":      {extra: map[string]string{"l.json": `{}`}, args: []string{"-lighthouse", "l.json"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := files(t, c.extra)
			var args []string
			for i, a := range c.args {
				if i%2 == 1 {
					a = filepath.Join(dir, a)
				}
				args = append(args, a)
			}
			if name == "no out dir" {
				if err := run([]string{"-config", filepath.Join(dir, "badges.json")}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
					t.Error("want an error")
				}
				return
			}
			if _, _, err := runIn(dir, args...); err == nil {
				t.Error("want an error")
			}
		})
	}
}
