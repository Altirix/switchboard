package shared

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

// seedChanges puts open and accepted change requests to iface:b in the project's state.
func (e *env) seedChanges(open, accepted int) {
	e.mcp.T.Helper()
	err := e.cap.store.with(e.mcp.T.Context(), "app", func(st *State) (bool, error) {
		for i := range open + accepted {
			status := StatusOpen
			if i >= open {
				status = StatusAccepted
			}
			st.Changes = append(st.Changes, Change{ID: "c" + strconv.Itoa(st.Next), Target: "iface:b", Text: "seed", Status: status})
			st.Next++
		}
		return true, nil
	})
	if err != nil {
		e.mcp.T.Fatal(err)
	}
}

func TestRequestTextAndPatchLimits(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.open()
	// é is two bytes: the text limit counts characters, not bytes.
	atText, pastText := strings.Repeat("é", maxText), strings.Repeat("é", maxText+1)
	atPatch := strings.Repeat("p", maxPatch)

	e.mcp.OK("app", sid, "request_change", `{"target":"iface:b","text":"`+atText+`"}`)
	e.mcp.OK("app", sid, "request_change", `{"target":"iface:b","text":"x","patch":"`+atPatch+`"}`)
	e.refused(sid, "request_change", `{"target":"iface:b","text":"`+pastText+`"}`, "text must have")
}

func TestResolveNoteLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner, worker := e.open(), e.open()
	e.mcp.OK("app", owner, "write", `{"path":"interfaces/b.yaml","content":"b\n"}`)
	e.mcp.OK("app", worker, "request_change", `{"target":"iface:b","text":"x"}`)
	e.mcp.OK("app", worker, "request_change", `{"target":"iface:b","text":"y"}`)

	e.refused(owner, "resolve_change", `{"id":"c1","status":"accepted","note":"`+strings.Repeat("é", maxText+1)+`"}`, "note must have")
	e.mcp.OK("app", owner, "resolve_change", `{"id":"c2","status":"accepted","note":"`+strings.Repeat("é", maxText)+`"}`)
}

func TestOpenRequestLimitCountsOnlyOpenRequests(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.open()
	e.seedChanges(maxOpen-1, 3)

	e.mcp.OK("app", sid, "request_change", `{"target":"iface:b","text":"the last one that fits"}`)
	e.refused(sid, "request_change", `{"target":"iface:b","text":"one too many"}`, "open change requests, the most it may")
}

func TestListChangesShowsTheNewestUpToTheLimit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	sid := e.open()
	e.seedChanges(maxListed+5, 0)

	var listed changeList
	if err := json.Unmarshal([]byte(e.mcp.OK("app", sid, "list_changes", `{}`)), &listed); err != nil {
		t.Fatal(err)
	}

	newest := "c" + strconv.Itoa(maxListed+5)
	if len(listed.Changes) != maxListed || listed.Changes[0].ID != newest {
		t.Errorf("list_changes gave %d changes, first %+v; want %d, first %s", len(listed.Changes), listed.Changes[0], maxListed, newest)
	}
}

func TestOneSessionCannotTakeEveryOpenPlace(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first, second := e.open(), e.open()
	for range maxOpenOf {
		e.mcp.OK("app", first, "request_change", `{"target":"iface:b","text":"x"}`)
	}

	e.refused(first, "request_change", `{"target":"iface:b","text":"one too many"}`, "this session has 50 open change requests")
	e.mcp.OK("app", second, "request_change", `{"target":"iface:b","text":"x"}`)
}

func TestAProjectKeepsTheLastResolvedRequestsAndEveryOpenOne(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	st := State{Changes: []Change{{ID: "open", Status: StatusOpen}, {ID: "late", Status: StatusRejected, Resolved: at.Add(time.Hour)}}}
	for i := range maxResolved + 1 {
		st.Changes = append(st.Changes, Change{ID: strconv.Itoa(i), Status: StatusAccepted, Resolved: at.Add(time.Duration(i) * time.Second)})
	}

	st.dropOldResolved()
	st.dropOldResolved()

	// 0 and 1 are the oldest ones. "late" came first, but was resolved last.
	if n := len(st.Changes); n != maxResolved+1 || st.Changes[0].ID != "open" || st.Changes[1].ID != "late" || st.Changes[2].ID != "2" {
		t.Errorf("kept %d requests, first %+v", n, st.Changes[:3])
	}
}

func TestAResolveDropsTheOldestResolvedRequest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	owner, worker := e.open(), e.open()
	e.mcp.OK("app", owner, "write", `{"path":"interfaces/b.yaml","content":"b\n"}`)
	e.seedChanges(0, maxResolved)
	e.mcp.OK("app", worker, "request_change", `{"target":"iface:b","text":"x"}`)

	e.mcp.OK("app", owner, "resolve_change", `{"id":"c`+strconv.Itoa(maxResolved+1)+`","status":"accepted"}`)

	e.refused(owner, "resolve_change", `{"id":"c1","status":"accepted"}`, "there is no change c1")
}
