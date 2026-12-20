package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repo makes a folder with the given files, and returns its path.
func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runIn(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(t.Context(), args, dir, &out)
	return out.String(), err
}

const shards = `{"shards": [
	{"name": "big", "paths": ["./big"]},
	{"name": "lib", "paths": ["./lib/..."]},
	{"name": "rest"}]}`

const thresholds = "unleash:\n  threshold:\n    efficacy: 90\n    mutant-coverage: 80\n"

func TestNamesListsTheShardsInOrder(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{"ci/mutation-shards.json": shards})

	out, err := runIn(t, dir, "names")

	if err != nil || out != `["big","lib","rest"]`+"\n" {
		t.Errorf("names = %q, %v", out, err)
	}
}

func TestShardWithPathsGivesItsPaths(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{"ci/mutation-shards.json": shards})

	out, err := runIn(t, dir, "shard", "lib", "./...")

	if err != nil || out != "./lib/...\n" {
		t.Errorf("shard lib = %q, %v", out, err)
	}
}

func TestShardWithoutPathsTakesEveryOtherPackage(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{
		"ci/mutation-shards.json": shards,
		"go.mod":                  "module example.com/m\n\ngo 1.24\n",
		"big/big.go":              "package big\n",
		"lib/a/a.go":              "package a\n",
		"lib/b/b.go":              "package b\n",
		"libx/x.go":               "package libx\n",
		"tool/tool.go":            "package main\n",
	})

	out, err := runIn(t, dir, "shard", "rest", "./...")

	if err != nil || out != "./libx ./tool\n" {
		t.Errorf("shard rest = %q, %v", out, err)
	}
}

func TestShardWithoutPathsRefusesWhenNothingIsLeft(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{
		"ci/mutation-shards.json": shards,
		"go.mod":                  "module example.com/m\n\ngo 1.24\n",
		"big/big.go":              "package big\n",
	})

	_, err := runIn(t, dir, "shard", "rest", "./...")

	if err == nil || !strings.Contains(err.Error(), "no packages") {
		t.Errorf("shard rest = %v, want an error", err)
	}
}

func TestShardRefusesAnUnknownName(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{"ci/mutation-shards.json": shards})

	_, err := runIn(t, dir, "shard", "nope", "./...")

	if err == nil || !strings.Contains(err.Error(), `no shard "nope"`) {
		t.Errorf("shard nope = %v", err)
	}
}

func TestConfigErrors(t *testing.T) {
	t.Parallel()
	for name, config := range map[string]string{
		"not json":                `{`,
		"a name twice":            `{"shards": [{"name": "a", "paths": ["./a"]}, {"name": "a"}]}`,
		"an empty name":           `{"shards": [{"name": "", "paths": ["./a"]}, {"name": "rest"}]}`,
		"no shard for the rest":   `{"shards": [{"name": "a", "paths": ["./a"]}]}`,
		"two shards for the rest": `{"shards": [{"name": "a"}, {"name": "b"}]}`,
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

func TestUsageErrors(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{"ci/mutation-shards.json": shards})
	for name, args := range map[string][]string{
		"no command":           nil,
		"an unknown command":   {"split"},
		"an unknown flag":      {"names", "-x"},
		"a shard with no name": {"shard"},
		"a merge with no out":  {"merge", "reports"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := runIn(t, dir, args...)

			if err == nil {
				t.Errorf("no error for %v", args)
			}
		})
	}
}

// reports makes a repo with the shards, the thresholds, and a report for each shard with the given killed and lived.
func reports(t *testing.T, counts map[string][3]int) string {
	t.Helper()
	files := map[string]string{"ci/mutation-shards.json": shards, ".gremlins.yaml": thresholds}
	for name, c := range counts {
		b, err := json.Marshal(map[string]any{
			"mutants_killed": c[0], "mutants_lived": c[1], "mutants_not_covered": c[2], "mutants_total": c[0] + c[1] + c[2],
			"test_efficacy": percent(c[0], c[0]+c[1]),
		})
		if err != nil {
			t.Fatal(err)
		}
		files["reports/mutation-"+name+".json"] = string(b)
	}
	return repo(t, files)
}

func TestMergeSumsTheShards(t *testing.T) {
	t.Parallel()
	dir := reports(t, map[string][3]int{"big": {90, 10, 0}, "lib": {50, 0, 5}, "rest": {45, 5, 5}})

	out, err := runIn(t, dir, "merge", "-o", "merged.json", "reports")
	if err != nil {
		t.Fatalf("merge = %v\n%s", err, out)
	}
	var got report
	b, err := os.ReadFile(filepath.Join(dir, "merged.json")) //nolint:gosec // The test made the path.
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got.Killed != 185 || got.Lived != 15 || got.NotCovered != 10 || got.Total != 210 || got.TestEfficacy != 92.5 {
		t.Errorf("merged = %+v", got)
	}
}

func TestMergeShowsEachShardAndTheTotal(t *testing.T) {
	t.Parallel()
	dir := reports(t, map[string][3]int{"big": {90, 10, 0}, "lib": {50, 0, 5}, "rest": {45, 5, 5}})

	out, _ := runIn(t, dir, "merge", "-o", "merged.json", "reports")

	for _, want := range []string{"| big | 90 | 10 | 0 | 90.00% |", "| **All** | 185 | 15 | 10 | **92.50%** |", "Test efficacy 92.50% passes"} {
		if !strings.Contains(out, want) {
			t.Errorf("the summary does not hold %q:\n%s", want, out)
		}
	}
}

func TestMergeFailsUnderTheEfficacyThreshold(t *testing.T) {
	t.Parallel()
	dir := reports(t, map[string][3]int{"big": {80, 20, 0}, "lib": {10, 0, 0}, "rest": {10, 0, 0}})

	out, err := runIn(t, dir, "merge", "-o", "merged.json", "reports")

	if !errors.Is(err, errFailed) || !strings.Contains(out, "Test efficacy 83.33% is under the threshold of 90%") {
		t.Errorf("merge = %v\n%s", err, out)
	}
}

func TestMergeFailsUnderTheCoverageThreshold(t *testing.T) {
	t.Parallel()
	dir := reports(t, map[string][3]int{"big": {50, 0, 50}, "lib": {10, 0, 0}, "rest": {10, 0, 0}})

	out, err := runIn(t, dir, "merge", "-o", "merged.json", "reports")

	if !errors.Is(err, errFailed) || !strings.Contains(out, "Mutant coverage 58.33% is under the threshold of 80%") {
		t.Errorf("merge = %v\n%s", err, out)
	}
}

func TestMergeRefusesAMissingShard(t *testing.T) {
	t.Parallel()
	dir := reports(t, map[string][3]int{"big": {90, 10, 0}, "lib": {50, 0, 5}})

	_, err := runIn(t, dir, "merge", "-o", "merged.json", "reports")

	if err == nil || !strings.Contains(err.Error(), "shard rest") {
		t.Errorf("merge = %v, want an error for the missing shard", err)
	}
}

func TestMergeRefusesThresholdsItCannotRead(t *testing.T) {
	t.Parallel()
	for name, config := range map[string]string{
		"no coverage":        "unleash:\n  threshold:\n    efficacy: 90\n",
		"not a number":       "unleash:\n  threshold:\n    efficacy: high\n    mutant-coverage: 80\n",
		"an empty threshold": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := reports(t, map[string][3]int{"big": {1, 0, 0}, "lib": {1, 0, 0}, "rest": {1, 0, 0}})
			if err := os.WriteFile(filepath.Join(dir, ".gremlins.yaml"), []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}

			_, err := runIn(t, dir, "merge", "-o", "merged.json", "reports")

			if err == nil || errors.Is(err, errFailed) {
				t.Errorf("merge = %v, want a config error", err)
			}
		})
	}
}

func TestMergeOfNoMutantsPasses(t *testing.T) {
	t.Parallel()
	dir := reports(t, map[string][3]int{"big": {0, 0, 0}, "lib": {0, 0, 0}, "rest": {0, 0, 0}})

	_, err := runIn(t, dir, "merge", "-o", "merged.json", "reports")
	if err != nil {
		t.Errorf("merge of empty shards = %v", err)
	}
}

func TestPlanListsOnlyTheShardsOfTheChangedFiles(t *testing.T) {
	t.Parallel()
	dir := repo(t, map[string]string{"ci/mutation-shards.json": shards})
	for files, want := range map[string]string{
		"big/big.go":                 `["big"]`,
		"lib/a/a.go libx/x.go":       `["lib","rest"]`,
		"tool/tool.go big/b.go":      `["big","rest"]`,
		"":                           `[]`,
		"lib/a/a.go lib/b/deep/b.go": `["lib"]`,
	} {
		out, err := runIn(t, dir, append([]string{"plan"}, strings.Fields(files)...)...)

		if err != nil || out != want+"\n" {
			t.Errorf("plan %s = %q, %v; want %s", files, out, err, want)
		}
	}
}

func TestPartialMergeLeavesOutTheShardsThatDidNotRun(t *testing.T) {
	t.Parallel()
	dir := reports(t, map[string][3]int{"big": {90, 10, 0}})

	out, err := runIn(t, dir, "merge", "-partial", "-o", "merged.json", "reports")

	if err != nil || !strings.Contains(out, "| **All** | 90 | 10 | 0 | **90.00%** |") || strings.Contains(out, "| rest |") {
		t.Errorf("partial merge = %v\n%s", err, out)
	}
}
