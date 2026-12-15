package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseConfigDefaults(t *testing.T) {
	t.Parallel()
	c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:8411","stateDir":"/var/lib/switchboard",
		"projects":[{"name":"rea","command":["/bin/rea","--stdio"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Projects[0]
	if c.MaxBody != DefaultMaxBody || time.Duration(p.IdleTimeout) != DefaultIdleTimeout || time.Duration(p.CallTimeout) != DefaultCallTimeout ||
		time.Duration(p.StopGrace) != DefaultStopGrace || p.MaxSessions != DefaultMaxSessions {
		t.Errorf("defaults: %+v", c)
	}
}

func TestParseConfigKeepsValues(t *testing.T) {
	t.Parallel()
	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","maxBody":10,
		"projects":[{"name":"a-1","command":["/x"],"idleTimeout":"5m","callTimeout":"2m","stopGrace":"1s","maxSessions":7}]}`))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Projects[0]
	if c.MaxBody != 10 || time.Duration(p.IdleTimeout) != 5*time.Minute || time.Duration(p.CallTimeout) != 2*time.Minute ||
		time.Duration(p.StopGrace) != time.Second || p.MaxSessions != 7 {
		t.Errorf("values: %+v", c)
	}
}

func TestParseConfigErrors(t *testing.T) {
	t.Parallel()
	project := `{"name":"p","command":["/x"]}`
	cases := map[string]string{
		"not json":          `{`,
		"unknown field":     `{"listen":"x","stateDir":"/s","projects":[` + project + `],"extra":1}`,
		"no listen":         `{"stateDir":"/s","projects":[` + project + `]}`,
		"relative state":    `{"listen":"x","stateDir":"s","projects":[` + project + `]}`,
		"no projects":       `{"listen":"x","stateDir":"/s","projects":[]}`,
		"bad name":          `{"listen":"x","stateDir":"/s","projects":[{"name":"P","command":["/x"]}]}`,
		"name with a dot":   `{"listen":"x","stateDir":"/s","projects":[{"name":"a.b","command":["/x"]}]}`,
		"name too long":     `{"listen":"x","stateDir":"/s","projects":[{"name":"` + strings.Repeat("a", 64) + `","command":["/x"]}]}`,
		"no command":        `{"listen":"x","stateDir":"/s","projects":[{"name":"p","command":[]}]}`,
		"relative command":  `{"listen":"x","stateDir":"/s","projects":[{"name":"p","command":["x"]}]}`,
		"twice":             `{"listen":"x","stateDir":"/s","projects":[` + project + `,` + project + `]}`,
		"bad duration":      `{"listen":"x","stateDir":"/s","projects":[{"name":"p","command":["/x"],"idleTimeout":"soon"}]}`,
		"duration a number": `{"listen":"x","stateDir":"/s","projects":[{"name":"p","command":["/x"],"idleTimeout":5}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseConfig([]byte(body)); err == nil {
				t.Errorf("no error for %s", body)
			}
		})
	}
}

func TestProjectNameLimits(t *testing.T) {
	t.Parallel()
	for name, ok := range map[string]bool{"a": true, "0": true, strings.Repeat("a", 63): true, "-a": false, "": false} {
		_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","projects":[{"name":"` + name + `","command":["/x"]}]}`))
		if (err == nil) != ok {
			t.Errorf("name %q: err = %v", name, err)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"listen":"x","stateDir":"/s","projects":[{"name":"p","command":["/x"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("a missing file must fail")
	}
}

func TestDurationMarshal(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(Duration(90 * time.Second))
	if err != nil || string(b) != `"1m30s"` {
		t.Errorf("Marshal = %s, %v", b, err)
	}
}
