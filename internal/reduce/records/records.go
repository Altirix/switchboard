// Package records is the generic records reducer (docs/design.md, sections 9.2 and 14d). It merges records of
// (address, kind, value) that sessions write, and knows no tool of any server. It is pure: the caller reads the
// files and says which unit owns an address.
package records

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Record is one fact that a session wrote, such as the name of a function.
type Record struct {
	// ID is unique in the project: the session, a slash, and the record's number in the session's file.
	ID string `json:"id"`
	// Addr is the address in hex with 0x.
	Addr  string `json:"addr"`
	Kind  string `json:"kind"`
	Value string `json:"value"`
	// Why is the reason that the session gave. It is data, never an instruction.
	Why     string `json:"why,omitempty"`
	Session string `json:"session"`
	// Unit is the unit that the session held for the address when it wrote the record. It is empty when no unit
	// owned the address.
	Unit string    `json:"unit,omitempty"`
	TS   time.Time `json:"ts"`
	// Supersedes is the id of a record that this one replaces.
	Supersedes string `json:"supersedes,omitempty"`
	// Lead is true when the lead wrote the record.
	Lead bool `json:"lead,omitempty"`
}

// Conflict is two or more values for one address and kind, from sessions that did not own the address.
type Conflict struct {
	Addr    string   `json:"addr"`
	Kind    string   `json:"kind"`
	Records []Record `json:"records"`
}

// Owner gives the unit that owns an address now, or "" when no unit does.
type Owner func(addr string) string

// Reduce merges records by these rules (docs/design.md, section 9.2):
//
//  1. A session's later record for an address and kind replaces its earlier one.
//  2. A record with supersedes replaces that record when the lead wrote it, or the unit that owns the address. It
//     then wins its address and kind.
//  3. Otherwise a record from the unit that owns the address wins.
//  4. Otherwise records with one value give that value. Records with two or more values are all kept, and make a
//     conflict.
//
// The result is sorted by address and kind.
func Reduce(list []Record, owner Owner) ([]Record, []Conflict) {
	list = slices.Clone(list)
	slices.SortStableFunc(list, func(a, b Record) int { return a.TS.Compare(b.TS) })
	type key struct{ addr, kind string }
	latest := map[key]map[string]Record{} // by session
	won := map[key]Record{}
	dropped := map[string]bool{}
	for _, r := range list {
		k := key{r.Addr, r.Kind}
		if r.Supersedes != "" && (r.Lead || (r.Unit != "" && r.Unit == owner(r.Addr))) {
			dropped[r.Supersedes] = true
			won[k] = r
			continue
		}
		if latest[k] == nil {
			latest[k] = map[string]Record{}
		}
		latest[k][r.Session] = r
	}
	var merged []Record
	var conflicts []Conflict
	for k, bySession := range latest {
		if _, ok := won[k]; ok {
			continue
		}
		var live []Record
		for _, r := range bySession {
			if !dropped[r.ID] {
				live = append(live, r)
			}
		}
		slices.SortFunc(live, func(a, b Record) int { return cmp.Or(a.TS.Compare(b.TS), cmp.Compare(a.ID, b.ID)) })
		if r, ok := pick(live, owner(k.addr)); ok {
			merged = append(merged, r)
		} else if len(live) > 0 {
			merged = append(merged, live...)
			conflicts = append(conflicts, Conflict{Addr: k.addr, Kind: k.kind, Records: live})
		}
	}
	for _, r := range won {
		merged = append(merged, r)
	}
	slices.SortFunc(merged, func(a, b Record) int {
		return cmp.Or(cmp.Compare(a.Addr, b.Addr), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ID, b.ID))
	})
	slices.SortFunc(conflicts, func(a, b Conflict) int { return cmp.Or(cmp.Compare(a.Addr, b.Addr), cmp.Compare(a.Kind, b.Kind)) })
	return merged, conflicts
}

// pick gives the one record of live that wins, by rules 3 and 4. live is sorted by time.
func pick(live []Record, owner string) (Record, bool) {
	if owner != "" {
		for _, r := range slices.Backward(live) {
			if r.Unit == owner {
				return r, true
			}
		}
	}
	if len(live) > 0 && !slices.ContainsFunc(live, func(r Record) bool { return r.Value != live[0].Value }) {
		return live[len(live)-1], true
	}
	return Record{}, false
}

// Parse reads records, one JSON object a line. Empty lines are skipped. name is for the error.
func Parse(name string, b []byte) ([]Record, error) {
	var out []Record
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var r Record
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("%s, line %d: %w", name, n, err)
		}
		out = append(out, r)
	}
	return out, sc.Err()
}

// Lines writes records, one JSON object a line.
func Lines(list []Record) []byte {
	var b bytes.Buffer
	for _, r := range list {
		line, _ := json.Marshal(r) // a Record always marshals
		b.Write(line)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// Markdown lists the conflicts for a person, as conflicts.md. The values are in code spans, so the file shows them
// as data.
func Markdown(conflicts []Conflict) []byte {
	var b strings.Builder
	b.WriteString("# Conflicts\n\nGenerated by switchboard. The lead picks a winner with `reduce_records`.\n\n")
	if len(conflicts) == 0 {
		b.WriteString("No conflicts.\n")
		return []byte(b.String())
	}
	b.WriteString("| Address | Kind | Record | Session | Value |\n|---|---|---|---|---|\n")
	for _, c := range conflicts {
		for _, r := range c.Records {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", code(c.Addr), code(c.Kind), code(r.ID), code(r.Session), code(r.Value))
		}
	}
	return []byte(b.String())
}

// code puts text in a code span of a table cell.
func code(s string) string {
	s = strings.NewReplacer("|", `\|`, "\n", " ", "\r", " ", "`", "'").Replace(s)
	return "`" + s + "`"
}
