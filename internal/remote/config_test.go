package remote

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/runner"
)

// goodConfig is a valid config, as JSON, with the parts that a test changes.
const goodConfig = `{"gateway":"https://gw.example:8403","name":"web","tokenFile":"/run/secrets/runner-web",
	"certSha256":"%PIN%","stateDir":"/var/lib/sbr","group":"switchboard-runner",
	"kinds":{"browser":{"user":"browser","memoryMax":"1500M","server":{"command":["/bin/server","{workspace}"]},
		"sidecars":{"display":{"command":["/bin/display"]}}}}}`

const goodPin = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func parse(t *testing.T, edit func(string) string) (Config, error) {
	t.Helper()
	return ParseConfig([]byte(edit(strings.ReplaceAll(goodConfig, "%PIN%", goodPin))))
}

func TestConfigSetsDefaults(t *testing.T) {
	t.Parallel()

	c, err := parse(t, func(s string) string { return s })

	must(t, err)
	sc := c.Kinds["browser"].Sidecars["display"]
	if time.Duration(c.ReconnectGrace) != DefaultGrace || c.SystemdRun != "systemd-run" || c.Systemctl != "systemctl" ||
		sc.Ready != "socket" || time.Duration(sc.StartTimeout) != runner.DefaultSidecarStartTimeout {
		t.Fatalf("config = %+v", c)
	}
}

func TestBadConfigIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, old, new, want string }{
		{"unknown field", `"group"`, `"grup"`, "unknown field"},
		{"plain gateway without insecure", `https://gw`, `http://gw`, "use https://host:port"},
		{"gateway without a port", `gw.example:8403`, `gw.example`, "use https://host:port"},
		{"gateway with a path", `:8403"`, `:8403/x"`, "use https://host:port"},
		{"insecure with a pin", `"name"`, `"insecure":true,"name"`, "use http://host:port"},
		{"neither pin nor CA", `"certSha256":"` + goodPin + `",`, ``, "set one of certSha256 and caFile"},
		{"both pin and CA", `"stateDir"`, `"caFile":"/etc/ca.pem","stateDir"`, "set one of certSha256 and caFile"},
		{"short pin", goodPin, "abcd", "64 hex digits"},
		{"bad name", `"name":"web"`, `"name":"Web"`, "name"},
		{"relative token file", `/run/secrets/runner-web`, `secrets/runner-web`, "absolute"},
		{"no group", `"group":"switchboard-runner"`, `"group":""`, "group is required"},
		{"negative grace", `"group"`, `"reconnectGrace":"-1s","group"`, "below zero"},
		{"root user", `"user":"browser"`, `"user":"root"`, "not root"},
		{"no user", `"user":"browser"`, `"user":""`, "not root"},
		{"relative CA file", `"certSha256":"` + goodPin + `"`, `"caFile":"ca.pem"`, "caFile must be an absolute path"},
		{"bad cap", `"1500M"`, `"lots"`, "memoryMax"},
		{"bad endpoint name", `"sidecars"`, `"endpoints":{"Cli":{"server":{"command":["/bin/cli"]}}},"sidecars"`, `endpoint "Cli"`},
		{"relative endpoint command", `"sidecars"`, `"endpoints":{"cli":{"server":{"command":["cli"]}}},"sidecars"`, "endpoint cli: server.command"},
		{"relative server", `"/bin/server"`, `"server"`, "server.command"},
		{"shared tmp without sidecars", `,
		"sidecars":{"display":{"command":["/bin/display"]}}`, `,"sharedTmp":true`, "sharedTmp needs sidecars"},
		{"bad sidecar name", `"display":{`, `"Display":{`, "sidecar"},
		{"relative sidecar", `"/bin/display"`, `"display"`, "absolute"},
		{"bad ready", `["/bin/display"]}`, `["/bin/display"],"ready":"soon"}`, "ready"},
		{"negative sidecar timeout", `["/bin/display"]}`, `["/bin/display"],"startTimeout":"-1s"}`, "below zero"},
		{"long state dir", `/var/lib/sbr`, `/var/lib/` + strings.Repeat("s", 90), "longer than"},
		{"name local", `"name":"web"`, `"name":"local"`, "only it, is local"},
		{"cache on a runner not shared", `"sidecars"`, `"cache":{"command":["/bin/cache"]},"sidecars"`, "need a shared runner"},
		{"shared with a TLS gateway", `"name":"web"`, `"shared":true`, "dials unix:/path"},
		{"shared with a pin", `"https://gw.example:8403","name":"web"`, `"unix:/run/sb.sock","shared":true`, "has no TLS"},
		{"shared with a relative socket", `"https://gw.example:8403","name":"web","tokenFile":"/run/secrets/runner-web",
	"certSha256":"` + goodPin + `"`, `"unix:run/sb.sock","shared":true,"tokenFile":"/run/t"`, "dials unix:/path"},
		{"shared with a remote name", `"https://gw.example:8403","name":"web","tokenFile":"/run/secrets/runner-web",
	"certSha256":"` + goodPin + `"`, `"unix:/run/sb.sock","shared":true,"name":"web","tokenFile":"/run/t"`, "only it, is local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := parse(t, func(s string) string { return strings.Replace(s, tc.old, tc.new, 1) })

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSharedConfigIsTheLocalRunnerWithBuilders(t *testing.T) {
	t.Parallel()

	c, err := parse(t, func(s string) string {
		s = strings.Replace(s, `"https://gw.example:8403","name":"web"`, `"unix:/run/sb.sock","shared":true`, 1)
		s = strings.Replace(s, `"certSha256":"`+goodPin+`",`, ``, 1)
		return strings.Replace(s, `"sidecars"`, `"cache":{"command":["/bin/cache"]},"view":{"command":["/bin/view"]},"sidecars"`, 1)
	})

	must(t, err)
	if c.Name != SharedName || c.Kinds["browser"].Cache == nil || c.Kinds["browser"].View == nil {
		t.Fatalf("config = %+v", c)
	}
}

func TestInsecureConfigNeedsNoCertificate(t *testing.T) {
	t.Parallel()

	_, err := parse(t, func(s string) string {
		s = strings.Replace(s, `"certSha256":"`+goodPin+`",`, `"insecure":true,`, 1)
		return strings.Replace(s, "https://", "http://", 1)
	})

	must(t, err)
}

func TestInsecureConfigWithACertificateIsRefused(t *testing.T) {
	t.Parallel()
	for name, cert := range map[string]string{
		"pin":     `"certSha256":"` + goodPin + `",`,
		"CA file": `"caFile":"/etc/ca.pem",`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := parse(t, func(s string) string {
				s = strings.Replace(s, `"certSha256":"`+goodPin+`",`, `"insecure":true,`+cert, 1)
				return strings.Replace(s, "https://", "http://", 1)
			})

			if err == nil || !strings.Contains(err.Error(), "insecure has no certificate") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestConfigWithoutKindsIsRefused(t *testing.T) {
	t.Parallel()

	_, err := parse(t, func(s string) string {
		head, _, _ := strings.Cut(s, `"kinds"`)
		return head + `"kinds":{}}`
	})

	if err == nil || !strings.Contains(err.Error(), "no kinds") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadConfigReadsAFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "runner.json")
	must(t, os.WriteFile(path, []byte(strings.ReplaceAll(goodConfig, "%PIN%", goodPin)), 0o600))

	c, err := LoadConfig(path)

	must(t, err)
	if c.Name != "web" {
		t.Fatalf("name = %q", c.Name)
	}
}

func TestLoadConfigOfAMissingFileIsAnError(t *testing.T) {
	t.Parallel()

	_, err := LoadConfig(filepath.Join(t.TempDir(), "none.json"))

	if err == nil {
		t.Fatal("no error")
	}
}

func TestShortTokenIsRefused(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "token")
	must(t, os.WriteFile(path, []byte(strings.Repeat("x", MinToken-1)+"\n"), 0o600))

	_, err := ReadToken(path)

	if err == nil || strings.Contains(err.Error(), strings.Repeat("x", MinToken-1)) {
		t.Fatalf("err = %v: want a refusal that does not hold the token", err)
	}
}

func TestBadStartRequestIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body string }{
		{"not JSON", `{`},
		{"bad kind", `{"kind":"Web","project":"app","session":"S1"}`},
		{"probe with a session", `{"kind":"web","probe":true,"session":"S1"}`},
		{"probe with a project", `{"kind":"web","probe":true,"project":"app"}`},
		{"no session", `{"kind":"web","project":"app"}`},
		{"bad session", `{"kind":"web","project":"app","session":"../x"}`},
		{"bad project", `{"kind":"web","project":"-app","session":"S1"}`},
		{"long client", `{"kind":"web","project":"app","session":"S1","client":"` + strings.Repeat("c", maxClient+1) + `"}`},
		{"client with a line end", `{"kind":"web","project":"app","session":"S1","client":"a\nb"}`},
		{"negative grace", `{"kind":"web","project":"app","session":"S1","grace":-1}`},
		{"negative limit", `{"kind":"web","project":"app","session":"S1","limits":{"memoryMax":-1}}`},
		{"env", `{"kind":"web","project":"app","session":"S1","env":["A=b"]}`},
		{"bad endpoint", `{"kind":"web","project":"app","session":"S1","endpoint":"../cli"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseStart([]byte(tc.body))

			if err == nil {
				t.Fatal("not refused")
			}
		})
	}
}

func TestGoodStartRequestsAreRead(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"kind":"web","probe":true}`,
		`{"kind":"web","probe":true,"endpoint":"cli"}`,
		`{"kind":"web","project":"app","session":"S1","endpoint":"cli"}`,
		`{"kind":"web","project":"app","session":"S1","client":"` + strings.Repeat("c", maxClient) + `","grace":0}`,
	} {
		_, err := ParseStart([]byte(body))

		must(t, err)
	}
}

func TestClampKeepsTheOwnersLimitsUpToTheCap(t *testing.T) {
	t.Parallel()
	const gib = 1 << 30
	capped := runner.Limits{MemoryMax: 2 * gib, TasksMax: 200}
	for _, tc := range []struct {
		name             string
		capLimits, owner runner.Limits
		want             runner.Limits
	}{
		{"no cap keeps the owner's limits", runner.Limits{}, runner.Limits{MemoryMax: 8 * gib, TasksMax: 900}, runner.Limits{MemoryMax: 8 * gib, TasksMax: 900}},
		{"below the cap", capped, runner.Limits{MemoryMax: gib, TasksMax: 100}, runner.Limits{MemoryMax: gib, TasksMax: 100}},
		{"above the cap", capped, runner.Limits{MemoryMax: 8 * gib, TasksMax: 900}, capped},
		{"not set", capped, runner.Limits{}, capped},
		{"memory only", capped, runner.Limits{MemoryMax: gib}, runner.Limits{MemoryMax: gib, TasksMax: capped.TasksMax}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := Clamp(tc.capLimits, tc.owner)

			if got != tc.want {
				t.Fatalf("Clamp(%v, %v) = %v, want %v", tc.capLimits, tc.owner, got, tc.want)
			}
		})
	}
}

func TestOutputIsPassedOnLineByLine(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", maxSidecarLine+10)
	for _, tc := range []struct {
		name   string
		writes []string
		want   []string
	}{
		{"a line across writes", []string{"hel", "lo\nwor", "ld\n"}, []string{"hello", "world"}},
		{"carriage returns and empty lines", []string{"\none\r\n\r\n\ntwo\n"}, []string{"one", "two"}},
		{"a line without its end waits", []string{"done\npartial"}, []string{"done"}},
		{"a long line is cut", []string{long + "\n"}, []string{long[:maxSidecarLine], long[maxSidecarLine:]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			w := &lineWriter{emit: func(l string) { got = append(got, l) }}

			for _, s := range tc.writes {
				n, err := w.Write([]byte(s))
				must(t, err)
				if n != len(s) {
					t.Fatalf("wrote %d of %d bytes", n, len(s))
				}
			}

			if !slices.Equal(got, tc.want) {
				t.Fatalf("lines = %q, want %q", got, tc.want)
			}
		})
	}
}
