package edge_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/edge"
)

func TestTheConfigReportsEachProblem(t *testing.T) {
	t.Parallel()

	_, err := edge.ParseConfig([]byte(`{
		"listeners":{"mcp":{"address":"0.0.0.0:8405"},"Bad":{"address":"systemd"}},
		"metrics":"localhost:1","callLog":"some",
		"servers":{"a_b":{"url":"http://192.0.2.1/mcp"},"ftp":{"url":"ftp://192.0.2.1"},"user":{"url":"http://u:p@192.0.2.1/mcp"}},
		"paths":{"no-slash":{"servers":["ftp"]},"/none":{"servers":[]},"/gone":{"servers":["gone"]},"/twice":{"servers":["ftp","ftp"]},
			"/fast":{"servers":["ftp"],"timeout":"1ms"},"/minus":{"servers":["ftp"],"requestsPerMinute":-1}}}`))

	if err == nil {
		t.Fatal("the config is valid")
	}
	for _, want := range []string{
		"listener mcp: address", `listener "Bad"`, "metrics", "callLog", `server "a_b"`, "server ftp: url", "server user: url", "path no-slash:",
		"path /none: servers is empty", `path /gone: there is no server "gone"`, "path /twice: server ftp is there twice", "path /fast: timeout",
		"path /minus: requestsPerMinute",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not name %s:\n%v", want, err)
		}
	}
	if _, err := edge.ParseConfig([]byte(`{"path":{}}`)); err == nil {
		t.Error("a config with an unknown field is valid")
	}
	if _, err := edge.ParseConfig([]byte(`{}`)); err == nil || !strings.Contains(err.Error(), "listeners is empty") || !strings.Contains(err.Error(), "paths is empty") {
		t.Errorf("an empty config gave %v", err)
	}
}

func TestLoadConfigSetsTheDefaults(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "edge.json")
	if err := os.WriteFile(path, []byte(`{"listeners":{"mcp":{"address":"systemd"}},"servers":{"a":{"url":"http://192.0.2.1/mcp"}},"paths":{"/a/mcp":{"servers":["a"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := edge.LoadConfig(path)
	_, missing := edge.LoadConfig(path + ".missing")

	if err != nil || time.Duration(cfg.Paths["/a/mcp"].Timeout) != 2*time.Minute || cfg.CallLog != "full" {
		t.Errorf("the config is %+v, %v", cfg, err)
	}
	if missing == nil {
		t.Error("a missing file gave no error")
	}
}

func TestTheLongestTimeoutIsADay(t *testing.T) {
	t.Parallel()
	for timeout, valid := range map[string]bool{"1s": true, "24h": true, "24h1s": false} {
		_, err := edge.ParseConfig([]byte(`{"listeners":{"mcp":{"address":"systemd"}},"servers":{"a":{"url":"http://192.0.2.1/mcp"}},` +
			`"paths":{"/a/mcp":{"servers":["a"],"timeout":"` + timeout + `"}}}`))

		if (err == nil) != valid {
			t.Errorf("the timeout %s gave %v", timeout, err)
		}
	}
}
