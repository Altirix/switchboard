package gateway

import (
	"encoding/json"
	"log/slog"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
)

func TestParseConfigDefaults(t *testing.T) {
	t.Parallel()
	c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:8411","stateDir":"/var/lib/switchboard",
		"kinds":{"rea":{"server":{"command":["/bin/rea","--stdio"]}}}}`))
	must(t, err)
	p := c.Kinds["rea"]
	if c.MaxBody != DefaultMaxBody || c.MinFreeSpace != DefaultMinFreeSpace || c.Git != "git" || time.Duration(p.IdleTimeout) != DefaultIdleTimeout || time.Duration(p.CallTimeout) != DefaultCallTimeout ||
		time.Duration(p.StopGrace) != DefaultStopGrace || p.MaxSessions != DefaultMaxSessions {
		t.Errorf("defaults: %+v", c)
	}
}

func TestParseConfigKeepsValues(t *testing.T) {
	t.Parallel()
	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","maxBody":10,"git":"/bin/git",
		"kinds":{"a-1":{"server":{"command":["/x"]},"idleTimeout":"5m","callTimeout":"2m","stopGrace":"1s","maxSessions":7}}}`))
	must(t, err)
	p := c.Kinds["a-1"]
	if c.MaxBody != 10 || c.Git != "/bin/git" || time.Duration(p.IdleTimeout) != 5*time.Minute || time.Duration(p.CallTimeout) != 2*time.Minute ||
		time.Duration(p.StopGrace) != time.Second || p.MaxSessions != 7 {
		t.Errorf("values: %+v", c)
	}
}

// A reserve may fill the whole budget, and with no budget it has no limit.
func TestReserveUpToTheBudget(t *testing.T) {
	t.Parallel()
	for _, budget := range []string{"", `"memoryBudget":1024,`, `"memoryBudget":2048,`} {
		_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s",` + budget + `"kinds":{"k":{"server":{"command":["/x"]},"memoryReserve":1024}}}`))
		if err != nil {
			t.Errorf("budget %q: %v", budget, err)
		}
	}
}

func TestParseConfigErrors(t *testing.T) {
	t.Parallel()
	kind := func(body string) string { return `{"listen":"x","stateDir":"/s","kinds":{"k":` + body + `}}` }
	cmd := `"server":{"command":["/x"]}`
	cases := map[string]string{
		"not json":                `{`,
		"unknown field":           `{"listen":"x","stateDir":"/s","kinds":{"k":{` + cmd + `}},"extra":1}`,
		"no listen":               `{"stateDir":"/s","kinds":{"k":{` + cmd + `}}}`,
		"relative state":          `{"listen":"x","stateDir":"s","kinds":{"k":{` + cmd + `}}}`,
		"no kinds":                `{"listen":"x","stateDir":"/s","kinds":{}}`,
		"bad name":                `{"listen":"x","stateDir":"/s","kinds":{"K":{` + cmd + `}}}`,
		"name with a dot":         `{"listen":"x","stateDir":"/s","kinds":{"a.b":{` + cmd + `}}}`,
		"name too long":           `{"listen":"x","stateDir":"/s","kinds":{"` + strings.Repeat("a", 64) + `":{` + cmd + `}}}`,
		"no command":              kind(`{"server":{"command":[]}}`),
		"relative command":        kind(`{"server":{"command":["x"]}}`),
		"bad duration":            kind(`{` + cmd + `,"idleTimeout":"soon"}`),
		"duration a number":       kind(`{` + cmd + `,"idleTimeout":5}`),
		"unknown capability":      kind(`{` + cmd + `,"capabilities":["teleport"]}`),
		"relay alone":             kind(`{` + cmd + `,"capabilities":["relay"]}`),
		"relay on scratch":        kind(`{` + cmd + `,"capabilities":["workspace","relay"],"projects":true}`),
		"bad workspace":           kind(`{` + cmd + `,"capabilities":["workspace"],"workspace":"tmpfs"}`),
		"workspace, no cap":       kind(`{` + cmd + `,"workspace":"git"}`),
		"git without project":     kind(`{` + cmd + `,"capabilities":["workspace"],"workspace":"git"}`),
		"relay, no listener":      kind(`{` + cmd + `,"capabilities":["workspace","relay"],"workspace":"git","projects":true}`),
		"relay, no secret":        `{"listen":"x","stateDir":"/s","relay":{"listen":"y"},"kinds":{"k":{` + cmd + `}}}`,
		"relay, no address":       `{"listen":"x","stateDir":"/s","relay":{"secretFile":"/s"},"kinds":{"k":{` + cmd + `}}}`,
		"relay, relative":         `{"listen":"x","stateDir":"/s","relay":{"listen":"y","secretFile":"s"},"kinds":{"k":{` + cmd + `}}}`,
		"units, no cap":           kind(`{` + cmd + `,"units":{}}`),
		"negative maxBody":        `{"listen":"x","stateDir":"/s","maxBody":-1,"kinds":{"k":{` + cmd + `}}}`,
		"negative client limit":   `{"listen":"x","stateDir":"/s","maxSessionsPerClient":-1,"kinds":{"k":{` + cmd + `}}}`,
		"bad trusted proxy":       `{"listen":"x","stateDir":"/s","trustedProxies":["edge"],"kinds":{"k":{` + cmd + `}}}`,
		"negative maxFile":        `{"listen":"x","stateDir":"/s","samples":{"maxFile":-1},"kinds":{"k":{` + cmd + `}}}`,
		"negative minFreeSpace":   `{"listen":"x","stateDir":"/s","minFreeSpace":-1,"kinds":{"k":{` + cmd + `}}}`,
		"negative quota":          `{"listen":"x","stateDir":"/s","samples":{"quota":-1},"kinds":{"k":{` + cmd + `}}}`,
		"negative idle":           kind(`{` + cmd + `,"idleTimeout":"-1m"}`),
		"negative call":           kind(`{` + cmd + `,"callTimeout":"-1m"}`),
		"negative grace":          kind(`{` + cmd + `,"stopGrace":"-1s"}`),
		"negative evict":          kind(`{` + cmd + `,"evictAfterIdle":"-1s"}`),
		"negative sessions":       kind(`{` + cmd + `,"maxSessions":-1}`),
		"reserve over budget":     `{"listen":"x","stateDir":"/s","memoryBudget":1024,"kinds":{"k":{` + cmd + `,"memoryReserve":2048}}}`,
		"portal host api":         `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"host":"api"},"kinds":{"k":{` + cmd + `}}}`,
		"portal host static":      `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"host":"static"},"kinds":{"k":{` + cmd + `}}}`,
		"portal host bad":         `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"host":"A/b"},"kinds":{"k":{` + cmd + `}}}`,
		"portal, no listen":       `{"listen":"x","stateDir":"/s","portal":{"trustedProxies":["::1"]},"kinds":{"k":{` + cmd + `}}}`,
		"portal, no proxies":      `{"listen":"x","stateDir":"/s","portal":{"listen":"z"},"kinds":{"k":{` + cmd + `}}}`,
		"portal, bad proxy":       `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["nowhere"]},"kinds":{"k":{` + cmd + `}}}`,
		"cache, negative timeout": kind(`{` + cmd + `,"capabilities":["store","cache"],"cache":{"command":["/b"],"version":"1","timeout":"-1s"}}`),
		"cache, no command":       kind(`{` + cmd + `,"capabilities":["store","cache"],"cache":{"command":[],"version":"1"}}`),
		"records, a tool without addr": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"tools":[{"tool":"t","record":"name","value":"v"}]}}`),
		"records, a tool without value": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"tools":[{"tool":"t","record":"name","addr":"a"}]}}`),
		"records, a tool without a name": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"tools":[{"record":"name","addr":"a","value":"v"}]}}`),
		"records, import arguments not an object": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"tools":[{"tool":"t","record":"name","addr":"a","value":"v"}],"import":{"tool":"i","arguments":[1]}}}`),
		"hub, bad address":         `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"hub":{"address":"h","tokenFile":"/t"}},"kinds":{"k":{` + cmd + `}}}`,
		"hub, relative token":      `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"hub":{"address":"192.0.2.1","tokenFile":"t"}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, bad name":           `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"A":{"url":"http://a","tokenFile":"/t"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, reserved name":      `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"api":{"url":"http://a","tokenFile":"/t"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, own name":           `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"local":{"url":"http://a","tokenFile":"/t"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, bad scheme":         `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"ftp://a","tokenFile":"/t"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, no host":            `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"http://","tokenFile":"/t"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, a path":             `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"http://a/x","tokenFile":"/t"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, a user":             `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"http://u:p@a","tokenFile":"/t"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, a query":            `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"http://a?t=1","tokenFile":"/t"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, relative token":     `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"http://a","tokenFile":"t"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, bad prefix":         `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"http://a","tokenFile":"/t","prefix":"lab/"}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, bad kind name":      `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"http://a","tokenFile":"/t","kinds":{"A b":{}}}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, a web data kind":    `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"http://a","tokenFile":"/t","kinds":{"b":{"web":true,"data":true}}}}},"kinds":{"k":{` + cmd + `}}}`,
		"peer, a web pushing kind": `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"peers":{"a":{"url":"http://a","tokenFile":"/t","kinds":{"b":{"web":true,"pushes":true}}}}},"kinds":{"k":{` + cmd + `}}}`,
		"public name, a URL":       `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"publicNames":["https://portal.example"]},"kinds":{"k":{` + cmd + `}}}`,
		"public name, a port":      `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"publicNames":["portal.example:443"]},"kinds":{"k":{` + cmd + `}}}`,
		"public name, upper case":  `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"publicNames":["Portal.example"]},"kinds":{"k":{` + cmd + `}}}`,
		"host tokens, relative":    `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"hostTokenDir":"tokens"},"kinds":{"k":{` + cmd + `}}}`,
		"host tokens, Nix store":   `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"hostTokenDir":"/nix/store/abc-tokens"},"kinds":{"k":{` + cmd + `}}}`,
		"view web, relative":       `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"viewWeb":"novnc"},"kinds":{"k":{` + cmd + `}}}`,
		"endpoints, no url":        `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"endpoints":{}},"kinds":{"k":{` + cmd + `}}}`,
		"endpoints, bad url":       `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"endpoints":{"metricsUrl":"ftp://m"}},"kinds":{"k":{` + cmd + `}}}`,
		"endpoints, bad dashboard": `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"endpoints":{"metricsUrl":"http://m","dashboardUrl":"dash/{target}"}},"kinds":{"k":{` + cmd + `}}}`,
		"portal host endpoints":    `{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"],"host":"endpoints"},"kinds":{"k":{` + cmd + `}}}`,
		"unit samples, no store": kind(`{` + cmd + `,"capabilities":["workspace","units"],"workspace":"git","projects":true,
			"units":{"samples":{}}}`),
		"shared without the units cap": kind(`{` + cmd + `,"capabilities":["workspace","shared"],"workspace":"git","projects":true,"shared":{"units":["a"]}}`),
		"shared, no config":            kind(`{` + cmd + `,"capabilities":["workspace","units","shared"],"workspace":"git","projects":true}`),
		"shared, no cap":               kind(`{` + cmd + `,"capabilities":["workspace","units"],"workspace":"git","projects":true,"shared":{"units":["a"]}}`),
		"shared, no units":             kind(`{` + cmd + `,"capabilities":["workspace","units","shared"],"workspace":"git","projects":true,"shared":{"units":[]}}`),
		"shared, a bad pattern": kind(`{` + cmd + `,"capabilities":["workspace","units","shared"],"workspace":"git","projects":true,
			"shared":{"units":["a"],"requires":[{"unit":"[","needs":["a"]}]}}`),
		"shared, needs nothing": kind(`{` + cmd + `,"capabilities":["workspace","units","shared"],"workspace":"git","projects":true,
			"shared":{"units":["a"],"requires":[{"unit":"b"}]}}`),
		"cache, no store":       kind(`{` + cmd + `,"capabilities":["cache"],"cache":{"command":["/b"],"version":"1"}}`),
		"cache, no config":      kind(`{` + cmd + `,"capabilities":["store","cache"]}`),
		"cache, no cap":         kind(`{` + cmd + `,"capabilities":["store"],"cache":{"command":["/b"],"version":"1"}}`),
		"cache, relative":       kind(`{` + cmd + `,"capabilities":["store","cache"],"cache":{"command":["b"],"version":"1"}}`),
		"cache, no version":     kind(`{` + cmd + `,"capabilities":["store","cache"],"cache":{"command":["/b"],"version":" "}}`),
		"cache, bad profile":    kind(`{` + cmd + `,"capabilities":["store","cache"],"cache":{"command":["/b"],"version":"1","profile":"A B"}}`),
		"cache, negative bytes": kind(`{` + cmd + `,"capabilities":["store","cache"],"cache":{"command":["/b"],"version":"1","maxBytes":-1}}`),
		"shared, bad staleness": kind(`{` + cmd + `,"capabilities":["workspace","units","shared"],"workspace":"git","projects":true,
			"shared":{"units":["a"],"staleness":"never"}}`),
		"submit, no tool": kind(`{` + cmd + `,"capabilities":["workspace","units"],"workspace":"git","projects":true,
			"units":{"submit":{"checks":[{"arguments":{}}]}}}`),
		"submit, arguments not an object": kind(`{` + cmd + `,"capabilities":["workspace","units"],"workspace":"git","projects":true,
			"units":{"submit":{"checks":[{"tool":"drc","arguments":[1]}]}}}`),
		"a bad unit rule": kind(`{` + cmd + `,"capabilities":["workspace","units"],"workspace":"git","projects":true,
			"units":{"discover":[{"match":"[","id":"x","paths":["x"]}]}}`),
		"records, no config": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true}`),
		"records, no capability": kind(`{` + cmd + `,"capabilities":["workspace","units"],"workspace":"git","projects":true,
			"records":{"tools":[{"tool":"t","record":"name","addr":"a","value":"v"}]}}`),
		"records, no units": kind(`{` + cmd + `,"capabilities":["workspace","records"],"workspace":"git","projects":true,
			"records":{"tools":[{"tool":"t","record":"name","addr":"a","value":"v"}]}}`),
		"records, no tools": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"tools":[]}}`),
		"records, bad dir": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"dir":"../x/","tools":[{"tool":"t","record":"name","addr":"a","value":"v"}]}}`),
		"records, dir not a folder": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"dir":"notes","tools":[{"tool":"t","record":"name","addr":"a","value":"v"}]}}`),
		"records, a template without store": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"dir":"notes/{sha8}/","tools":[{"tool":"t","record":"name","addr":"a","value":"v"}]}}`),
		"records, a template in the middle": kind(`{` + cmd + `,"capabilities":["workspace","store","units","records"],"workspace":"git","projects":true,
			"records":{"dir":"notes/{sha8}/x/","tools":[{"tool":"t","record":"name","addr":"a","value":"v"}]}}`),
		"records, import without a tool": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"tools":[{"tool":"t","record":"name","addr":"a","value":"v"}],"import":{"arguments":{}}}}`),
		"records, bad record": kind(`{` + cmd + `,"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
			"records":{"tools":[{"tool":"t","record":"Name","addr":"a","value":"v"}]}}`),
		"a bad claim kind": kind(`{` + cmd + `,"capabilities":["workspace","units"],"workspace":"git","projects":true,
			"units":{"claims":[{"tool":"t","arg":"a","kind":"area"}]}}`),
		"a claim without a tool": kind(`{` + cmd + `,"capabilities":["workspace","units"],"workspace":"git","projects":true,
			"units":{"claims":[{"arg":"a","kind":"path"}]}}`),
		"a claim without an arg": kind(`{` + cmd + `,"capabilities":["workspace","units"],"workspace":"git","projects":true,
			"units":{"claims":[{"tool":"t","kind":"path"}]}}`),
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

func TestParseConfigCapabilities(t *testing.T) {
	t.Parallel()
	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","relay":{"listen":"y","secretFile":"/run/secret"},"kinds":{
		"a":{"server":{"command":["/x"]},"capabilities":["workspace"]},
		"b":{"server":{"command":["/x"]},"capabilities":["relay","units","workspace","store","workspace"],"workspace":"git","projects":true}}}`))
	must(t, err)
	if a := c.Kinds["a"]; a.Workspace != "scratch" || !a.Has("workspace") || a.Has("relay") {
		t.Errorf("a = %+v", a)
	}
	if b := c.Kinds["b"]; b.Workspace != "git" || !slices.Equal(b.Capabilities, []string{"workspace", "store", "units", "relay"}) || !b.Projects {
		t.Errorf("b = %+v", b)
	}
	if b := c.Kinds["b"]; b.Units == nil || b.Units.MaxPerSession != 1 {
		t.Errorf("units gets its defaults: %+v", b.Units)
	}
	if a := c.Kinds["a"]; a.Units != nil {
		t.Errorf("a kind without units has no units config: %+v", a.Units)
	}
	if got := c.KindNames(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("KindNames = %v", got)
	}
}

func TestSharedConfig(t *testing.T) {
	t.Parallel()
	c := SharedConfig{Units: []string{"iface:*", "libs"}, Requires: []Requirement{{Unit: "board:*", Needs: []string{"iface:*"}}, {Unit: "libs", Needs: []string{"libs"}}}}
	must(t, c.complete())
	for _, tc := range []struct {
		unit, shared string
		want         bool
	}{
		{"board:io", "iface:a", true},
		{"board:io", "libs", false},
		{"sheet:io", "iface:a", false},
		{"iface:a", "iface:a", false},
		{"board:io", "board:main", false},
		{"libs", "libs", false},
	} {
		if got := c.Needs(tc.unit, tc.shared); got != tc.want {
			t.Errorf("Needs(%s, %s) = %v", tc.unit, tc.shared, got)
		}
	}
	if !c.IsShared("libs") || c.IsShared("board:io") {
		t.Error("IsShared")
	}
}

func TestPortalTrustsAProxyByAddressOrByPrefix(t *testing.T) {
	t.Parallel()
	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s",
		"portal":{"listen":"z","trustedProxies":["10.1.2.3/8","::ffff:192.0.2.1"]},
		"kinds":{"k":{"server":{"command":["/x"]}}}}`))
	must(t, err)

	got, err := c.Portal.Prefixes()

	must(t, err)
	if want := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.0.2.1/32")}; !slices.Equal(got, want) {
		t.Errorf("prefixes = %v, want %v", got, want)
	}
}

func TestSubmitCheckNeedsNoArguments(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"k":{"server":{"command":["/x"]},
		"capabilities":["workspace","units"],"workspace":"git","projects":true,
		"units":{"submit":{"checks":[{"tool":"drc"}]}}}}}`))

	must(t, err)
}

func TestCacheAcceptsZeroAsNoLimit(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"k":{"server":{"command":["/x"]},
		"capabilities":["store","cache"],
		"cache":{"command":["/b"],"version":"1","timeout":"0s","maxBytes":0}}}}`))

	must(t, err)
}

func TestRecordsImportNeedsNoArguments(t *testing.T) {
	t.Parallel()

	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"k":{"server":{"command":["/x"]},
		"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
		"records":{"import":{"tool":"i"},"tools":[{"tool":"t","record":"name","addr":"a","value":"v"}]}}}}`))

	must(t, err)
	if got := c.Kinds["k"].Records.Import.Tool; got != "i" {
		t.Errorf("import tool = %q", got)
	}
}

func TestRecordsDirDefaultsToNotes(t *testing.T) {
	t.Parallel()

	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"k":{"server":{"command":["/x"]},
		"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
		"records":{"tools":[{"tool":"t","record":"name","addr":"a","value":"v"}]}}}}`))

	must(t, err)
	if got := c.Kinds["k"].Records.Dir; got != "notes/" {
		t.Errorf("records dir = %q", got)
	}
}

func TestRecordsAcceptANestedDirWithoutTheStore(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"k":{"server":{"command":["/x"]},
		"capabilities":["workspace","units","records"],"workspace":"git","projects":true,
		"records":{"dir":"docs/notes/","tools":[{"tool":"t","record":"name","addr":"a","value":"v"}]}}}}`))

	must(t, err)
}

func TestKindNameLimits(t *testing.T) {
	t.Parallel()
	for name, ok := range map[string]bool{"a": true, "0": true, strings.Repeat("a", 63): true, "-a": false, "": false} {
		_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"` + name + `":{"server":{"command":["/x"]}}}}`))
		if (err == nil) != ok {
			t.Errorf("name %q: err = %v", name, err)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	writeFile(t, path, `{"listen":"x","stateDir":"/s","kinds":{"p":{"server":{"command":["/x"]}}}}`)
	if _, err := LoadConfig(path); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("a missing file must fail")
	}
}

func TestDurationMarshal(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(conf.Duration(90 * time.Second))
	if err != nil || string(b) != `"1m30s"` {
		t.Errorf("Marshal = %s, %v", b, err)
	}
}

func TestUnitsConfig(t *testing.T) {
	t.Parallel()
	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"k":{"server":{"command":["/x"]},
		"capabilities":["workspace","units","store"],"workspace":"git","projects":true,
		"units":{"discover":[{"match":"b/*.pcb","id":"board:{stem}","paths":["{dir}/"]}],"samples":{"paths":["n/{sha8}/"]},
			"claims":[{"tool":"t","arg":"a.b","kind":"path"},{"tool":"u","arg":"s","kind":"sample"},{"tool":"v","arg":"u","kind":"unit"}],
			"readOnly":["r"],"maxPerSession":3}}}}`))
	must(t, err)
	u := c.Kinds["k"].Units
	if len(u.Discover) != 1 || u.Samples == nil || len(u.Claims) != 3 || !slices.Equal(u.ReadOnly, []string{"r"}) || u.MaxPerSession != 3 {
		t.Errorf("units = %+v", u)
	}
}

func TestPortalAcceptsAHubAndPeersOverHTTPAndHTTPS(t *testing.T) {
	t.Parallel()

	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s",
		"portal":{"listen":"z","trustedProxies":["::1"],"hub":{"address":"192.0.2.1","tokenFile":"/t"},
			"peers":{"a":{"url":"http://192.0.2.14:8102","tokenFile":"/t","prefix":"/lab"},"b":{"url":"https://b.example/","tokenFile":"/t"}}},
		"kinds":{"k":{"server":{"command":["/x"]}}}}`))

	must(t, err)
	if len(c.Portal.Peers) != 2 || c.Portal.Hub == nil {
		t.Errorf("portal = %+v", c.Portal)
	}
}

func TestPortalHostTokensDefaultToAFolderInTheStateFolder(t *testing.T) {
	t.Parallel()

	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["::1"]},
		"kinds":{"k":{"server":{"command":["/x"]}}}}`))

	must(t, err)
	if c.Portal.HostTokenDir != "/s/host-tokens" {
		t.Errorf("hostTokenDir = %q", c.Portal.HostTokenDir)
	}
}

func TestPortalEndpointsNeedNoDashboard(t *testing.T) {
	t.Parallel()

	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s",
		"portal":{"listen":"z","trustedProxies":["::1"],"endpoints":{"metricsUrl":"http://192.0.2.20:9090/"}},
		"kinds":{"k":{"server":{"command":["/x"]}}}}`))

	must(t, err)
	if c.Portal.Endpoints.MetricsURL != "http://192.0.2.20:9090" {
		t.Errorf("metricsUrl = %q, want it without the trailing slash", c.Portal.Endpoints.MetricsURL)
	}
}

func TestAPeersPrefixMustBeACleanPath(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"lab", "/", "/lab/", "/lab/../x", "/la b", "/lab*"} {
		if err := CheckPrefix(bad); err == nil {
			t.Errorf("CheckPrefix(%q) passed", bad)
		}
	}
	if err := CheckPrefix("/lab/rea"); err != nil {
		t.Errorf("CheckPrefix(/lab/rea) = %v", err)
	}
}

func TestAnUnknownCallLogIsRefused(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","callLog":"all","kinds":{"p":{"server":{"command":["/bin/x"]}}}}`))

	if err == nil || !strings.Contains(err.Error(), "callLog") {
		t.Errorf("err = %v, want a refusal of callLog", err)
	}
}

func TestAnUnknownClientCountIsRefused(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","sessionsPerClientBy":"team","kinds":{"p":{"server":{"command":["/bin/x"]}}}}`))

	if err == nil || !strings.Contains(err.Error(), "sessionsPerClientBy") {
		t.Errorf("err = %v, want a refusal of sessionsPerClientBy", err)
	}
}

func TestTheIdentityScopeIsSbByDefault(t *testing.T) {
	t.Parallel()

	c, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["127.0.0.1"],
		"identity":{"issuer":"https://idp.example","audience":"sb","introspectionUrl":"https://idp.example/introspect"}},"kinds":{"p":{"server":{"command":["/bin/x"]}}}}`))

	if err != nil || c.Portal.Identity.Scope != "sb" || c.SessionsPerClientBy != ClientByName {
		t.Errorf("config = %+v, %v", c.Portal, err)
	}
}

func TestAWebKindCannotHoldData(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","kinds":{"p":{"web":true,"data":true,"server":{"command":["/bin/x"]}}}}`))

	if err == nil || !strings.Contains(err.Error(), "web cannot go with data") {
		t.Errorf("err = %v, want a refusal of a web kind with data", err)
	}
}

func TestAnUnknownScopesModeIsRefused(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","scopes":"sometimes","kinds":{"p":{"server":{"command":["/bin/x"]}}}}`))

	if err == nil || !strings.Contains(err.Error(), "scopes") {
		t.Errorf("err = %v, want a refusal of scopes", err)
	}
}

func TestABadProfileOrKeyHeaderIsRefused(t *testing.T) {
	t.Parallel()
	for name, portal := range map[string]string{
		"a bad profile name":        `"profiles":{"Web!":{"paths":["/web/"]}}`,
		"a profile with no path":    `"profiles":{"web":{"paths":[]}}`,
		"a path that is not a path": `"profiles":{"web":{"paths":["web/"]}}`,
		"a path with a query":       `"profiles":{"web":{"paths":["/web/?x=1"]}}`,
		"a bad key header":          `"keyHeader":"X Key"`,
		"a key header with DEL":     `"keyHeader":"X-Key\u007f"`,
		"an identity scope with :":  `"identity":{"issuer":"https://idp.example","audience":"sb","introspectionUrl":"https://idp.example/introspect","scope":"sb:x"}`,
		"no issuer":                 `"identity":{"audience":"sb","introspectionUrl":"https://idp.example/introspect"}`,
		"no audience":               `"identity":{"issuer":"https://idp.example","introspectionUrl":"https://idp.example/introspect"}`,
		"no introspection address":  `"identity":{"issuer":"https://idp.example","audience":"sb"}`,
		"tokens in clear":           `"identity":{"issuer":"https://idp.example","audience":"sb","introspectionUrl":"http://192.0.2.9/introspect"}`,
		"an address with a user":    `"identity":{"issuer":"https://idp.example","audience":"sb","introspectionUrl":"https://u:p@idp.example/introspect"}`,
		"an address with no host":   `"identity":{"issuer":"https://idp.example","audience":"sb","introspectionUrl":"https:///introspect"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["127.0.0.1"],` + portal + `},
				"kinds":{"p":{"server":{"command":["/bin/x"]}}}}`))

			if err == nil {
				t.Errorf("the config with %s was taken", name)
			}
		})
	}
}

// Without a name from the edge, the secret session id is the only credential. The config is valid, but the log says
// what to set.
func TestAConfigWithoutTheEdgeWarnsAtStart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*Config)
		warns  bool
	}{
		"no edge":         {func(*Config) {}, true},
		"trusted proxies": {func(c *Config) { c.TrustedProxies = []string{"127.0.0.1"} }, false},
		"scopes required": {func(c *Config) { c.Scopes = ScopesRequired }, true},
		"both":            {func(c *Config) { c.Scopes, c.TrustedProxies = ScopesRequired, []string{"127.0.0.1"} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var log lockedLog
			newEnv(t, func(c *Config, o *Options) {
				tc.change(c)
				o.Log = slog.New(slog.NewTextHandler(&log, nil))
			})
			if got := strings.Contains(log.String(), "level=WARN msg=\"weak config\"") && strings.Contains(log.String(), "trustedProxies"); got != tc.warns {
				t.Errorf("warning = %v, want %v:\n%s", got, tc.warns, log.String())
			}
		})
	}
}

func TestAnIntrospectionAddressOnThisHostNeedsNoTLS(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"x","stateDir":"/s","portal":{"listen":"z","trustedProxies":["127.0.0.1"],
		"identity":{"issuer":"https://idp.example","audience":"sb","introspectionUrl":"http://[::1]:8443/introspect"}},
		"kinds":{"p":{"server":{"command":["/bin/x"]}}}}`))
	if err != nil {
		t.Errorf("err = %v", err)
	}
}
