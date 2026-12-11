package codedaemon

import (
	"errors"
	"testing"
)

func TestTaskRequestDelete(t *testing.T) {
	for name, tc := range map[string]struct {
		advance            func(*task)
		want               deleteDecision
		wantDeleteRecorded bool
	}{
		"reserved":   {func(*task) {}, deleteNotFound, false},
		"running":    {func(t *task) { t.dispatched() }, deleteDeferred, true},
		"publishing": {func(t *task) { t.dispatched(); t.beginPublication() }, deleteAfterPublication, false},
		"ended":      {func(t *task) { t.dispatched(); t.beginPublication(); t.end() }, deleteAfterPublication, false},
	} {
		t.Run(name, func(t *testing.T) {
			registry := newTaskRegistry()
			task, err := registry.reserve(taskSpec{TaskID: "id"})
			if err != nil {
				t.Fatal(err)
			}
			tc.advance(task)
			if got := task.requestDelete(); got != tc.want {
				t.Fatalf("requestDelete = %d, want %d", got, tc.want)
			}
			if got := task.outputDeletionRequested(); got != tc.wantDeleteRecorded {
				t.Fatalf("outputDeletionRequested = %v, want %v", got, tc.wantDeleteRecorded)
			}
		})
	}
}

func TestTaskEndFreesOnlyUndispatchedID(t *testing.T) {
	registry := newTaskRegistry()
	undispatched, err := registry.reserve(taskSpec{TaskID: "retry"})
	if err != nil {
		t.Fatal(err)
	}
	undispatched.end()
	if _, err := registry.reserve(taskSpec{TaskID: "retry"}); err != nil {
		t.Fatalf("undispatched ID not freed: %v", err)
	}

	dispatched, err := registry.reserve(taskSpec{TaskID: "used"})
	if err != nil {
		t.Fatal(err)
	}
	dispatched.dispatched()
	dispatched.end()
	dispatched.end() // a second call does nothing
	if _, err := registry.reserve(taskSpec{TaskID: "used"}); !errors.Is(err, errDuplicateTask) {
		t.Fatalf("dispatched ID reused: %v", err)
	}
	select {
	case <-dispatched.ended:
	default:
		t.Fatal("ended not closed")
	}
}
