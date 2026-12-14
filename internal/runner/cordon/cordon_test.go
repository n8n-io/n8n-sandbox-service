package cordon

import "testing"

func TestSetReportsChangesAndSignalsOnce(t *testing.T) {
	state := New()
	if state.Cordoned() {
		t.Fatal("new state is cordoned")
	}
	if state.Set(false) {
		t.Fatal("Set(false) on an uncordoned state reported a change")
	}
	select {
	case <-state.Changed():
		t.Fatal("Changed fired without a change")
	default:
	}

	if !state.Set(true) || !state.Cordoned() {
		t.Fatal("Set(true) did not cordon")
	}
	if state.Set(true) {
		t.Fatal("second Set(true) reported a change")
	}
	if !state.Set(false) || state.Cordoned() {
		t.Fatal("Set(false) did not uncordon")
	}

	// Two changes while nobody read leave one pending signal, not a blocked Set.
	select {
	case <-state.Changed():
	default:
		t.Fatal("Changed did not fire after a change")
	}
	select {
	case <-state.Changed():
		t.Fatal("Changed fired twice for changes made before one read")
	default:
	}
}
