package relayapi_test

import (
	"testing"

	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

func TestRemoteIDHidesTheRepoAndTellsReposApart(t *testing.T) {
	t.Parallel()

	a, b := relayapi.RemoteID("git@example.com:o/a.git"), relayapi.RemoteID("git@example.com:o/b.git")

	if a == b || len(a) != 64 || a != relayapi.RemoteID("git@example.com:o/a.git") {
		t.Errorf("RemoteID = %s, %s", a, b)
	}
}
