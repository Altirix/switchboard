package gateway

import (
	"math/rand/v2"
	"testing"

	"github.com/Altirix/switchboard/internal/gittest"
	"github.com/Altirix/switchboard/internal/wire/relayapi"
)

// Git sends a push over http.postBuffer (1 MiB) as a chunked body without a length.
func TestTheRelayPushesAPackThatGitSendsInChunks(t *testing.T) {
	t.Parallel()
	_, ts := relayEnv(t)
	noise := make([]byte, 2<<20)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(noise) // Data that git cannot compress below the buffer.
	repo := gittest.Remote(t, map[string]string{"noise": string(noise)})

	gittest.Run(t, repo, "-c", "protocol.http.allow=always", "-c", "http.extraHeader=Authorization: Bearer "+testSecret,
		"-c", "http.extraHeader="+relayapi.HeaderRemote+": "+relayapi.RemoteID("git@example.com:o/app.git"),
		"push", "--quiet", ts.URL+"/v1/git/app/cache.git", "main")
}
