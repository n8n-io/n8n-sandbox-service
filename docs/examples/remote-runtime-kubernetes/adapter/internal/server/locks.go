// A lock for each sandbox name, so that a delete and the step of a create that
// makes the objects do not run at the same time.

package server

import "sync"

type idLocks struct {
	mutex     sync.Mutex
	locksByID map[string]*idLock
}

// idLock counts its users, so that the map holds only the names in use.
type idLock struct {
	mutex sync.Mutex
	users int
}

// lock waits for the lock of id, and returns the function that releases it.
func (locks *idLocks) lock(id string) (unlock func()) {
	locks.mutex.Lock()
	if locks.locksByID == nil {
		locks.locksByID = map[string]*idLock{}
	}
	entry := locks.locksByID[id]
	if entry == nil {
		entry = &idLock{}
		locks.locksByID[id] = entry
	}
	entry.users++
	locks.mutex.Unlock()

	entry.mutex.Lock()
	return func() {
		entry.mutex.Unlock()
		locks.mutex.Lock()
		defer locks.mutex.Unlock()
		entry.users--
		if entry.users == 0 {
			delete(locks.locksByID, id)
		}
	}
}
