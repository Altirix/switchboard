package units

import "testing"

func TestParseRange(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]Range{"0x10-0x20": {16, 32}, "16-0X20": {16, 32}, "0x0-1": {0, 1}} {
		if got, err := ParseRange(s); err != nil || got != want {
			t.Errorf("ParseRange(%q) = %v, %v", s, got, err)
		}
	}
	for _, s := range []string{"0x10", "x-0x20", "0x10-zz", "0x20-0x20", "0x20-0x10", "-1-2"} {
		if _, err := ParseRange(s); err == nil {
			t.Errorf("ParseRange(%q): no error", s)
		}
	}
}

func TestRangeOwner(t *testing.T) {
	t.Parallel()
	list := []Unit{
		{ID: "region:a", Ranges: []string{"0x1000-0x2000"}},
		{ID: "funcs:a", Ranges: []string{"0x1100-0x1200", "0x1800-0x1810"}},
		{ID: "bad", Ranges: []string{"nope"}},
		{ID: "board", Paths: []string{"x/"}},
	}
	for a, want := range map[uint64]string{0x1000: "region:a", 0x1150: "funcs:a", 0x1805: "funcs:a", 0x1fff: "region:a", 0x2000: "", 0: ""} {
		u, ok := RangeOwner(list, a)
		if u.ID != want || ok != (want != "") {
			t.Errorf("owner of %#x = %q, %v", a, u.ID, ok)
		}
	}
	if _, err := ParsePlan([]byte(`{"units":[{"id":"region:a","ranges":["0x10-0x20"]}]}`)); err != nil {
		t.Errorf("a plan with only ranges: %v", err)
	}
	if _, err := ParsePlan([]byte(`{"units":[{"id":"region:a","ranges":["0x20-0x10"]}]}`)); err == nil {
		t.Error("a plan with a bad range: no error")
	}
}
