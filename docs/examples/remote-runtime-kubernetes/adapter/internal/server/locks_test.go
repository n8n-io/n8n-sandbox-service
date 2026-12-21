// Tests the lock of a sandbox name.

package server

import (
	"sync"
	"testing"
	"time"
)

func TestIDLockExcludesTheSameNameOnly(t *testing.T) {
	var locks idLocks
	unlockA := locks.lock("a")

	acquired := make(chan struct{})
	go func() {
		unlock := locks.lock("a")
		close(acquired)
		unlock()
	}()
	select {
	case <-acquired:
		t.Fatal("a second holder of the same name got the lock")
	case <-time.After(20 * time.Millisecond):
	}

	unlockB := locks.lock("b") // Another name does not wait.
	unlockB()

	unlockA()
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting holder did not get the lock")
	}

	// The map holds only the names in use.
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() { locks.lock("c")() })
	}
	group.Wait()
	locks.mutex.Lock()
	defer locks.mutex.Unlock()
	if len(locks.locksByID) != 0 {
		t.Errorf("locks = %v, want none left", locks.locksByID)
	}
}
