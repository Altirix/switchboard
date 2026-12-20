package main

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const splitShards = `{"shards": [
	{"name": "big", "paths": ["./big"], "parts": 2},
	{"name": "rest"}]}`

// bigPackage makes a repository whose package big has files with the given number of additions, and a test file.
func bigPackage(t *testing.T, sites map[string]int) string {
	t.Helper()
	files := map[string]string{"ci/mutation-shards.json": splitShards, "big/big_test.go": "package big\n"}
	for name, n := range sites {
		files["big/"+name] = additions(name, n)
	}
	return repo(t, files)
}

// additions gives a Go file whose one function adds n times.
func additions(name string, n int) string {
	return "package big\n\nfunc " + strings.TrimSuffix(name, ".go") + "(a int) int { return a" +
		strings.Repeat(" + a", n) + " }\n"
}

// mutated runs shard for a part, and gives the files of big that gremlins mutates: those it does not exclude.
func mutated(t *testing.T, dir, part string, all []string) []string {
	t.Helper()
	out, err := runIn(t, dir, "shard", part, "./...")
	if err != nil {
		t.Fatalf("shard %s = %v", part, err)
	}
	args := strings.Fields(out)
	if args[len(args)-1] != "./big" {
		t.Fatalf("shard %s = %q, want the package last", part, out)
	}
	excluded := map[string]bool{}
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] != "-E" {
			t.Fatalf("shard %s = %q, want -E pairs before the package", part, out)
		}
		excluded[strings.TrimSuffix(strings.TrimPrefix(strings.ReplaceAll(args[i+1], `\.`, "."), "^"), "$")] = true
	}
	return slices.DeleteFunc(slices.Clone(all), func(f string) bool { return excluded[f] })
}

func TestNamesListsEachPartOfASplitShard(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{"ci/mutation-shards.json": splitShards})

	out, err := runIn(t, dir, "names")

	if err != nil || out != `["big-1","big-2","rest"]`+"\n" {
		t.Errorf("names = %q, %v", out, err)
	}
}

func TestEachFileIsMutatedInExactlyOnePart(t *testing.T) {
	t.Parallel()
	sizes := map[string]int{"a.go": 40, "b.go": 30, "c.go": 20, "d.go": 10}
	dir := bigPackage(t, sizes)
	all := slices.Sorted(maps.Keys(sizes))

	first, second := mutated(t, dir, "big-1", all), mutated(t, dir, "big-2", all)

	if len(first) == 0 || len(second) == 0 {
		t.Errorf("parts %v and %v: each part needs files", first, second)
	}
	if got := slices.Sorted(slices.Values(append(first, second...))); !slices.Equal(got, all) {
		t.Errorf("parts %v and %v together mutate %v, want each of %v once", first, second, got, all)
	}
}

func TestThePartsHaveAboutTheSameNumberOfMutants(t *testing.T) {
	t.Parallel()
	sites := map[string]int{"a.go": 100, "b.go": 60, "c.go": 50, "d.go": 10}
	dir := bigPackage(t, sites)
	all := slices.Sorted(maps.Keys(sites))

	for _, part := range []string{"big-1", "big-2"} {
		total := 0
		for _, f := range mutated(t, dir, part, all) {
			total += sites[f]
		}
		if total != 110 {
			t.Errorf("%s holds %d additions, want half of 220", part, total)
		}
	}
}

func TestCommentsAndStringsHoldNoMutants(t *testing.T) {
	t.Parallel()
	wordy := "package big\n\n// " + strings.Repeat("a + b < c ", 500) + "\nvar s = \"" + strings.Repeat("a - b ", 500) + "\"\n"
	dir := repo(t, map[string]string{
		"ci/mutation-shards.json": splitShards, "big/big_test.go": "package big\n",
		"big/wordy.go": wordy, "big/a.go": additions("a.go", 4), "big/b.go": additions("b.go", 2), "big/c.go": additions("c.go", 1),
	})
	all := []string{"a.go", "b.go", "c.go", "wordy.go"}

	first := mutated(t, dir, "big-1", all)

	if !slices.Equal(first, []string{"a.go"}) {
		t.Errorf("big-1 mutates %v, want a.go alone: wordy.go is long but has no mutants", first)
	}
}

func TestAShardThatIsNotSplitExcludesNothing(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{"ci/mutation-shards.json": shards})

	out, err := runIn(t, dir, "shard", "big", "./...")

	if err != nil || out != "./big\n" {
		t.Errorf("shard big = %q, %v", out, err)
	}
}

func TestASplitNeedsAFileForEachPart(t *testing.T) {
	t.Parallel()
	dir := bigPackage(t, map[string]int{"a.go": 10})

	_, err := runIn(t, dir, "shard", "big-1", "./...")

	if err == nil || !strings.Contains(err.Error(), "too few for 2 parts") {
		t.Errorf("shard big-1 = %v, want an error", err)
	}
}

func TestPartsConfigErrors(t *testing.T) {
	t.Parallel()
	for name, config := range map[string]string{
		"one part":         `{"shards": [{"name": "a", "paths": ["./a"], "parts": 1}, {"name": "rest"}]}`,
		"two packages":     `{"shards": [{"name": "a", "paths": ["./a", "./b"], "parts": 2}, {"name": "rest"}]}`,
		"a pattern":        `{"shards": [{"name": "a", "paths": ["./a/..."], "parts": 2}, {"name": "rest"}]}`,
		"no package":       `{"shards": [{"name": "a", "parts": 2}, {"name": "rest", "paths": ["./b"]}]}`,
		"a part name used": `{"shards": [{"name": "a", "paths": ["./a"], "parts": 2}, {"name": "a-1", "paths": ["./b"]}, {"name": "rest"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := repo(t, map[string]string{"ci/mutation-shards.json": config})

			_, err := runIn(t, dir, "names")

			if err == nil {
				t.Errorf("no error for %s", config)
			}
		})
	}
}

func TestMergeSumsTheParts(t *testing.T) {
	t.Parallel()
	dir := reports(t, map[string][3]int{"big-1": {40, 10, 0}, "big-2": {50, 0, 5}, "rest": {10, 0, 0}})
	if err := os.WriteFile(filepath.Join(dir, "ci/mutation-shards.json"), []byte(splitShards), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runIn(t, dir, "merge", "-o", "merged.json", "reports")

	for _, want := range []string{"| big-1 | 40 | 10 | 0 |", "| big-2 | 50 | 0 | 5 |", "| **All** | 100 | 10 | 5 |"} {
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("merge = %v; the summary does not hold %q:\n%s", err, want, out)
		}
	}
}

func TestASplitOfAMissingPackageFails(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{"ci/mutation-shards.json": splitShards})

	_, err := runIn(t, dir, "shard", "big-1", "./...")

	if err == nil {
		t.Error("shard big-1 of a missing package gave no error")
	}
}

func TestPlanRunsOnlyThePartThatHoldsTheChangedFile(t *testing.T) {
	t.Parallel()
	all := []string{"a.go", "b.go", "c.go", "d.go"}
	dir := bigPackage(t, map[string]int{"a.go": 9, "b.go": 7, "c.go": 5, "d.go": 3})
	for _, file := range all {
		out, err := runIn(t, dir, "plan", "big/"+file)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		if err := json.Unmarshal([]byte(out), &names); err != nil || len(names) != 1 {
			t.Fatalf("plan big/%s = %q, %v; want one part", file, out, err)
		}
		if got := mutated(t, dir, names[0], all); !slices.Contains(got, file) {
			t.Errorf("plan big/%s = %s, but that part mutates %v", file, names[0], got)
		}
	}
}

func TestPlanOfAMissingSplitPackageFails(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{"ci/mutation-shards.json": splitShards})

	if _, err := runIn(t, dir, "plan", "rest/x.go"); err == nil {
		t.Error("plan with a split of a missing package = nil, want an error")
	}
}
