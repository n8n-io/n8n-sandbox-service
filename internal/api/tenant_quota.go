// Enforce max_sandboxes of a tenant before a create reaches a runner. Also
// count the creates on this pod that are not saved yet.

package api

import (
	"errors"
	"sync"

	"github.com/n8n-io/sandbox-service/internal/api/store"
	"github.com/n8n-io/sandbox-service/internal/sandboxkind"
)

// countTenantSandboxes counts a tenant's sandboxes of every kind, which share
// max_sandboxes.
func countTenantSandboxes(sandboxStore store.SandboxStore) func(tenantID string) (int64, error) {
	return func(tenantID string) (int64, error) {
		if tenantID == "" {
			return 0, errors.New("api: count sandboxes without a tenant")
		}
		return sandboxStore.Count(store.SandboxFilter{Kinds: sandboxkind.All(), TenantID: tenantID})
	}
}

// tenantQuota checks max_sandboxes before a create reaches a runner. Besides a
// tenant's saved sandboxes it counts the creates on this API pod that passed
// the check and are not saved yet, so a burst on one pod cannot pass the check
// together. Creates on other pods count once they are saved; until then only
// the store's check when saving stops them.
type tenantQuota struct {
	count func(tenantID string) (int64, error)

	mu      sync.Mutex
	tenants map[string]*tenantCreates
}

// tenantCreates is one tenant's creates on this pod, guarded by tenantQuota.mu.
type tenantCreates struct {
	inProgress int
	saved      int64 // creates saved so far; only differences are used
	reading    int   // reserves reading the saved count
}

// newTenantQuota returns a tenantQuota that reads a tenant's saved sandboxes
// with count.
func newTenantQuota(count func(tenantID string) (int64, error)) *tenantQuota {
	return &tenantQuota{count: count, tenants: make(map[string]*tenantCreates)}
}

// reserve takes a slot for one create when the tenant's saved sandboxes plus
// its creates in progress on this pod are below limit. A limit of 0 or less is
// unlimited and counts nothing. ok is false when the quota is full.
//
// Call release(true) right after the sandbox is saved, so it is not counted
// both as saved and in progress for long, or when it may have been saved.
// Call release(false) once a failed create is gone from its runner. Calls
// after the first do nothing.
func (q *tenantQuota) reserve(tenantID string, limit int) (release func(saved bool), ok bool, err error) {
	if limit <= 0 {
		return func(bool) {}, true, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	createsEntry := q.tenants[tenantID]
	if createsEntry == nil {
		createsEntry = &tenantCreates{}
		q.tenants[tenantID] = createsEntry
	}
	createsEntry.reading++
	defer func() {
		createsEntry.reading--
		q.forgetIfIdle(tenantID, createsEntry)
	}()

	const maxReads = 3
	for read := 1; ; read++ {
		savedBefore := createsEntry.saved
		storedCount, err := q.countUnlocked(tenantID)
		if err != nil {
			return nil, false, err
		}
		// A create saved during the read is no longer in inProgress, and may
		// not be in storedCount if it was saved after the read started: count it too.
		savedDuring := createsEntry.saved - savedBefore
		if storedCount+int64(createsEntry.inProgress)+savedDuring < int64(limit) {
			createsEntry.inProgress++
			var once sync.Once
			return func(saved bool) {
				once.Do(func() {
					q.mu.Lock()
					defer q.mu.Unlock()
					createsEntry.inProgress--
					if saved {
						createsEntry.saved++
					}
					q.forgetIfIdle(tenantID, createsEntry)
				})
			}, true, nil
		}
		// Those creates may be in storedCount as well, and refuse a create below the
		// limit. A new read sees them, unless creates keep being saved during
		// every read.
		if savedDuring == 0 || read == maxReads {
			return nil, false, nil
		}
	}
}

// countUnlocked reads the tenant's saved count with q.mu released, so a slow
// read holds up no other create. Call with q.mu held.
func (q *tenantQuota) countUnlocked(tenantID string) (int64, error) {
	q.mu.Unlock()
	defer q.mu.Lock()
	return q.count(tenantID)
}

// forgetIfIdle drops createsEntry once no create is in progress and no reserve is reading,
// so saved never restarts under a reading reserve. Call with q.mu held.
func (q *tenantQuota) forgetIfIdle(tenantID string, createsEntry *tenantCreates) {
	if createsEntry.inProgress == 0 && createsEntry.reading == 0 {
		delete(q.tenants, tenantID)
	}
}
