package portal

import (
	"net/http"
	"path"
	"regexp"
	"testing"
)

// Each font that the page preloads or that its styles name is a file of the portal, served as a font.
func TestEachFontOfAPageIsServedByThePortal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	page := e.get("/", http.StatusOK)
	var fonts []string
	for _, m := range regexp.MustCompile(`<link rel="preload" href="([^"]+)" as="font"`).FindAllStringSubmatch(page, -1) {
		fonts = append(fonts, m[1])
	}
	for _, sheet := range regexp.MustCompile(`<link rel="stylesheet" href="([^"]+)"`).FindAllStringSubmatch(page, -1) {
		css := e.get(sheet[1], http.StatusOK)
		for _, m := range regexp.MustCompile(`url\("([^"]+)"\)`).FindAllStringSubmatch(css, -1) {
			fonts = append(fonts, path.Join(path.Dir(sheet[1]), m[1]))
		}
	}

	if len(fonts) == 0 {
		t.Fatal("the page names no font")
	}
	for _, font := range fonts {
		resp := e.do(http.MethodGet, font, nil, nil)

		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "font/woff2" || resp.Body == "" {
			t.Errorf("GET %s = %d %q with %d bytes, want a font", font, resp.StatusCode, resp.Header.Get("Content-Type"), len(resp.Body))
		}
	}
}

// A browser that has a file asks with its tag, and gets no body while the file is the same.
func TestAStaticFileAskedWithItsTagIsNotSentAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.do(http.MethodGet, "/static/fonts/pragmasevka-regular.woff2", nil, nil)

	again := e.do(http.MethodGet, "/static/fonts/pragmasevka-regular.woff2", nil, map[string]string{"If-None-Match": first.Header.Get("ETag")})
	other := e.do(http.MethodGet, "/static/portal.css", nil, map[string]string{"If-None-Match": first.Header.Get("ETag")})

	if first.Header.Get("ETag") == "" || again.StatusCode != http.StatusNotModified || again.Body != "" {
		t.Errorf("with its tag %q: %d with %d bytes, want 304 and no body", first.Header.Get("ETag"), again.StatusCode, len(again.Body))
	}
	if other.StatusCode != http.StatusOK || other.Body == "" {
		t.Errorf("another file with the font's tag: %d with %d bytes, want the file", other.StatusCode, len(other.Body))
	}
}

func TestOnlyFilesUnderStaticAreServed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)

	for _, p := range []string{"/static/fonts", "/static/fonts/", "/static/fonts/none.woff2", "/static/missing.css"} {
		t.Run(p, func(t *testing.T) {
			t.Parallel()

			resp := e.do(http.MethodGet, p, nil, nil)

			if resp.StatusCode != http.StatusNotFound {
				t.Errorf("GET %s = %d, want 404", p, resp.StatusCode)
			}
		})
	}
}
