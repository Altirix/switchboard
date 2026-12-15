// Package designmap checks design/screens.json against the board pictures in design/boards
// (design/README.md, and docs/portal.md, section 8).
package designmap

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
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

// Screen is one route of the portal with its boards, by state.
type Screen struct {
	ID     string            `json:"id"`
	Route  string            `json:"route"`
	Boards map[string]string `json:"boards"`
}

// Gap is a route or state that has no board yet.
type Gap struct {
	Route string `json:"route"`
	State string `json:"state"`
	Needs string `json:"needs"`
}

var nonSlug = regexp.MustCompile(`[:,]`)

// PictureName is the file name of a board's picture: the title in lower case, with spaces as "-" and no ":" or ",".
func PictureName(title string) string {
	return strings.ReplaceAll(nonSlug.ReplaceAllString(strings.ToLower(title), ""), " ", "-") + ".png"
}

// Check reads screens.json and the boards folder from design and returns each problem found.
func Check(design fs.FS) ([]string, error) {
	data, err := fs.ReadFile(design, "screens.json")
	if err != nil {
		return nil, fmt.Errorf("read screens.json: %w", err)
	}
	var m Map
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("screens.json: %w", err)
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
		switch {
		case s.ID == "" || s.Route == "":
			problems = append(problems, where+": needs an id and a route")
		case ids[s.ID]:
			problems = append(problems, where+": the id is used twice")
		case len(s.Boards) == 0:
			problems = append(problems, where+": has no board; list it under gaps instead")
		}
		ids[s.ID] = true
		for _, state := range sortedKeys(s.Boards) {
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
	for _, name := range sortedKeys(wanted) {
		if !have[name] {
			problems = append(problems, fmt.Sprintf("board %q has no picture boards/%s", wanted[name], name))
		}
	}
	for _, name := range sortedKeys(have) {
		if _, ok := wanted[name]; !ok {
			problems = append(problems, fmt.Sprintf("picture boards/%s belongs to no board in screens.json", name))
		}
	}
	return problems
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
