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

func TestTwoFirstCallersGetOneValue(t *testing.T) {
	t.Parallel()
	s := &Session{values: map[string]any{}}
	first := s.Value("k", func() any { return new(int) })

	if again := s.Value("k", func() any { return new(int) }); again != first {
		t.Error("the second caller got a value of its own, so what the first one keeps is lost")
	}
}
