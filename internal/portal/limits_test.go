package portal

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Altirix/switchboard/internal/remote"
	"github.com/Altirix/switchboard/internal/remote/remotetest"
	"github.com/Altirix/switchboard/internal/runner"
)

// limitedKinds is the kind notes, whose runner caps its units.
const limitedKinds = `{"notes":{"server":{"command":["/x"]},"projects":true}}`

// newLimitedEnv is a portal whose runner caps the units of the kind notes at 1G and 64 tasks.
func newLimitedEnv(t *testing.T) *env {
	t.Helper()
	state := t.TempDir()
	r := remotetest.New(t, state, map[string]remote.Kind{"notes": {
		User: "notes", MemoryMax: "1G", TasksMax: "64", Server: runner.Command{Command: []string{"/x"}},
	}})
	e := newBareEnvIn(t, state, `"runner":{"socket":"`+r.Socket+`","tokenFile":"`+r.TokenFile+`"},`, limitedKinds)
	r.Start(t, e.srv.ServeLocalRunner)
	remotetest.Wait(t, "the runner to connect", func() bool { return e.srv.Ready().Ready })
	return e
}

func TestOwnerSetsLowerLimitsOfAKind(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t)

	e.apiTo(http.StatusOK, http.MethodPut, "/api/v1/kinds/notes/limits", `{"memoryMax":"512M","tasksMax":""}`)

	kinds := e.get("/api/v1/kinds", http.StatusOK)
	if !strings.Contains(kinds, `"limits":{"cap":{"memoryMax":1073741824,"tasksMax":64},"set":{"memoryMax":536870912}}`) {
		t.Errorf("kinds = %s", kinds)
	}
	page := e.get("/local/kinds", http.StatusOK)
	for _, want := range []string{"Cap: memory 1G, 64 tasks.", "Now: memory 512M, 64 tasks.", `value="512M"`, `action="/local/kinds/notes/limits"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the Kinds page has no %q", want)
		}
	}
	if audit := e.get("/api/v1/audit?action=kind.limits", http.StatusOK); !strings.Contains(audit, "memory 512M, 64 tasks") {
		t.Errorf("audit = %s", audit)
	}
}

func TestTheLimitsFormSavesAndRefuses(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t)

	e.formTo("/local/kinds?msg=limits-saved", "/local/kinds/notes/limits", url.Values{"memoryMax": {""}, "tasksMax": {"16"}})
	e.formTo("/local/kinds?msg=limits-refused", "/local/kinds/notes/limits", url.Values{"memoryMax": {"2G"}})
	e.formTo("/local/kinds?msg=limits-refused", "/local/kinds/notes/limits", url.Values{"tasksMax": {"lots"}})

	if page := e.get("/local/kinds", http.StatusOK); !strings.Contains(page, `value="16"`) || !strings.Contains(page, "Now: memory 1G, 16 tasks.") {
		t.Errorf("a refused form changed the limits, or the saved one is gone:\n%s", page)
	}
	if status, _ := e.form("/local/kinds/nope/limits", url.Values{"tasksMax": {"1"}}); status != http.StatusNotFound {
		t.Errorf("a form for no kind = %d", status)
	}
}

func TestTheLimitsAPIRefusesWhatItCannotSet(t *testing.T) {
	t.Parallel()
	e := newLimitedEnv(t)
	bare := newBareEnv(t, limitedKinds)

	e.apiTo(http.StatusBadRequest, http.MethodPut, "/api/v1/kinds/notes/limits", `{"memoryMax":"2G"}`)
	e.apiTo(http.StatusBadRequest, http.MethodPut, "/api/v1/kinds/notes/limits", `{"tasksMax":"-1"}`)
	e.apiTo(http.StatusBadRequest, http.MethodPut, "/api/v1/kinds/notes/limits", `{"cpu":"2"}`)
	e.apiTo(http.StatusNotFound, http.MethodPut, "/api/v1/kinds/nope/limits", `{}`)
	bare.apiTo(http.StatusConflict, http.MethodPut, "/api/v1/kinds/notes/limits", `{"tasksMax":"1"}`)

	if audit := e.get("/api/v1/audit?action=kind.limits", http.StatusOK); strings.Count(audit, `"refused"`) != 2 {
		t.Errorf("the refusals of a known kind are not in the audit: %s", audit)
	}
	if page := bare.get("/local/kinds", http.StatusOK); strings.Contains(page, "Unit limits") {
		t.Error("a gateway without the runner shows the limits form")
	}
}
