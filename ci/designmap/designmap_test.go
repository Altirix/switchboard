package designmap

import (
	"reflect"
	"testing"
	"testing/fstest"
)

func TestPictureName(t *testing.T) {
	t.Parallel()
	for title, want := range map[string]string{
		"Sessions, 140 sessions": "sessions-140-sessions.png",
		"Part: app header":       "part-app-header.png",
		"Overview":               "overview.png",
	} {
		if got := PictureName(title); got != want {
			t.Errorf("PictureName(%q) = %q, want %q", title, got, want)
		}
	}
}

const screens = `{
  "screens": [
    {"id": "overview", "route": "/", "boards": {"desktop": "Overview", "dark": "Overview, dark"}},
    {"id": "hosts", "route": "/hosts", "boards": {"desktop": "Hosts"}}
  ],
  "gaps": [{"route": "all", "state": "empty", "needs": "a board"}],
  "parts": {"boards": ["Banner"]}
}`

func TestCheckPasses(t *testing.T) {
	t.Parallel()
	design := fstest.MapFS{
		"screens.json":             {Data: []byte(screens)},
		"boards/overview.png":      {},
		"boards/overview-dark.png": {},
		"boards/hosts.png":         {},
		"boards/banner.png":        {},
	}
	problems, err := Check(design)
	if err != nil || len(problems) != 0 {
		t.Fatalf("problems %v, err %v", problems, err)
	}
}

func TestCheckFindsProblems(t *testing.T) {
	t.Parallel()
	m := Map{
		Screens: []Screen{
			{ID: "a", Route: "/a", Boards: map[string]string{"desktop": "A"}},
			{ID: "a", Route: "/b", Boards: map[string]string{"desktop": "B"}},
			{ID: "", Route: "/c", Boards: map[string]string{"desktop": "A,"}},
			{ID: "d", Route: "/d"},
		},
		Gaps: []Gap{{Route: "/e"}},
	}
	m.Parts.Boards = []string{"Banner"}
	got := check(m, []string{"boards/a.png", "boards/b.png", "boards/old.png"})
	want := []string{
		`screens[1] "a": the id is used twice`,
		`screens[2] "": needs an id and a route`,
		`screens[2] "": board "A," has the same picture name as "A"`,
		`screens[3] "d": has no board; list it under gaps instead`,
		`gaps[0]: needs a route and what it needs`,
		`board "Banner" has no picture boards/banner.png`,
		`picture boards/old.png belongs to no board in screens.json`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("problems:\n%q", got)
	}
}

func TestCheckReadErrors(t *testing.T) {
	t.Parallel()
	if _, err := Check(fstest.MapFS{}); err == nil {
		t.Error("no screens.json gave no error")
	}
	if _, err := Check(fstest.MapFS{"screens.json": {Data: []byte("{")}}); err == nil {
		t.Error("bad JSON gave no error")
	}
}

func TestCheckFindsBadElements(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, element, problem string }{
		{"role and text", `{"role": "link", "name": "A", "text": "A"}`, "needs a role or a text, not both"},
		{"neither", `{"name": "A"}`, "needs a role or a text, not both"},
		{"role with no name", `{"role": "link"}`, "a role needs a name"},
		{"text with a level", `{"text": "A", "level": 2}`, "a text has no name or level"},
		{"level of a link", `{"role": "link", "name": "A", "level": 2}`, "only a heading has a level"},
		{"unknown flag", `{"role": "link", "name": "/^A/q"}`, `"/^A/q" has flags that are not JavaScript flags`},
		{"drift that is no string", `{"text": "A", "drift": true}`, "a drift is a note that says how the page differs"},
		{"empty drift", `{"text": "A", "drift": " "}`, "a drift is a note that says how the page differs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			design := fstest.MapFS{
				"screens.json": {Data: []byte(`{"screens": [{"id": "o", "route": "/", "boards": {"desktop": "Overview"},
					"elements": [{"role": "heading", "level": 1, "name": "/^Overview$/i", "drift": "Not yet."}, ` + c.element + `]}]}`)},
				"boards/overview.png": {},
			}

			problems, err := Check(design)

			want := []string{`screens[0] "o": elements[1]: ` + c.problem}
			if err != nil || !reflect.DeepEqual(problems, want) {
				t.Fatalf("problems %q, err %v, want %q", problems, err, want)
			}
		})
	}
}
