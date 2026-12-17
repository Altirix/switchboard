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
		git(`{"type":"render","url":"https://e/","command":["/bin/r"]}`):                   "has no url",
		git(`{"type":"render","command":["r"]}`):                                           "absolute path",
		git(`{"type":"render","command":["/bin/r"],"timeout":"-1s"}`):                      "below zero",
	} {
		if _, err := ParseConfig([]byte(cfg)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", cfg, err, want)
		}
	}
}
