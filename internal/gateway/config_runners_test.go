package gateway

import (
	"strings"
	"testing"
)

// runnersConfig is a gateway config with the kinds "browser" and "shell" on the remote runner "web", as JSON.
const runnersConfig = `{"listen":"127.0.0.1:0","stateDir":"/var/lib/switchboard",
	"kinds":{
		"firmware":{"server":{"command":["/bin/fw"]}},
		"browser":{"capabilities":["workspace","sidecars"]},
		"shell":{}},
	"runners":{"listen":"0.0.0.0:8403","certFile":"/run/secrets/runners.crt","keyFile":"/run/secrets/runners.key",
		"remote":{"web":{"tokenFile":"/run/secrets/runner-web","kinds":["browser","shell"]}}}}`

func TestRunnersConfigIsRead(t *testing.T) {
	t.Parallel()

	c, err := ParseConfig([]byte(runnersConfig))

	must(t, err)
	if c.Kinds["browser"].runner != "web" || c.Kinds["shell"].runner != "web" || c.Kinds["firmware"].runner != "" {
		t.Fatalf("runners of the kinds: browser %q, shell %q, firmware %q", c.Kinds["browser"].runner, c.Kinds["shell"].runner, c.Kinds["firmware"].runner)
	}
}

func TestBadRunnersConfigIsRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, old, new, want string }{
		{"no listen", `"listen":"0.0.0.0:8403",`, ``, "runners: listen is required"},
		{"no certificate", `"certFile":"/run/secrets/runners.crt",`, ``, "certFile and keyFile"},
		{"insecure with a certificate", `"remote":{`, `"insecure":true,"remote":{`, "insecure has no certificate"},
		{"insecure with a key only", `"certFile":"/run/secrets/runners.crt",`, `"insecure":true,`, "insecure has no certificate"},
		{"no runner", `"remote":{"web"`, `"remote":{},"x":{"web"`, "unknown field"},
		{"bad runner name", `"web":{`, `"Web":{`, "name"},
		{"relative token file", `/run/secrets/runner-web`, `runner-web`, "tokenFile"},
		{"no kinds", `"kinds":["browser","shell"]`, `"kinds":[]`, "no kinds"},
		{"unknown kind", `["browser","shell"]`, `["browser","shell","other"]`, `kind "other" is not in the config`},
		{"kind twice", `["browser","shell"]}`, `["browser"]},"web2":{"tokenFile":"/t","kinds":["browser"]}`, "on two runners"},
		{"server on a remote kind", `"shell":{}`, `"shell":{"server":{"command":["/bin/sh"]}}`, "its config holds the command"},
		{"sidecars on a remote kind", `"shell":{}`, `"shell":{"capabilities":["sidecars"],"sidecars":{"x":{"command":["/bin/x"]}}}`, "its config holds them"},
		{"shared tmp on a remote kind", `"shell":{}`, `"shell":{"sharedTmp":true}`, "its config holds them"},
		{"git on a remote kind", `"shell":{}`, `"shell":{"capabilities":["workspace"],"workspace":"git","projects":true}`, "workspace git cannot run on a remote runner"},
		{"store on a remote kind", `"shell":{}`, `"shell":{"capabilities":["store"]}`, "capability store cannot run on a remote runner"},
		{"local kind without a server", `"firmware":{"server":{"command":["/bin/fw"]}}`, `"firmware":{}`, "server.command"},
		{"endpoint server on a remote kind", `"shell":{}`, `"shell":{"endpoints":{"cli":{"server":{"command":["/bin/sh"]}}}}`, "the runner's config holds the endpoint's server"},
		{"empty endpoint on a local kind", `"firmware":{"server":{"command":["/bin/fw"]}}`, `"firmware":{"server":{"command":["/bin/fw"]},"endpoints":{"cli":{}}}`, "give a server, tools, or both"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := ParseConfig([]byte(strings.Replace(runnersConfig, tc.old, tc.new, 1)))

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRunnersConfigWithoutRemoteRunnersIsRefused(t *testing.T) {
	t.Parallel()

	_, err := ParseConfig([]byte(`{"listen":"127.0.0.1:0","stateDir":"/var/lib/switchboard",
		"kinds":{"p":{"server":{"command":["/bin/p"]}}},"runners":{"listen":"0.0.0.0:8403","insecure":true,"remote":{}}}`))

	if err == nil || !strings.Contains(err.Error(), "no remote runner") {
		t.Fatalf("err = %v", err)
	}
}

func TestGatewayWithAShortRunnerTokenDoesNotStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir+"/token", "short")
	c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:0","stateDir":` + quote(dir) + `,"kinds":{"p":{}},
		"runners":{"listen":"0.0.0.0:8403","insecure":true,"remote":{"web":{"tokenFile":` + quote(dir+"/token") + `,"kinds":["p"]}}}}`))
	must(t, err)

	_, err = New(c, Options{})

	if err == nil || !strings.Contains(err.Error(), "at least 32") {
		t.Fatalf("err = %v", err)
	}
}

func TestGatewayWithoutItsRunnersCertificateDoesNotStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, dir+"/token", runnerToken)
	c, err := ParseConfig([]byte(`{"listen":"127.0.0.1:0","stateDir":` + quote(dir) + `,"kinds":{"p":{}},
		"runners":{"listen":"0.0.0.0:8403","certFile":` + quote(dir+"/none.crt") + `,"keyFile":` + quote(dir+"/none.key") + `,
		"remote":{"web":{"tokenFile":` + quote(dir+"/token") + `,"kinds":["p"]}}}}`))
	must(t, err)

	_, err = New(c, Options{})

	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("err = %v", err)
	}
}
