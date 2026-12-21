package units

import "testing"

// These tests hold what happens when two calls run at once, or when a step fails halfway.

func TestACallThatIsRefusedClaimsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()

	e.refused(a, "write", `{"path":["boards/main/a","boards/io/b"]}`, "hold more than 1 units, the most it may")

	if held, err := e.cap.m.Claims(t.Context(), "app"); err != nil || len(held) != 0 {
		t.Errorf("claims after a refused call = %+v, %v", held, err)
	}
}

func TestASessionThatEndedClaimsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	a := e.open()
	s, ok := e.srv.LiveSession("app", a)
	if !ok {
		t.Fatal("the session is not live")
	}
	e.mcp.End("app", a)

	// A claim_unit that ran while the session ended reaches the table after the session freed its units.
	_, err := e.cap.claim(t.Context(), s, []byte(`{"unit":"board:main"}`))

	if held, readErr := e.cap.m.Claims(t.Context(), "app"); err == nil || readErr != nil || len(held) != 0 {
		t.Errorf("claim = %v; claims that nobody frees = %+v, %v", err, held, readErr)
	}
}
