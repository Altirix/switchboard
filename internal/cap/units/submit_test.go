package units

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Altirix/switchboard/internal/gateway"
	"github.com/Altirix/switchboard/internal/units"
)

func TestSubmit(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, b := e.open(), e.open()
	e.refused(a, "unit_submit", `{}`, "unit is empty")
	e.refused(a, "unit_submit", `{"unit":"board:none"}`, "not a unit of this project")
	e.refused(a, "unit_submit", `{"unit":"board:main"}`, "does not hold board:main")
	e.mcp.OK("app", a, "write", `{"path":"boards/main/FAIL","content":"x"}`)
	e.refused(a, "unit_submit", `{"unit":"board:main"}`, "check failed: 2 errors in board:main")
	if err := os.Remove(filepath.Join(e.workdir(a), "boards", "main", "FAIL")); err != nil {
		t.Fatal(err)
	}
	// Another capability's check runs first.
	var stale atomic.Bool
	stale.Store(true)
	e.cap.m.AddSubmitCheck("eda", "shared", func(_ context.Context, _ *gateway.Session, u units.Unit) error {
		if stale.Load() {
			return errors.New(u.ID + " is stale")
		}
		return nil
	})
	e.refused(a, "unit_submit", `{"unit":"board:main"}`, "board:main is stale")
	stale.Store(false)
	e.mcp.OK("app", a, "write", `{"path":"boards/main/a.txt","content":"x"}`)
	out := e.mcp.OK("app", a, "unit_submit", `{"unit":"board:main"}`)
	if !strings.HasPrefix(out, "Saved ") || !strings.Contains(out, "board:main is ready for review on branch agent/") {
		t.Fatalf("submit = %s", out)
	}
	ready, ok := e.list(b)["board:main"]["ready"].(map[string]any)
	if !ok || !strings.HasPrefix(ready["branch"].(string), "agent/") || len(ready["commit"].(string)) != 40 {
		t.Fatalf("list = %v", e.list(b)["board:main"])
	}
	// A submit with nothing new keeps the commit.
	if out := e.mcp.OK("app", a, "unit_submit", `{"unit":"board:main"}`); !strings.HasPrefix(out, "Nothing to save. board:main is ready") {
		t.Errorf("second submit = %s", out)
	}
	// New work clears the mark, with a notice.
	e.mcp.OK("app", a, "write", `{"path":"boards/main/b.txt","content":"y"}`)
	if texts, _ := e.mcp.CallAll("app", a, "workspace_save", `{"message":"more"}`); !strings.Contains(strings.Join(texts, "\n"), "no longer ready for review") {
		t.Errorf("notice = %v", texts)
	}
	if _, ok := e.list(b)["board:main"]["ready"]; ok {
		t.Error("a save kept the ready mark")
	}
	e.mcp.OK("app", a, "unit_submit", `{"unit":"board:main"}`)
	list, err := e.cap.m.ReadyUnits(t.Context(), "app")
	if err != nil || len(list) != 1 || list[0].Unit != "board:main" {
		t.Fatalf("ready = %+v, %v", list, err)
	}
	if had, err := e.cap.m.ClearReady(t.Context(), "app", "board:main"); !had || err != nil {
		t.Errorf("clear = %v, %v", had, err)
	}
	if had, _ := e.cap.m.ClearReady(t.Context(), "app", "board:main"); had {
		t.Error("cleared twice")
	}
}

func TestSubmitWithoutSavedWork(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	e.mcp.OK("app", a, "claim_unit", `{"unit":"board:io"}`)
	e.refused(a, "unit_submit", `{"unit":"board:io"}`, "has saved no work")
}

func TestASubmitWhoseClaimIsBrokenDuringTheChecksIsNotReady(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	e.mcp.OK("app", a, "write", `{"path":"boards/main/a.txt","content":"x"}`)
	e.cap.m.AddSubmitCheck("eda", "shared", func(ctx context.Context, s *gateway.Session, u units.Unit) error {
		_, err := e.cap.m.Break(ctx, "app", u.ID, s.ID())
		return err
	})

	e.refused(a, "unit_submit", `{"unit":"board:main"}`, "this session no longer holds it")

	if list, err := e.cap.m.ReadyUnits(t.Context(), "app"); err != nil || len(list) != 0 {
		t.Errorf("ready = %+v, %v", list, err)
	}
}

func TestASubmitWhoseUnitAnotherSessionTakesDuringTheChecksIsNotReady(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a, b := e.open(), e.open()
	e.mcp.OK("app", a, "write", `{"path":"boards/main/a.txt","content":"x"}`)
	checking, taken := make(chan struct{}), make(chan struct{})
	e.cap.m.AddSubmitCheck("eda", "shared", func(context.Context, *gateway.Session, units.Unit) error {
		close(checking)
		<-taken
		return nil
	})
	var breakErr error
	var claimFailed bool
	go func() {
		defer close(taken)
		<-checking
		if _, breakErr = e.cap.m.Break(t.Context(), "app", "board:main", a); breakErr == nil {
			_, claimFailed = e.mcp.Call("app", b, "claim_unit", `{"unit":"board:main"}`)
		}
	}()

	e.refused(a, "unit_submit", `{"unit":"board:main"}`, "this session no longer holds it")

	if breakErr != nil || claimFailed {
		t.Fatalf("break %v, claim failed %v", breakErr, claimFailed)
	}
	if list, err := e.cap.m.ReadyUnits(t.Context(), "app"); err != nil || len(list) != 0 {
		t.Errorf("ready = %+v, %v", list, err)
	}
}

func TestExpand(t *testing.T) {
	t.Parallel()
	u := units.Unit{ID: `a"b`, Paths: []string{"x/"}}
	got := string(expand(json.RawMessage(`{"u":"{unit}","p":"{path}"}`), u))
	if got != `{"u":"a\"b","p":"x/"}` {
		t.Errorf("expand = %s", got)
	}
	if got := string(expand(nil, units.Unit{ID: "a"})); got != `{}` {
		t.Errorf("empty = %s", got)
	}
	if got := string(expand(json.RawMessage(`{"p":"{path}"}`), units.Unit{ID: "a"})); got != `{"p":""}` {
		t.Errorf("no path = %s", got)
	}
}
