package records

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A session writes its work tree. A named pipe in place of its records file must not stop the gateway: it would
// block the writer of every session's records.
func TestANamedPipeInPlaceOfTheRecordsDoesNotBlockOtherSessions(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, adir := e.open()
	b, bdir := e.open()
	if err := os.MkdirAll(filepath.Join(adir, "notes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(adir, "notes", a+".jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.mcp.OK("app", a, "echo", `{"address":"0x1050","name":"main"}`)

	e.mcp.OK("app", b, "echo", `{"address":"0x2050","name":"other"}`)

	if got := readRecords(t, filepath.Join(bdir, "notes", b+".jsonl")); len(got) != 1 || got[0].Value != "other" {
		t.Errorf("b's records = %+v", got)
	}
}
