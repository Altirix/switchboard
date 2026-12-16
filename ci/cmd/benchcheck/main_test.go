package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const baseOut = `goos: linux
pkg: example
BenchmarkA-4   	 1000	 100 ns/op	 1000 B/op	 10 allocs/op
BenchmarkA-4   	 1000	 120 ns/op	 1000 B/op	 10 allocs/op
BenchmarkA-4   	 1000	 110 ns/op	 1000 B/op	 10 allocs/op
BenchmarkGone-4	 1000	 5 ns/op
PASS
`

func write(t *testing.T, name, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func configFile(t *testing.T) string {
	t.Helper()
	return write(t, "bench.json", `{"limits":{"ns/op":50,"B/op":10,"allocs/op":10},"slack":{"B/op":256,"allocs/op":2}}`)
}

func TestCompare(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, head, want string
		fails            bool
	}{
		{name: "same", head: "BenchmarkA-8 10 110 ns/op 1000 B/op 10 allocs/op\n", want: "| BenchmarkA | ns/op | 110 | 110 | +0.0% | ok |"},
		{name: "slower in the limit", head: "BenchmarkA-8 10 160 ns/op 1000 B/op 10 allocs/op\n", want: "+45.5% | ok"},
		{name: "too slow", head: "BenchmarkA-8 10 170 ns/op 1000 B/op 10 allocs/op\n", want: "over the limit of +50%", fails: true},
		{name: "allocations in the slack", head: "BenchmarkA 10 110 ns/op 1000 B/op 12 allocs/op\n", want: "+20.0% | ok"},
		{name: "too many allocations", head: "BenchmarkA 10 110 ns/op 1000 B/op 13 allocs/op\n", want: "over the limit of +10%", fails: true},
		{name: "too many bytes", head: "BenchmarkA 10 110 ns/op 1300 B/op 10 allocs/op\n", want: "| BenchmarkA | B/op | 1000 | 1300 | +30.0% | **over", fails: true},
		{name: "new and gone", head: "BenchmarkNew 10 1 ns/op\n", want: "| BenchmarkNew | | | | | new |\n| BenchmarkA | | | | | gone |"},
		{name: "only one unit", head: "BenchmarkA 10 110 ns/op\n", want: "| BenchmarkA | ns/op | 110 | 110 | +0.0% | ok |\n| BenchmarkGone"},
		{name: "faster", head: "BenchmarkA 10 50 ns/op 900 B/op 5 allocs/op\n", want: "-54.5% | ok"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			err := run([]string{"-config", configFile(t), write(t, "base.txt", baseOut), write(t, "new.txt", tc.head)}, &out, &out)
			if tc.fails != errors.Is(err, errSlower) {
				t.Errorf("err = %v, want a failure: %v", err, tc.fails)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("output does not hold %q:\n%s", tc.want, out.String())
			}
		})
	}
}

func TestMedianOfAnEvenCount(t *testing.T) {
	t.Parallel()
	if got := median([]float64{4, 1, 3, 2}); got != 2.5 {
		t.Errorf("median = %v", got)
	}
}

func TestAGrowthFromZero(t *testing.T) {
	t.Parallel()
	c := config{Limits: map[string]float64{"B/op": 10}, Slack: map[string]float64{"B/op": 256}}
	if ok, _ := c.verdict("B/op", 0, 300); ok {
		t.Error("a growth from zero past the slack must fail")
	}
	if ok, _ := c.verdict("B/op", 0, 100); !ok {
		t.Error("a growth from zero in the slack must pass")
	}
}

func TestErrors(t *testing.T) {
	t.Parallel()
	good := write(t, "base.txt", baseOut)
	tests := map[string][]string{
		"one file":   {"-config", configFile(t), good},
		"bad flag":   {"-x"},
		"no config":  {"-config", filepath.Join(t.TempDir(), "none.json"), good, good},
		"bad config": {"-config", write(t, "c.json", "{"), good, good},
		"no limits":  {"-config", write(t, "c.json", "{}"), good, good},
		"no base":    {"-config", configFile(t), filepath.Join(t.TempDir(), "none"), good},
		"no new":     {"-config", configFile(t), good, filepath.Join(t.TempDir(), "none")},
		"bad value":  {"-config", configFile(t), good, write(t, "n.txt", "BenchmarkA 10 1e ns/op\n")},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			if err := run(args, &out, &out); err == nil || errors.Is(err, errSlower) {
				t.Errorf("err = %v, want an input error", err)
			}
		})
	}
}

func TestParseSkipsOtherLines(t *testing.T) {
	t.Parallel()
	r, err := parse(strings.NewReader("BenchmarkX\nBenchmarkY many 1 ns/op\nBenchmarkZ 1 2 ns/op extra\nok x 1s\n"))
	if err != nil || len(r) != 0 {
		t.Errorf("parse = %v, %v; want nothing", r, err)
	}
}
