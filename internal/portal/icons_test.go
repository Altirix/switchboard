package portal

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// A mark that neither font has shows as an icon of the sprite, hidden from screen readers, and never as text.
func TestMarksTheFontsLackShowAsIconsOfTheSprite(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.addProject("app", "code")
	sprite := e.get("/static/icons.svg", http.StatusOK)

	for _, path := range []string{"/", "/local/projects"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			page := e.do(http.MethodGet, path, nil, nil).Body

			uses := regexp.MustCompile(`<svg class="glyph" aria-hidden="true"[^>]*><use href="/static/icons.svg#([a-z]+)">`).FindAllStringSubmatch(page, -1)
			if len(uses) == 0 {
				t.Fatal("the page shows no icon")
			}
			for _, u := range uses {
				contains(t, sprite, `<symbol id="`+u[1]+`"`)
			}
			for mark := range glyphIcons {
				if strings.Contains(page, mark) {
					t.Errorf("the page shows %q as text", mark)
				}
			}
		})
	}
}

// Each mark that the portal draws as an icon has a symbol in the sprite.
func TestEachIconOfAMarkIsInTheSprite(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	sprite := e.get("/static/icons.svg", http.StatusOK)

	for mark, id := range glyphIcons {
		if !strings.Contains(sprite, `<symbol id="`+id+`"`) {
			t.Errorf("%q draws symbol %q, which the sprite does not have", mark, id)
		}
	}
}
