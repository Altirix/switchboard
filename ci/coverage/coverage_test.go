package coverage

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const module = "example.com/m"

// Two test binaries report the same block of a.go: once not run, once run.
const profileText = `mode: atomic
example.com/m/pkg/a.go:3.10,5.2 2 0
example.com/m/pkg/a.go:7.10,9.2 3 0
example.com/m/pkg/a.go:3.10,5.2 2 4
example.com/m/cmd/b.go:1.1,1.20 1 1
example.com/m/cmd/b.go:10.1,10.5 0 0
`

func mustParse(t *testing.T, text string) *Profile {
	t.Helper()
	p, err := Parse(strings.NewReader(text), module)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseMergesBlocks(t *testing.T) {
	t.Parallel()
	p := mustParse(t, profileText)
	want := []Block{
		{File: "pkg/a.go", Start: 3, End: 5, Statements: 2, Covered: true},
		{File: "pkg/a.go", Start: 7, End: 9, Statements: 3},
		{File: "cmd/b.go", Start: 1, End: 1, Statements: 1, Covered: true},
		{File: "cmd/b.go", Start: 10, End: 10},
	}
	if !reflect.DeepEqual(p.Blocks, want) {
		t.Fatalf("blocks = %+v", p.Blocks)
	}
}

func TestParseRejectsBadLines(t *testing.T) {
	t.Parallel()
	for _, line := range []string{"nocolon 1 1", "f.go:1.1,2.2 1", "f.go:1.1 1 1", "f.go:x.1,2.2 1 1", "f.go:1.1,2.2 1 y"} {
		if _, err := Parse(strings.NewReader("mode: set\n"+line+"\n"), module); err == nil {
			t.Errorf("Parse(%q) gave no error", line)
		}
	}
}

func TestTotalAndPackages(t *testing.T) {
	t.Parallel()
	p := mustParse(t, profileText)
	if got := p.Total(); got != (Ratio{Covered: 3, Total: 6}) {
		t.Fatalf("Total() = %+v", got)
	}
	want := []PackageRatio{{"cmd", Ratio{1, 1}}, {"pkg", Ratio{2, 5}}}
	if got := p.ByPackage(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ByPackage() = %+v", got)
	}
}

func TestPercent(t *testing.T) {
	t.Parallel()
	if got := (Ratio{}).Percent(); got != 100 {
		t.Fatalf("empty ratio = %v, want 100", got)
	}
	if got := (Ratio{Covered: 1, Total: 4}).Percent(); got != 25 {
		t.Fatalf("1 of 4 = %v, want 25", got)
	}
}

const diffText = `diff --git a/pkg/a.go b/pkg/a.go
--- a/pkg/a.go
+++ b/pkg/a.go
@@ -1,0 +2,2 @@
+// a comment
+	x := 1
@@ -10 +8 @@
-	old()
+	run()
diff --git a/pkg/a_test.go b/pkg/a_test.go
+++ b/pkg/a_test.go
@@ -1 +1 @@
+test
diff --git a/gone.go b/gone.go
+++ /dev/null
@@ -1,3 +0,0 @@
`

func TestParseDiff(t *testing.T) {
	t.Parallel()
	got, err := ParseDiff(strings.NewReader(diffText), func(f string) bool { return !strings.HasSuffix(f, "_test.go") })
	if err != nil {
		t.Fatal(err)
	}
	want := Lines{"pkg/a.go": {2: true, 3: true, 8: true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseDiff = %v", got)
	}
}

func TestParseDiffRejectsBadHunks(t *testing.T) {
	t.Parallel()
	for _, h := range []string{"@@ -1 @@", "@@ -1 -2 @@", "@@ -1 +x @@", "@@ -1 +2,y @@"} {
		if _, err := ParseDiff(strings.NewReader("+++ b/a.go\n"+h+"\n"), func(string) bool { return true }); err == nil {
			t.Errorf("ParseDiff(%q) gave no error", h)
		}
	}
}

func TestDiffCountsOnlyCodeLines(t *testing.T) {
	t.Parallel()
	p := mustParse(t, profileText)
	d := p.Diff(Lines{
		"pkg/a.go": {2: true, 4: true, 8: true}, // 2 is not code, 4 ran, 8 did not run
		"cmd/b.go": {10: true},                  // a block with no statements
		"other.go": {1: true},                   // not in the profile
	})
	if d.Ratio != (Ratio{Covered: 1, Total: 2}) {
		t.Fatalf("ratio = %+v", d.Ratio)
	}
	if !reflect.DeepEqual(d.Uncovered, Lines{"pkg/a.go": {8: true}}) {
		t.Fatalf("uncovered = %v", d.Uncovered)
	}
}

func TestRanges(t *testing.T) {
	t.Parallel()
	got := Ranges(map[int]bool{9: true, 1: true, 2: true, 3: true, 5: true})
	if want := []string{"1-3", "5", "9"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Ranges = %v", got)
	}
	if got := Ranges(nil); got != nil {
		t.Fatalf("Ranges(nil) = %v", got)
	}
}

func TestLoad(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, text := range map[string]string{"cover.out": profileText, "go.mod": "module " + module + "\n", "bad.mod": "go 1.27\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	at := func(name string) string { return filepath.Join(dir, name) }
	if p, err := Load(at("cover.out"), at("go.mod")); err != nil || p.Total() != (Ratio{Covered: 3, Total: 6}) {
		t.Fatalf("Load = %v, %v", p, err)
	}
	for _, c := range [][2]string{{"cover.out", "none.mod"}, {"cover.out", "bad.mod"}, {"none.out", "go.mod"}} {
		if _, err := Load(at(c[0]), at(c[1])); err == nil {
			t.Errorf("Load(%s, %s) gave no error", c[0], c[1])
		}
	}
}
