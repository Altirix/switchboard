package gateway

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Altirix/switchboard/internal/conf"
)

// The test server listens on 127.0.0.1, so a config that trusts it makes the test client the edge.
const (
	asEdge     = "127.0.0.1"
	notTheEdge = "192.0.2.1"
)

// openAs opens a session with the client name that the edge sets, and gives its id.
func (e *env) openAs(client string) string {
	e.t.Helper()
	r := e.do(http.MethodPost, "", initBody, HeaderClient, client)
	if r.status != http.StatusOK || r.header.Get(HeaderSession) == "" {
		e.t.Fatalf("initialize as %s = %d %s", client, r.status, r.body)
	}
	return r.header.Get(HeaderSession)
}

// refusedAs opens a session as client that the gateway must refuse with code, and gives the error.
func (e *env) refusedAs(client string, code int) string {
	e.t.Helper()
	r := e.do(http.MethodPost, "", initBody, HeaderClient, client)
	if r.status != http.StatusServiceUnavailable || len(r.msgs) != 1 || r.msgs[0].Error == nil || r.msgs[0].Error.Code != code {
		e.t.Fatalf("initialize as %s = %d %s, want 503 with code %d", client, r.status, r.body, code)
	}
	return r.msgs[0].Error.Message
}

// clientLimit makes an env whose edge is proxy, with a limit of perClient sessions for each client.
func clientLimit(t *testing.T, proxy string, perClient int) *env {
	t.Helper()
	return newEnv(t, func(c *Config, _ *Options) {
		c.TrustedProxies = []string{proxy}
		c.MaxSessionsPerClient = perClient
		editKind(c, func(k *Kind) { k.MaxSessions = 10; k.EvictAfterIdle = conf.Duration(time.Minute) })
	})
}

func TestTheEdgeNamesTheClient(t *testing.T) {
	t.Parallel()
	e := clientLimit(t, asEdge, 0)

	sid := e.openAs("ci-bot")

	if got := e.srv.session(sid).Client(); got != "ci-bot" {
		t.Errorf("client = %q, want the edge's name ci-bot", got)
	}
}

// With trustedProxies, only the edge reaches the gateway: a request from another address cannot name a client, and
// cannot open a session at all.
func TestOnlyTheEdgeCanNameTheClient(t *testing.T) {
	t.Parallel()
	e := clientLimit(t, notTheEdge, 0)

	r := e.do(http.MethodPost, "", initBody, HeaderClient, "ci-bot")

	scopeRefused(t, r)
}

func TestAClientAtItsLimitIsRefused(t *testing.T) {
	t.Parallel()
	e := clientLimit(t, asEdge, 2)
	e.openAs("ci-bot")
	e.openAs("ci-bot")

	msg := e.refusedAs("ci-bot", CodeClientLimit)

	for _, want := range []string{"client ci-bot has its limit of 2 sessions", "Try again in 1m0s"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not say %q", msg, want)
		}
	}
}

func TestOneClientAtItsLimitDoesNotStopAnother(t *testing.T) {
	t.Parallel()
	e := clientLimit(t, asEdge, 1)
	e.openAs("ci-bot")

	e.openAs("review-bot")
}

func TestTheClientLimitCountsEveryProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.TrustedProxies = []string{asEdge}
		c.MaxSessionsPerClient = 1
		c.Kinds["q"] = c.Kinds["p"]
	})
	e.openAs("ci-bot")
	e.url = e.http.URL + "/q/mcp"

	e.refusedAs("ci-bot", CodeClientLimit)
}

// A name from clientInfo is the agent's choice. If it counted, an agent could take another client's name and fill
// that client's limit.
func TestANameFromClientInfoDoesNotCount(t *testing.T) {
	t.Parallel()
	e := clientLimit(t, asEdge, 1)

	e.open()
	e.open()
}

// An agent can put the edge's name for another client in clientInfo. Its session must not use up that client's limit.
func TestAnAgentCannotTakeTheLimitOfAnotherClient(t *testing.T) {
	t.Parallel()
	e := clientLimit(t, asEdge, 1)
	r := e.do(http.MethodPost, "", strings.Replace(initBody, `"name":"tester"`, `"name":"ci-bot"`, 1))
	if r.status != http.StatusOK {
		t.Fatalf("initialize with the name ci-bot in clientInfo = %d %s", r.status, r.body)
	}

	e.openAs("ci-bot")
}

func TestAClientAtItsLimitEndsItsIdlestSession(t *testing.T) {
	t.Parallel()
	e := clientLimit(t, asEdge, 1)
	older := e.openAs("ci-bot")
	e.clock.Add(2 * time.Minute)

	newer := e.openAs("ci-bot")

	if got := e.waitEnd(older); got != "ended: evicted" {
		t.Errorf("older session: %q", got)
	}
	if e.srv.session(newer) == nil {
		t.Error("the new session must stay")
	}
}

// A session's id can leak, such as in the trailer of a commit that another agent reads. The id alone must not let
// another client use the session.
func TestASessionAnswersOnlyTheClientThatOpenedIt(t *testing.T) {
	t.Parallel()
	for name, headers := range map[string][]string{
		"another client": {HeaderClient, "review-bot"},
		"no client":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := clientLimit(t, asEdge, 0)
			sid := e.openAs("ci-bot")

			r := e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, headers...)

			if r.status != http.StatusNotFound {
				t.Errorf("a request of %s = %d %s, want 404", name, r.status, r.body)
			}
		})
	}
}

// An edge that adds its header, and does not replace the one that the agent sent, passes two values on. The first
// may be the agent's own, so the gateway trusts neither.
func TestAnEdgeHeaderThatComesTwiceIsRefused(t *testing.T) {
	t.Parallel()
	for _, header := range []string{HeaderClient, HeaderScope} {
		t.Run(header, func(t *testing.T) {
			t.Parallel()
			e := clientLimit(t, asEdge, 0)
			must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {"board", "lab"}}))
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.url, strings.NewReader(initBody))
			must(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Add(header, "lab")
			req.Header.Add(header, "board")

			resp, err := e.http.Client().Do(req)

			must(t, err)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("initialize with %s twice = %d, want 400", header, resp.StatusCode)
			}
		})
	}
}
