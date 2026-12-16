package units

import (
	"reflect"
	"strings"
	"testing"
)

var boards = Rule{Match: "boards/*/*.kicad_pcb", ID: "board:{stem}", Paths: []string{"{dir}/"}}

func TestRuleCheck(t *testing.T) {
	t.Parallel()
	if err := boards.Check(); err != nil {
		t.Errorf("a good rule: %v", err)
	}
	for _, r := range []Rule{
		{ID: "x", Paths: []string{"x"}},
		{Match: "[", ID: "x", Paths: []string{"x"}},
		{Match: "*", Paths: []string{"x"}},
		{Match: "*", ID: "x"},
	} {
		if err := r.Check(); err == nil {
			t.Errorf("%+v must fail", r)
		}
	}
}

func TestDiscover(t *testing.T) {
	t.Parallel()
	files := []string{
		"boards/main/main.kicad_pcb", "boards/main/main.kicad_sch", "boards/io/io.kicad_pcb",
		"boards/io/io-old.kicad_pcb", "lib/x.kicad_sym", "top.kicad_pcb", "boards/bad/x y.kicad_pcb",
	}
	libs := Rule{Match: "lib/*.kicad_sym", ID: "libs", Paths: []string{"lib/", "{dir}/{name}"}}
	got := Discover(files, []Rule{boards, libs, {Match: "boards/io/*.kicad_pcb", ID: "board:io", Paths: []string{"other/"}}})
	want := []Unit{
		{ID: "board:io", Paths: []string{"boards/io/"}},
		{ID: "board:io-old", Paths: []string{"boards/io/"}},
		{ID: "board:main", Paths: []string{"boards/main/"}},
		{ID: "libs", Paths: []string{"lib/", "lib/x.kicad_sym"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("units = %+v\nwant %+v", got, want)
	}
	if got := Discover(files, []Rule{{Match: "*.kicad_pcb", ID: "root", Paths: []string{"{dir}/"}}}); len(got) != 0 {
		t.Errorf("a path of the root folder is not a folder entry: %+v", got)
	}
	if got := Discover(nil, []Rule{boards}); got != nil {
		t.Errorf("no files = %+v", got)
	}
}

func TestForSamples(t *testing.T) {
	t.Parallel()
	got := ForSamples([]Sample{{Name: "fw.bin", SHA256: "0123456789abcdef"}, {Name: "x", SHA256: "abc"}}, SampleRule{Paths: []string{"notes/{sha8}/", "names/{name}"}})
	want := []Unit{
		{ID: "sample:fw.bin", Paths: []string{"notes/01234567/", "names/fw.bin"}, Sample: "fw.bin"},
		{ID: "sample:x", Paths: []string{"notes/abc/", "names/x"}, Sample: "x"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("units = %+v", got)
	}
	if got := ForSamples([]Sample{{Name: "a b", SHA256: "1"}}, SampleRule{}); len(got) != 0 {
		t.Errorf("a name with a space is no unit id: %+v", got)
	}
	if got := ForSamples([]Sample{{Name: "..", SHA256: "1"}}, SampleRule{Paths: []string{"{name}/"}}); len(got) != 0 {
		t.Errorf("a path that climbs out is left out: %+v", got)
	}
}

func TestValidID(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]bool{
		"board:main": true, "": false, "a b": false, "a\tb": false, "a\x00b": false,
		strings.Repeat("u", 200): true, strings.Repeat("u", 201): false,
	} {
		if ValidID(id) != want {
			t.Errorf("ValidID(%q) != %v", id, want)
		}
	}
}

func TestFindAndOwner(t *testing.T) {
	t.Parallel()
	list := []Unit{
		{ID: "board:main", Paths: []string{"boards/main/"}},
		{ID: "sheet:power", Paths: []string{"boards/main/power.kicad_sch"}},
		{ID: "libs", Paths: []string{"lib/"}},
	}
	if u, ok := Find(list, "libs"); !ok || u.ID != "libs" {
		t.Errorf("find = %+v, %v", u, ok)
	}
	if _, ok := Find(list, "none"); ok {
		t.Error("find of an unknown unit")
	}
	for p, want := range map[string]string{
		"boards/main/main.kicad_pcb": "board:main", "boards/main/power.kicad_sch": "sheet:power",
		"lib/a": "libs", "README.md": "", "boards/main": "",
	} {
		u, ok := Owner(list, p)
		if u.ID != want || ok != (want != "") {
			t.Errorf("owner of %s = %q, %v", p, u.ID, ok)
		}
	}
}

func TestPlan(t *testing.T) {
	t.Parallel()
	p, err := ParsePlan([]byte(`{"units":[{"id":"board:io","paths":["boards/io/"],"requires":["iface:a"]},{"id":"sheet:power","paths":["boards/main/power.kicad_sch"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	found := []Unit{{ID: "board:io", Paths: []string{"x/"}}, {ID: "board:main", Paths: []string{"boards/main/"}}}
	got := Merge(found, p)
	if len(got) != 3 || got[0].ID != "board:io" || got[0].Paths[0] != "boards/io/" || got[2].ID != "sheet:power" {
		t.Errorf("Merge = %+v", got)
	}
	if found[0].Paths[0] != "x/" {
		t.Error("Merge changed its input")
	}
	for name, body := range map[string]string{
		"not JSON":       `{`,
		"unknown field":  `{"units":[],"extra":1}`,
		"bad id":         `{"units":[{"id":"a b","paths":["x"]}]}`,
		"no paths":       `{"units":[{"id":"a"}]}`,
		"bad path":       `{"units":[{"id":"a","paths":["../x"]}]}`,
		"a sample":       `{"units":[{"id":"a","paths":["x"],"sample":"s"}]}`,
		"needs itself":   `{"units":[{"id":"a","paths":["x"],"requires":["a"]}]}`,
		"twice":          `{"units":[{"id":"a","paths":["x"]},{"id":"a","paths":["y"]}]}`,
		"a bad requires": `{"units":[{"id":"a","paths":["x"],"requires":[""]}]}`,
	} {
		if _, err := ParsePlan([]byte(body)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if err := (Plan{Units: make([]Unit, MaxPlanUnits+1)}).Check(); err == nil {
		t.Error("too many units: no error")
	}
}
