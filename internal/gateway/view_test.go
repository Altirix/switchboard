package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
)

func TestViewConfig(t *testing.T) {
	t.Parallel()
	base := func(caps, view string) string {
		return `{"listen":"x","stateDir":"/s","kinds":{"p":{"capabilities":` + caps + `,"server":{"command":["/bin/x"]}` + view + `}}}`
	}
	c, err := ParseConfig([]byte(base(`["view"]`, `,"view":{"type":"vnc","url":"https://edge.example/vnc.html"}`)))
	must(t, err)
	if v := c.Kinds["p"].View; v == nil || v.URL != "https://edge.example/vnc.html" {
		t.Fatalf("view = %+v", v)
	}
	git := func(view string) string {
		return `{"listen":"x","stateDir":"/s","kinds":{"p":{"capabilities":["workspace","view"],"workspace":"git","projects":true,` +
			`"server":{"command":["/bin/x"]},"view":` + view + `}}}`
	}
	c, err = ParseConfig([]byte(git(`{"type":"render","command":["/bin/r","{src}","{out}"]}`)))
	must(t, err)
	if v := c.Kinds["p"].View; v.Timeout != conf.Duration(5*time.Minute) || v.MaxBytes != 256<<20 {
		t.Fatalf("render defaults = %+v", v)
	}
	for cfg, want := range map[string]string{
		base(`["view"]`, ``): "needs view.type",
		base(`[]`, `,"view":{"type":"vnc","url":"https://e/"}`):                            "the view capability is not",
		base(`["view"]`, `,"view":{"type":"film","url":"https://e/"}`):                     `view type "film"`,
		base(`["view"]`, `,"view":{"type":"vnc","url":"ftp://e/"}`):                        "http or https",
		base(`["view"]`, `,"view":{"type":"vnc","url":"https://e/","version":"1"}`):        "only a url",
		base(`["view"]`, `,"view":{"type":"vnc","url":"https://e/","command":["/bin/r"]}`): "only a url",
		base(`["view"]`, `,"view":{"type":"vnc","url":"https://e/","env":{"A":"1"}}`):      "only a url",
		base(`["view"]`, `,"view":{"type":"vnc","url":"https://e/","timeout":"1m"}`):       "only a url",
		base(`["view"]`, `,"view":{"type":"vnc","url":"https://e/","maxBytes":1}`):         "only a url",
		base(`["view"]`, `,"view":{"type":"render","command":["/bin/r"]}`):                 "needs workspace git",
		git(`{"type":"render","url":"https://e/","command":["/bin/r"]}`):                   "no url",
		git(`{"type":"render","command":["r"]}`):                                           "absolute path",
		git(`{"type":"render","command":["/bin/r"],"timeout":"-1s"}`):                      "below zero",
	} {
		if _, err := ParseConfig([]byte(cfg)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", cfg, err, want)
		}
	}
}

func TestViewURLWithTemplatesIsOneDisplayForEachSession(t *testing.T) {
	t.Parallel()
	cfg := `{"listen":"x","stateDir":"/s","kinds":{"p":{"capabilities":["view"],"server":{"command":["/bin/x"]},
		"view":{"type":"vnc","url":"https://edge.example/novnc/vnc.html?path=vnc/{project}/{session}"}}}}`

	c, err := ParseConfig([]byte(cfg))

	must(t, err)
	v := c.Kinds["p"].View
	if !v.PerSession() {
		t.Error("a url with {session} is not per session")
	}
	if got, want := v.SessionURL("a b&c", "s1/../x"), "https://edge.example/novnc/vnc.html?path=vnc/a%20b%26c/s1%2F..%2Fx"; got != want {
		t.Errorf("SessionURL = %q, want %q", got, want)
	}
}

func TestViewURLWithoutTemplatesIsOneDisplayForTheKind(t *testing.T) {
	t.Parallel()
	cfg := `{"listen":"x","stateDir":"/s","kinds":{"p":{"capabilities":["view"],"server":{"command":["/bin/x"]},
		"view":{"type":"vnc","url":"https://edge.example/novnc/vnc.html?path=browser"}}}}`

	c, err := ParseConfig([]byte(cfg))

	must(t, err)
	if c.Kinds["p"].View.PerSession() {
		t.Error("a url without templates is per session")
	}
}

func TestViewFromASidecarGetsTheNoVNCPage(t *testing.T) {
	t.Parallel()
	web := t.TempDir()
	cfg := `{"listen":"x","stateDir":"/s","kinds":{"p":{"capabilities":["sidecars","view"],"server":{"command":["/bin/x"]},
		"sidecars":{"display":{"command":["/bin/websockify"]}},"view":{"type":"vnc","sidecar":"display","web":"` + web + `"}}}}`

	c, err := ParseConfig([]byte(cfg))

	must(t, err)
	v := c.Kinds["p"].View
	if !v.PerSession() {
		t.Error("a view from a sidecar is not per session")
	}
	if got, want := v.Page("h/views/p/s1/display"), "vnc.html?autoconnect=1&resize=remote&path=h/views/p/s1/display/websockify"; got != want {
		t.Errorf("Page = %q, want %q", got, want)
	}
}

func TestViewFromASidecarIsChecked(t *testing.T) {
	t.Parallel()
	web := t.TempDir()
	file := filepath.Join(web, "vnc.html")
	must(t, os.WriteFile(file, []byte("<html>"), 0o600))
	kind := func(view string) string {
		return `{"listen":"x","stateDir":"/s","kinds":{"p":{"capabilities":["sidecars","view"],"server":{"command":["/bin/x"]},` +
			`"sidecars":{"display":{"command":["/bin/websockify"]}},"view":` + view + `}}}`
	}
	sidecar := func(more string) string {
		return kind(`{"type":"vnc","sidecar":"display","web":"` + web + `"` + more + `}`)
	}
	for name, tc := range map[string]struct{ cfg, want string }{
		"no display":             {kind(`{"type":"vnc"}`), "needs view.url or view.sidecar"},
		"url and sidecar":        {kind(`{"type":"vnc","url":"https://e/","sidecar":"display"}`), "exclude each other"},
		"unknown sidecar":        {kind(`{"type":"vnc","sidecar":"other","web":"` + web + `"}`), `"other" is not a sidecar`},
		"path without sidecar":   {kind(`{"type":"vnc","url":"https://e/","path":"vnc.html"}`), "need view.sidecar"},
		"web without sidecar":    {kind(`{"type":"vnc","url":"https://e/","web":"` + web + `"}`), "need view.sidecar"},
		"sidecar without web":    {kind(`{"type":"vnc","sidecar":"display"}`), "view.web must be the absolute path"},
		"relative web":           {kind(`{"type":"vnc","sidecar":"display","web":"novnc"}`), "view.web must be the absolute path"},
		"absolute path":          {sidecar(`,"path":"/vnc.html"`), "relative to view.web"},
		"path to another host":   {sidecar(`,"path":"https://e/vnc.html"`), "relative to view.web"},
		"path with a scheme":     {sidecar(`,"path":"javascript:alert(1)"`), "relative to view.web"},
		"path of another host":   {sidecar(`,"path":"//e/vnc.html"`), "relative to view.web"},
		"path that is not a URL": {sidecar(`,"path":"%zz.html"`), "relative to view.web"},
		"template in the host":   {kind(`{"type":"vnc","url":"https://{session}.e/"}`), "only in its path and query"},
		"render with a sidecar":  {kind(`{"type":"render","sidecar":"display","command":["/bin/r"]}`), "no url, sidecar, web or path"},
		"render with a web":      {kind(`{"type":"render","web":"` + web + `","command":["/bin/r"]}`), "no url, sidecar, web or path"},
		"render with a path":     {kind(`{"type":"render","path":"x","command":["/bin/r"]}`), "no url, sidecar, web or path"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseConfig([]byte(tc.cfg))

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestNewChecksViewWebOnTheHost(t *testing.T) {
	t.Parallel()
	web := t.TempDir()
	file := filepath.Join(web, "vnc.html")
	must(t, os.WriteFile(file, []byte("<html>"), 0o600))
	for name, path := range map[string]string{
		"missing web":        filepath.Join(web, "none"),
		"web that is a file": file,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The state folder is short: a sidecar's socket path in it must fit in 107 bytes.
			state, err := os.MkdirTemp("", "vw") //nolint:usetesting // t.TempDir holds the test's name: too long.
			must(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(state) })
			cfg, err := ParseConfig([]byte(`{"listen":"x","stateDir":` + quote(state) + `,"kinds":{"p":{
				"capabilities":["sidecars","view"],"server":{"command":["/bin/x"]},"sidecars":{"display":{"command":["/bin/websockify"]}},
				"view":{"type":"vnc","sidecar":"display","web":` + quote(path) + `}}}}`))
			must(t, err)

			_, err = New(cfg, Options{})

			if err == nil || !strings.Contains(err.Error(), "is not a folder") {
				t.Errorf("New: err = %v, want a view.web that is not a folder", err)
			}
		})
	}
}
