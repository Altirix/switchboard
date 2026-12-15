package main

import (
	"bytes"
	"testing"
)

func TestRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		args               []string
		code               int
		wantOut, wantError string
	}{
		{name: "version prints the version", args: []string{"version"}, code: 0, wantOut: "dev\n"},
		{name: "no command prints the usage", code: 2, wantError: "usage: switchboard version\n"},
		{name: "an unknown command prints the usage", args: []string{"serve"}, code: 2, wantError: "usage: switchboard version\n"},
		{name: "extra arguments print the usage", args: []string{"version", "x"}, code: 2, wantError: "usage: switchboard version\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out, errOut bytes.Buffer
			if code := run(tt.args, &out, &errOut); code != tt.code {
				t.Fatalf("run() = %d, want %d", code, tt.code)
			}
			if out.String() != tt.wantOut || errOut.String() != tt.wantError {
				t.Fatalf("stdout %q, stderr %q", out.String(), errOut.String())
			}
		})
	}
}
