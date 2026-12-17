package gateway

import (
	"strings"
	"testing"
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
	for cfg, want := range map[string]string{
		base(`["view"]`, ``): "needs view.type and view.url",
		base(`[]`, `,"view":{"type":"vnc","url":"https://e/"}`):          "the view capability is not",
		base(`["view"]`, `,"view":{"type":"render","url":"https://e/"}`): `view type "render"`,
		base(`["view"]`, `,"view":{"type":"vnc","url":"ftp://e/"}`):      "http or https",
	} {
		if _, err := ParseConfig([]byte(cfg)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", cfg, err, want)
		}
	}
}
