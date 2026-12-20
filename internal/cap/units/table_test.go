package units

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
	"github.com/Altirix/switchboard/internal/units"
)

func TestTakeAndRelease(t *testing.T) {
	t.Parallel()
	var tb Table
	a := Claim{Unit: "u1", Session: "A"}
	if err := tb.Take(a, 1); err != nil {
		t.Fatal(err)
	}
	if err := tb.Take(a, 1); err != nil {
		t.Errorf("a second take by the holder: %v", err)
	}
	if err := tb.Take(Claim{Unit: "u2", Session: "A"}, 1); !errors.Is(err, ErrTooMany) {
		t.Errorf("over the limit: %v", err)
	}
	if err := tb.Take(Claim{Unit: "u2", Session: "A"}, 2); err != nil {
		t.Errorf("under a limit of 2: %v", err)
	}
	if err := tb.Take(Claim{Unit: "u1", Session: "B"}, 1); !errors.Is(err, ErrHeld) {
		t.Errorf("a held unit: %v", err)
	}
	if h, ok := tb.Holder("u1"); !ok || h.Session != "A" {
		t.Errorf("holder = %+v", h)
	}
	if len(tb.Held("A")) != 2 || len(tb.Held("B")) != 0 {
		t.Errorf("held = %+v", tb.Claims)
	}
	if tb.Release("u1", "B") {
		t.Error("B does not hold u1")
	}
	if !tb.Release("u1", "A") {
		t.Error("A holds u1")
	}
	if _, ok := tb.Holder("u1"); ok {
		t.Error("u1 is free")
	}
	if !tb.Forget("A") || tb.Forget("A") || len(tb.Claims) != 0 {
		t.Errorf("forget = %+v", tb.Claims)
	}
}

func TestTableBreak(t *testing.T) {
	t.Parallel()
	var tb Table
	_ = tb.Take(Claim{Unit: "u1", Session: "A"}, 1)
	if _, ok := tb.Break("none"); ok {
		t.Error("break of a free unit")
	}
	if c, ok := tb.Break("u1"); !ok || c.Session != "A" {
		t.Errorf("break = %+v, %v", c, ok)
	}
	if err := tb.Take(Claim{Unit: "u1", Session: "A"}, 1); !errors.Is(err, ErrBroken) {
		t.Errorf("the holder takes it again: %v", err)
	}
	if err := tb.Take(Claim{Unit: "u1", Session: "B"}, 1); err != nil {
		t.Errorf("another session takes it: %v", err)
	}
	if !tb.Forget("A") || len(tb.Broken) != 0 {
		t.Errorf("forget drops the broken mark: %+v", tb.Broken)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tb.Park("B", now)
	if _, ok := tb.Break("u1"); !ok || len(tb.Broken) != 0 {
		t.Errorf("a parked holder gets no broken mark: %+v", tb.Broken)
	}
}

func TestParkAndExpire(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var tb Table
	_ = tb.Take(Claim{Unit: "u1", Session: "A"}, 1)
	_ = tb.Take(Claim{Unit: "u2", Session: "B"}, 1)
	if !tb.Park("A", now) || tb.Park("A", now.Add(time.Hour)) {
		t.Error("park changes once")
	}
	if h, _ := tb.Holder("u1"); !h.Parked.Equal(now) {
		t.Errorf("parked = %v", h.Parked)
	}
	if tb.Expire(now.Add(ParkedFor - 1)) {
		t.Error("expired too early")
	}
	if !tb.Expire(now.Add(ParkedFor)) {
		t.Error("not expired at ParkedFor")
	}
	if _, ok := tb.Holder("u1"); ok {
		t.Error("u1 is free")
	}
	if _, ok := tb.Holder("u2"); !ok {
		t.Error("a live claim does not expire")
	}
}

func TestDenied(t *testing.T) {
	t.Parallel()
	list := []units.Unit{
		{ID: "board:main", Paths: []string{"boards/main/", "shared.txt"}},
		{ID: "board:io", Paths: []string{"boards/io/", "shared.txt"}},
		{ID: "libs", Paths: []string{"lib/"}},
	}
	var tb Table
	_ = tb.Take(Claim{Unit: "board:main", Session: "A"}, 1)
	if !tb.SetBranch("A", "agent/a") || tb.SetBranch("A", "agent/a") {
		t.Error("set branch changes once")
	}
	if got, held := tb.Denied(list, "agent/a"); !reflect.DeepEqual(got, []string{"boards/io/", "lib/"}) ||
		!reflect.DeepEqual(held, []string{"boards/main/", "shared.txt"}) {
		t.Errorf("denied for the holder = %v, held %v", got, held)
	}
	if got, held := tb.Denied(list, "agent/b"); !reflect.DeepEqual(got, []string{"boards/main/", "shared.txt", "boards/io/", "lib/"}) || held != nil {
		t.Errorf("denied for another branch = %v, held %v", got, held)
	}
}

// A sheet unit inside a board folder: its holder may push the sheet, and nothing else of the board.
func TestTheGateLetsTheHolderOfASubUnitPushIt(t *testing.T) {
	t.Parallel()
	list := []units.Unit{
		{ID: "board:main", Paths: []string{"boards/main/"}},
		{ID: "sheet:power", Paths: []string{"boards/main/power.kicad_sch"}},
	}
	var tb Table
	_ = tb.Take(Claim{Unit: "sheet:power", Session: "A", Branch: "agent/a"}, 1)
	denied, held := tb.Denied(list, "agent/a")
	pol := gate.Policy{AllowedBranch: "agent/a", AllPaths: true, DeniedPaths: denied, HeldPaths: held}

	for path, want := range map[string]bool{"boards/main/power.kicad_sch": true, "boards/main/main.kicad_pcb": false} {
		u := gate.Update{Ref: "refs/heads/agent/a", Old: strings.Repeat("0", 40), New: strings.Repeat("1", 40), Change: gate.Change{Paths: []string{path}}}
		if r := gate.Check(pol, u); (r == nil) != want {
			t.Errorf("%s: refusal %v; want pass %v", path, r, want)
		}
	}
}
