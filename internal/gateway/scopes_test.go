package gateway

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/testmcp"
)

// scopeEnv makes an env whose edge is the test client, with the given scopes mode and a client limit. The scope
// "board" holds the project p.
func scopeEnv(t *testing.T, mode string, perClient int) *env {
	t.Helper()
	e := newEnv(t, func(c *Config, _ *Options) {
		c.TrustedProxies = []string{asEdge}
		c.Scopes = mode
		c.MaxSessionsPerClient = perClient
		editKind(c, func(k *Kind) { k.MaxSessions = 10 })
	})
	must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {"board"}}))
	return e
}

// initAs sends initialize with the scope header, and gives the reply.
func (e *env) initAs(scope string) reply {
	e.t.Helper()
	return e.do(http.MethodPost, "", initBody, HeaderScope, scope)
}

// scopeRefused checks that a reply is the scope refusal.
func scopeRefused(t *testing.T, r reply) {
	t.Helper()
	if r.status != http.StatusForbidden || len(r.msgs) != 1 || r.msgs[0].Error == nil || r.msgs[0].Error.Code != CodeNoScope {
		t.Errorf("reply = %d %s, want 403 with code %d", r.status, r.body, CodeNoScope)
	}
}

func TestAScopeThatHoldsTheProjectNamesTheSession(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesOptional, 0)

	r := e.initAs("board")

	sess := e.srv.session(r.header.Get(HeaderSession))
	if sess == nil || sess.Client() != "scope:board" {
		t.Fatalf("initialize = %d %s, want a session of the client scope:board", r.status, r.body)
	}
	if got := e.srv.AuditTail(1, nil); got[0].Actor != "scope:board" || got[0].Action != "session.start" {
		t.Errorf("audit = %+v, want session.start by scope:board", got)
	}
}

func TestAScopeThatDoesNotHoldTheProjectIsRefused(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesOptional, 0)

	r := e.initAs("firmware")

	scopeRefused(t, r)
}

// A process on the edge's host, such as a session's server, that calls the gateway past the edge gets nothing, also
// with optional scopes and with or without a scope header.
func TestARequestFromOutsideTheEdgeIsRefused(t *testing.T) {
	t.Parallel()
	for name, headers := range map[string][]string{"no scope": nil, "a scope": {HeaderScope, "board"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, func(c *Config, _ *Options) { c.TrustedProxies = []string{notTheEdge} })
			must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {"board"}}))

			r := e.do(http.MethodPost, "", initBody, headers...)

			scopeRefused(t, r)
		})
	}
}

func TestRequiredScopesRefuseARequestWithoutOne(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesRequired, 0)

	r := e.do(http.MethodPost, "", initBody)

	scopeRefused(t, r)
}

// Without a scope that admits it, a caller must not learn which projects the gateway has.
func TestARefusedCallerCannotTellAMissingProject(t *testing.T) {
	t.Parallel()
	for name, headers := range map[string][]string{
		"no scope":                  nil,
		"a scope without a project": {HeaderScope, "board"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := scopeEnv(t, ScopesRequired, 0)
			e.url = e.http.URL + "/missing/mcp"

			r := e.do(http.MethodPost, "", initBody, headers...)

			scopeRefused(t, r)
		})
	}
}

func TestOptionalScopesLetARequestWithoutOneIn(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesOptional, 0)

	r := e.do(http.MethodPost, "", initBody)

	if r.status != http.StatusOK {
		t.Errorf("initialize without a scope = %d %s", r.status, r.body)
	}
}

func TestASessionNeedsTheScopeThatOpenedIt(t *testing.T) {
	t.Parallel()
	for name, headers := range map[string][]string{
		"no scope":      nil,
		"another scope": {HeaderScope, "lab"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := scopeEnv(t, ScopesOptional, 0)
			must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {"board", "lab"}}))
			sid := e.initAs("board").header.Get(HeaderSession)

			r := e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, headers...)

			scopeRefused(t, r)
		})
	}
}

func TestAScopeCountsForTheClientLimit(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesOptional, 1)
	e.initAs("board")

	r := e.initAs("board")

	if r.status != http.StatusServiceUnavailable || r.msgs[0].Error.Code != CodeClientLimit {
		t.Errorf("a second session of the scope = %d %s, want the client limit", r.status, r.body)
	}
}

func TestAScopeThatLosesTheProjectEndsItsSessions(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesOptional, 0)
	sid := e.initAs("board").header.Get(HeaderSession)

	must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {"lab"}}))

	if got := e.waitEnd(sid); got != "ended: scope changed" {
		t.Errorf("end = %q", got)
	}
}

func TestTheHeldScopesSurviveARestart(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesOptional, 0)

	again := mustNew(t, e.cfg, Options{})

	if got := again.HeldScopes(); len(got) != 1 || len(got["p"]) != 1 || got["p"][0] != "board" {
		t.Errorf("held after a restart = %v", got)
	}
}

func TestARemovedProjectLeavesItsScopes(t *testing.T) {
	t.Parallel()
	e := projectEnv(t)
	e.addProject(Project{Name: "app", Kind: "code"})
	must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"app": {"board"}, "p": {"board"}}))

	must(t, e.srv.RemoveProject(t.Context(), "app"))

	if got := e.srv.HeldScopes(); len(got) != 1 || got["app"] != nil {
		t.Errorf("held = %v, want only p", got)
	}
}

func TestABadHeldScopeIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	for name, held := range map[string]map[string][]string{
		"bad project": {"../x": {"board"}},
		"bad scope":   {"p": {"Board!"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := e.srv.SetHeldScopes(t.Context(), held)

			if err == nil {
				t.Errorf("held %v was taken", held)
			}
		})
	}
}

func TestASessionWithoutAScopeStaysWhenTheScopesChange(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesOptional, 0)
	sid := e.open()

	must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {"lab"}}))

	if r := e.do(http.MethodPost, sid, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); r.status != http.StatusOK {
		t.Errorf("the session without a scope = %d %s, want it to go on", r.status, r.body)
	}
}

func TestAProjectThatNoScopeHoldsIsLeftOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)

	must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {}}))

	if got := e.srv.HeldScopes(); len(got) != 0 {
		t.Errorf("held = %v, want none", got)
	}
}

func TestAScopeOpensTheEndpointsOfItsProjectOnly(t *testing.T) {
	t.Parallel()
	e := newEnv(t, func(c *Config, o *Options) {
		withEndpoint(EndpointConfig{Server: ownServer(testmcp.ModeServe)})(c, o)
		c.TrustedProxies = []string{asEdge}
	})
	must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {"board"}}))
	cli := e.at("cli")

	held := cli.initAs("board")
	other := cli.initAs("firmware")

	if sess := e.srv.session(held.header.Get(HeaderSession)); sess == nil || sess.Client() != "scope:board" {
		t.Errorf("initialize on the endpoint = %d %s, want a session of scope:board", held.status, held.body)
	}
	scopeRefused(t, other)
}

// initAsUser sends initialize with the scope and the user headers, and gives the reply.
func (e *env) initAsUser(scope, user string) reply {
	e.t.Helper()
	return e.do(http.MethodPost, "", initBody, HeaderScope, scope, HeaderAgentUser, user)
}

func TestTheAuditNamesTheUserBesideTheScope(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesOptional, 0)

	e.initAsUser("board", "alice")

	got := e.srv.AuditTail(1, func(a AuditEntry) bool { return a.Action == "session.start" })
	if len(got) != 1 || got[0].Actor != ScopePrefix+"board" || got[0].User != "alice" {
		t.Errorf("audit = %+v", got)
	}
}

func TestAUserWithoutAScopeIsNotRead(t *testing.T) {
	t.Parallel()
	e := scopeEnv(t, ScopesOptional, 0)

	e.do(http.MethodPost, "", initBody, HeaderAgentUser, "alice")

	got := e.srv.AuditTail(1, func(a AuditEntry) bool { return a.Action == "session.start" })
	if len(got) != 1 || got[0].User != "" {
		t.Errorf("audit = %+v", got)
	}
}

func TestTheClientLimitCanCountByUser(t *testing.T) {
	t.Parallel()
	for by, wantRefused := range map[string]bool{ClientByUser: true, ClientByName: false} {
		t.Run(by, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, func(c *Config, _ *Options) {
				c.TrustedProxies = []string{asEdge}
				c.MaxSessionsPerClient = 1
				c.SessionsPerClientBy = by
				editKind(c, func(k *Kind) { k.MaxSessions = 10 })
			})
			must(t, e.srv.SetHeldScopes(t.Context(), map[string][]string{"p": {"board", "lab"}}))
			e.initAsUser("board", "alice")

			r := e.initAsUser("lab", "alice")

			refused := r.status == http.StatusServiceUnavailable && r.msgs[0].Error.Code == CodeClientLimit
			if refused != wantRefused {
				t.Errorf("a second session of alice in another scope = %d %s", r.status, r.body)
			}
			if wantRefused && !strings.Contains(r.msgs[0].Error.Message, "client user:alice has its limit") {
				t.Errorf("refusal = %s", r.msgs[0].Error.Message)
			}
		})
	}
}
