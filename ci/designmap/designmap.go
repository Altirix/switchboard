// Package designmap checks design/screens.json against the board pictures in design/boards
// (design/README.md, and docs/portal.md, section 8).
package designmap

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Map is the part of design/screens.json that the check reads.
type Map struct {
	Screens []Screen `json:"screens"`
	Gaps    []Gap    `json:"gaps"`
	Parts   struct {
		Boards []string `json:"boards"`
	} `json:"parts"`
}

// Screen is one route of the portal with its boards, by state, and what its desktop board shows.
type Screen struct {
	ID       string            `json:"id"`
	Route    string            `json:"route"`
	Boards   map[string]string `json:"boards"`
	Elements []Element         `json:"elements"`
}

// Element is a thing a board shows, found in the page by role and name, or by text (design/README.md). A name or a
// text written as "/source/flags" is a regular expression. Drift, when set, says how the page differs from the board
// today. It is raw, so that a drift that is not a string is a problem of the map and not an error of the file.
type Element struct {
	Role  string          `json:"role"`
	Name  string          `json:"name"`
	Level int             `json:"level"`
	Text  string          `json:"text"`
	Drift json.RawMessage `json:"drift"`
}

// Gap is a route or state that has no board yet.
type Gap struct {
	Route string `json:"route"`
	State string `json:"state"`
	Needs string `json:"needs"`
}

var (
	nonSlug = regexp.MustCompile(`[:,]`)
	// pattern is a name or text written as a regular expression of JavaScript, with its flags.
	pattern = regexp.MustCompile(`^/(.+)/([a-z]*)$`)
	jsFlags = regexp.MustCompile(`^[dgimsuvy]*$`)
)

// PictureName is the file name of a board's picture: the title in lower case, with spaces as "-" and no ":" or ",".
func PictureName(title string) string {
	return strings.ReplaceAll(nonSlug.ReplaceAllString(strings.ToLower(title), ""), " ", "-") + ".png"
}

// Load reads screens.json from design.
func Load(design fs.FS) (Map, error) {
	var m Map
	data, err := fs.ReadFile(design, "screens.json")
	if err != nil {
		return m, fmt.Errorf("read screens.json: %w", err)
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("screens.json: %w", err)
	}
	return m, nil
}

// Check reads screens.json and the boards folder from design and returns each problem found.
func Check(design fs.FS) ([]string, error) {
	m, err := Load(design)
	if err != nil {
		return nil, err
	}
	pictures, err := fs.Glob(design, "boards/*.png")
	if err != nil {
		return nil, fmt.Errorf("list boards: %w", err)
	}
	return check(m, pictures), nil
}

func check(m Map, pictures []string) []string {
	var problems []string
	ids := map[string]bool{}
	wanted := map[string]string{} // picture file name, to the board title
	addBoard := func(title, where string) {
		name := PictureName(title)
		if other, ok := wanted[name]; ok {
			problems = append(problems, fmt.Sprintf("%s: board %q has the same picture name as %q", where, title, other))
		}
		wanted[name] = title
	}
	for i, s := range m.Screens {
		where := fmt.Sprintf("screens[%d] %q", i, s.ID)
		problems = append(problems, screenProblems(where, s, ids)...)
		ids[s.ID] = true
		for _, state := range slices.Sorted(maps.Keys(s.Boards)) {
			addBoard(s.Boards[state], where)
		}
	}
	for _, title := range m.Parts.Boards {
		addBoard(title, "parts")
	}
	for i, g := range m.Gaps {
		if g.Route == "" || g.Needs == "" {
			problems = append(problems, fmt.Sprintf("gaps[%d]: needs a route and what it needs", i))
		}
	}
	have := map[string]bool{}
	for _, p := range pictures {
		have[path.Base(p)] = true
	}
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		if !have[name] {
			problems = append(problems, fmt.Sprintf("board %q has no picture boards/%s", wanted[name], name))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(have)) {
		if _, ok := wanted[name]; !ok {
			problems = append(problems, fmt.Sprintf("picture boards/%s belongs to no board in screens.json", name))
		}
	}
	return problems
}

// screenProblems says what is wrong with one screen and its elements. ids are the ids of the screens before it.
func screenProblems(where string, s Screen, ids map[string]bool) []string {
	var problems []string
	switch {
	case s.ID == "" || s.Route == "":
		problems = append(problems, where+": needs an id and a route")
	case ids[s.ID]:
		problems = append(problems, where+": the id is used twice")
	case len(s.Boards) == 0:
		problems = append(problems, where+": has no board; list it under gaps instead")
	}
	for j, e := range s.Elements {
		problems = append(problems, elementProblems(fmt.Sprintf("%s: elements[%d]", where, j), e)...)
	}
	return problems
}

// elementProblems says what is wrong with one element: it needs a role or a text, not both; a name and a level go
// with a role, a level with a heading only; a pattern needs flags that JavaScript knows; a drift is a note.
func elementProblems(where string, e Element) []string {
	var problems []string
	switch {
	case (e.Role == "") == (e.Text == ""):
		problems = append(problems, where+": needs a role or a text, not both")
	case e.Role != "" && e.Name == "":
		problems = append(problems, where+": a role needs a name")
	case e.Text != "" && (e.Name != "" || e.Level != 0):
		problems = append(problems, where+": a text has no name or level")
	case e.Level != 0 && e.Role != "heading":
		problems = append(problems, where+": only a heading has a level")
	}
	for _, v := range []string{e.Name, e.Text} {
		if m := pattern.FindStringSubmatch(v); m != nil && !jsFlags.MatchString(m[2]) {
			problems = append(problems, fmt.Sprintf("%s: %q has flags that are not JavaScript flags", where, v))
		}
	}
	if e.Drift != nil {
		var note string
		if json.Unmarshal(e.Drift, &note) != nil || strings.TrimSpace(note) == "" {
			problems = append(problems, where+": a drift is a note that says how the page differs")
		}
	}
	return problems
}
