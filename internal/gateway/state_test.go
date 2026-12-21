package gateway

import "testing"

func TestASessionLeavesFromTheStartOfItsEndPath(t *testing.T) {
	t.Parallel()
	for st, want := range map[State]bool{
		StateNew: false, StateBound: false, StateBroken: false, StateEnding: true, StateParked: true, StateEnded: true,
	} {
		if got := st.leaving(); got != want {
			t.Errorf("%s leaving = %v, want %v", st, got, want)
		}
	}
}
