package workspace

import "testing"

// The sessions that ask while a request runs share one queued request. It runs when the first one ends.
func TestFlightCoalescesRequests(t *testing.T) {
	t.Parallel()
	var f flight
	first, start := f.join(nil)
	if !start {
		t.Fatal("the first caller must start its request")
	}
	second, start2 := f.join(nil)
	third, start3 := f.join(nil)
	if start2 || start3 || second != third || second == first {
		t.Fatalf("join: %p %v, %p %v", second, start2, third, start3)
	}
	if next := f.finish(); next != second {
		t.Fatalf("finish gives %p, want the queued %p", next, second)
	}
	select {
	case <-first.done:
	default:
		t.Error("finish must close the first request")
	}
	if fourth, start4 := f.join(nil); start4 || fourth == second {
		t.Errorf("a caller during the second request must wait for a new one: %p %v", fourth, start4)
	}
	if next := f.finish(); next == nil {
		t.Fatal("the fourth caller's request must run next")
	}
	if next := f.finish(); next != nil {
		t.Errorf("nothing is queued, but finish gives %p", next)
	}
	if again, start5 := f.join(nil); !start5 || again == nil {
		t.Error("with nothing running, a caller starts its request")
	}
}
