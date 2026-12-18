package gateway

import (
	"strings"
	"testing"
	"time"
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
	if v := c.Kinds["p"].View; v.Timeout != Duration(5*time.Minute) || v.MaxBytes != 256<<20 {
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
	cfg := `{"listen":"x","stateDir":"/s","kinds":{"p":{"capabilities":["sidecars","view"],"server":{"command":["/bin/x"]},
		"sidecars":{"display":{"command":["/bin/websockify"]}},"view":{"type":"vnc","sidecar":"display"}}}}`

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
	kind := func(view string) string {
		return `{"listen":"x","stateDir":"/s","kinds":{"p":{"capabilities":["sidecars","view"],"server":{"command":["/bin/x"]},` +
			`"sidecars":{"display":{"command":["/bin/websockify"]}},"view":` + view + `}}}`
	}
	for name, tc := range map[string]struct{ cfg, want string }{
		"no display":             {kind(`{"type":"vnc"}`), "needs view.url or view.sidecar"},
		"url and sidecar":        {kind(`{"type":"vnc","url":"https://e/","sidecar":"display"}`), "exclude each other"},
		"unknown sidecar":        {kind(`{"type":"vnc","sidecar":"other"}`), `"other" is not a sidecar`},
		"path without sidecar":   {kind(`{"type":"vnc","url":"https://e/","path":"vnc.html"}`), "needs view.sidecar"},
		"absolute path":          {kind(`{"type":"vnc","sidecar":"display","path":"/vnc.html"}`), "relative to the sidecar's root"},
		"path to another host":   {kind(`{"type":"vnc","sidecar":"display","path":"https://e/vnc.html"}`), "relative to the sidecar's root"},
		"path with a scheme":     {kind(`{"type":"vnc","sidecar":"display","path":"javascript:alert(1)"}`), "relative to the sidecar's root"},
		"path of another host":   {kind(`{"type":"vnc","sidecar":"display","path":"//e/vnc.html"}`), "relative to the sidecar's root"},
		"path that is not a URL": {kind(`{"type":"vnc","sidecar":"display","path":"%zz.html"}`), "relative to the sidecar's root"},
		"template in the host":   {kind(`{"type":"vnc","url":"https://{session}.e/"}`), "only in its path and query"},
		"render with a sidecar":  {kind(`{"type":"render","sidecar":"display","command":["/bin/r"]}`), "no url, sidecar or path"},
		"render with a path":     {kind(`{"type":"render","path":"x","command":["/bin/r"]}`), "no url, sidecar or path"},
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
