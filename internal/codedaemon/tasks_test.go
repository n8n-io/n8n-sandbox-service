package codedaemon

import (
	"errors"
	"os"
	"testing"
)

func TestTaskEndAfterPartialDirectorySetup(t *testing.T) {
	registry := newTaskRegistry()
	task, err := registry.reserve(taskSpec{TaskID: "partial"})
	if err != nil {
		t.Fatal(err)
	}
	lanes := make(chan struct{}, 2)
	lanes <- struct{}{}
	task.holdLane(lanes)
	dir := t.TempDir() // No output directory.
	if err := task.attachDir(dir); !errors.Is(err, errOpenOutputDir) {
		t.Fatalf("attachDir = %v", err)
	}
	task.end()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("task directory after cleanup: %v", err)
	}
	lanes <- struct{}{} // Another task took a lane.
	task.end()
	if len(lanes) != 1 {
		t.Fatalf("occupied lanes after repeated cleanup = %d", len(lanes))
	}
}

func TestTaskRequestDelete(t *testing.T) {
	for name, tc := range map[string]struct {
		advance            func(*admittedTask)
		want               deleteDecision
		wantDeleteRecorded bool
	}{
		"reserved":   {func(*admittedTask) {}, deleteNotFound, false},
		"running":    {func(task *admittedTask) { task.dispatched() }, deleteDeferred, true},
		"publishing": {func(task *admittedTask) { task.dispatched(); task.beginPublication() }, deleteAfterPublication, false},
		"ended":      {func(task *admittedTask) { task.dispatched(); task.beginPublication(); task.end() }, deleteAfterPublication, false},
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
	retry, err := registry.reserve(taskSpec{TaskID: "retry"})
	if err != nil {
		t.Fatalf("undispatched ID not freed: %v", err)
	}
	undispatched.end()
	if registry.tasksByID["retry"] != retry {
		t.Fatal("repeated cleanup removed the new reservation")
	}

	dispatched, err := registry.reserve(taskSpec{TaskID: "used"})
	if err != nil {
		t.Fatal(err)
	}
	dispatched.dispatched()
	dispatched.end()
	dispatched.end()
	if registry.tasksByID["used"] != nil {
		t.Fatal("registry kept the completed task")
	}
	if _, err := registry.reserve(taskSpec{TaskID: "used"}); !errors.Is(err, errDuplicateTask) {
		t.Fatalf("dispatched ID reused: %v", err)
	}
	select {
	case <-dispatched.ended:
	default:
		t.Fatal("ended not closed")
	}
}
