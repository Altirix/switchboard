package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/gate"
)

func TestParseConfig(t *testing.T) {
	t.Parallel()
	c, err := ParseConfig([]byte(`{"gateway":"http://10.0.0.5:8412/","secretFile":"/run/s","stateDir":"/var/lib/r"}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Gateway != "http://10.0.0.5:8412" || time.Duration(c.SyncEvery) != 5*time.Minute {
		t.Errorf("config = %+v", c)
	}
	c, err = ParseConfig([]byte(`{"gateway":"https://g","secretFile":"/s","stateDir":"/d","syncEvery":"1m","sshCommand":"ssh","sshCommands":{"a":"ssh -i k"},"maxCommits":50,"baseBranches":{"a":"develop"}}`))
	if err != nil || time.Duration(c.SyncEvery) != time.Minute || c.SSHCommands["a"] != "ssh -i k" || c.MaxCommits != 50 || c.BaseBranches["a"] != "develop" {
		t.Errorf("config = %+v, %v", c, err)
	}
	for name, body := range map[string]string{
		"not json":        `{`,
		"unknown field":   `{"gateway":"http://g","secretFile":"/s","stateDir":"/d","x":1}`,
		"no gateway":      `{"secretFile":"/s","stateDir":"/d"}`,
		"ftp":             `{"gateway":"ftp://g","secretFile":"/s","stateDir":"/d"}`,
		"no host":         `{"gateway":"http://","secretFile":"/s","stateDir":"/d"}`,
		"bad address":     `{"gateway":"http://g:x:y/%zz","secretFile":"/s","stateDir":"/d"}`,
		"relative secret": `{"gateway":"http://g","secretFile":"s","stateDir":"/d"}`,
		"relative state":  `{"gateway":"http://g","secretFile":"/s","stateDir":"d"}`,
		"key and keys":    `{"gateway":"http://g","secretFile":"/s","stateDir":"/d","deployKeys":true,"sshCommand":"ssh -i /k"}`,
		"quoted state":    `{"gateway":"http://g","secretFile":"/s","stateDir":"/d'x","deployKeys":true}`,
		"negative limit":  `{"gateway":"http://g","secretFile":"/s","stateDir":"/d","maxCommits":-1}`,
		"option as base":  `{"gateway":"http://g","secretFile":"/s","stateDir":"/d","baseBranches":{"a":"--x"}}`,
		"agent's base":    `{"gateway":"http://g","secretFile":"/s","stateDir":"/d","baseBranches":{"a":"agent/x"}}`,
	} {
		if _, err := ParseConfig([]byte(body)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestTheDeployKeyLimitsApplyOnlyWithDeployKeys(t *testing.T) {
	t.Parallel()
	// Without deployKeys the relay names no key file, so a quote in the state folder and a key of its own are fine.
	for name, body := range map[string]string{
		"quoted state":     `{"gateway":"http://g","secretFile":"/s","stateDir":"/d'x"}`,
		"a key of its own": `{"gateway":"http://g","secretFile":"/s","stateDir":"/d","sshCommand":"ssh -i /k"}`,
	} {
		if _, err := ParseConfig([]byte(body)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLoadConfigAndNew(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "relay.json")
	secret := filepath.Join(dir, "secret")
	body := `{"gateway":"http://127.0.0.1:1","secretFile":"` + secret + `","stateDir":"` + dir + `"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, nil); err == nil {
		t.Error("New without the secret file must fail")
	}
	if err := os.WriteFile(secret, []byte("  s3cret  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := New(cfg, nil)
	if err != nil || r.secret != "s3cret" || r.Retry != 2*time.Second || r.http.Timeout != 2*time.Minute {
		t.Fatalf("New = %+v, %v", r, err)
	}
	if _, err := LoadConfig(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("a missing config must fail")
	}
	// A gateway that does not answer: Run retries until the context ends.
	r.Retry = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := r.Run(ctx); err != nil {
		t.Errorf("Run = %v", err)
	}
}

func TestBlobHashes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	r := &Relay{}
	if _, err := r.git.Run(context.Background(), dir, "init", "--quiet", "--bare"); err != nil {
		t.Fatal(err)
	}
	out, err := r.git.RunInput(context.Background(), dir, nil, strings.NewReader("sample"), "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(out)
	sum := sha256.Sum256([]byte("sample"))
	want := hex.EncodeToString(sum[:])
	blobs := []gate.Blob{{Path: "s.bin", Size: 6}}
	// Without sample hashes the content is not read.
	if err := r.blobHashes(context.Background(), dir, gate.Policy{}, blobs, []string{id}); err != nil || blobs[0].SHA256 != "" {
		t.Errorf("no samples: %+v, %v", blobs, err)
	}
	pol := gate.Policy{AllowedBranch: "agent/x", AllPaths: true, SampleHashes: []string{strings.ToUpper(want)}}
	if err := r.blobHashes(context.Background(), dir, pol, blobs, []string{id}); err != nil || blobs[0].SHA256 != want {
		t.Errorf("hash = %+v, %v", blobs, err)
	}
	if ref := gate.Check(pol, gate.Update{Ref: "refs/heads/agent/x", Old: "0000", New: id, Blobs: blobs}); ref == nil || ref.Reason != gate.BlobIsSample {
		t.Errorf("a sample must be refused: %v", ref)
	}
	if err := r.blobHashes(context.Background(), dir, pol, blobs, []string{strings.Repeat("1", len(id))}); err == nil {
		t.Error("a missing blob must fail")
	}
}
