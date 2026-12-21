package records

import (
	"strings"
	"testing"
	"time"
)

func rec(id, addr, value, session, unit string, minute int) Record {
	return Record{
		ID: id, Addr: addr, Kind: "name", Value: value, Session: session, Unit: unit,
		TS: time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC),
	}
}

func ids(list []Record) string {
	var out []string
	for _, r := range list {
		out = append(out, r.ID)
	}
	return strings.Join(out, ",")
}

func TestReduce(t *testing.T) {
	t.Parallel()
	owner := func(addr string) string {
		if addr == "0x10" {
			return "region:a"
		}
		return ""
	}
	sup := rec("c/1", "0x30", "pick", "c", "", 9)
	sup.Supersedes, sup.Lead = "a/4", true
	weak := rec("b/5", "0x40", "late", "b", "", 9)
	weak.Supersedes = "a/5"
	list := []Record{
		rec("a/1", "0x10", "old", "a", "region:a", 1),
		rec("a/2", "0x10", "main", "a", "region:a", 2), // rule 1: replaces a/1
		rec("b/1", "0x10", "other", "b", "", 3),        // rule 3: the owner wins
		rec("a/3", "0x20", "same", "a", "", 1),
		rec("b/2", "0x20", "same", "b", "", 2), // rule 4: one value
		rec("a/4", "0x30", "x", "a", "", 1),
		rec("b/3", "0x30", "y", "b", "", 2),
		sup, // rule 2: the lead replaces a/4, and wins 0x30
		rec("a/5", "0x40", "p", "a", "", 1),
		weak, // not the lead or owner: a plain record, so a conflict
	}
	merged, conflicts := Reduce(list, owner)
	if got := ids(merged); got != "a/2,b/2,c/1,a/5,b/5" {
		t.Errorf("merged = %s", got)
	}
	if len(conflicts) != 1 || conflicts[0].Addr != "0x40" || ids(conflicts[0].Records) != "a/5,b/5" {
		t.Errorf("conflicts = %+v", conflicts)
	}
	md := string(Markdown(conflicts))
	if !strings.Contains(md, "| `0x40` | `name` | `b/5` | `b` | `late` |") {
		t.Errorf("markdown = %s", md)
	}
	if !strings.Contains(string(Markdown(nil)), "No conflicts.") {
		t.Error("markdown without conflicts")
	}
	if got := code("a|b\n`c`"); got != "`a\\|b 'c'`" {
		t.Errorf("code = %s", got)
	}
}

func TestParseAndLines(t *testing.T) {
	t.Parallel()
	list := []Record{rec("a/1", "0x10", "main", "a", "u", 1), rec("a/2", "0x20", "f", "a", "", 2)}
	b := append(Lines(list), '\n')
	got, err := Parse("f", b)
	if err != nil || ids(got) != "a/1,a/2" || !got[0].TS.Equal(list[0].TS) {
		t.Errorf("Parse = %v, %v", got, err)
	}
	if _, err := Parse("f", []byte("{}\nnot json\n")); err == nil || !strings.Contains(err.Error(), "f, line 2") {
		t.Errorf("a bad line = %v", err)
	}
}

// A value is as long as a tool call allows, and Parse must read each line that Lines writes. Else one record stops
// every merge.
func TestParseReadsALongRecord(t *testing.T) {
	t.Parallel()
	list := []Record{rec("a/1", "0x10", strings.Repeat("x", 2<<20), "a", "u", 1)}

	got, err := Parse("f", Lines(list))

	if err != nil || len(got) != 1 || got[0].Value != list[0].Value {
		t.Errorf("Parse = %d records, %v", len(got), err)
	}
}
