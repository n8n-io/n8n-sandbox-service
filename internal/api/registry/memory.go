// Keep the runner registry in the memory of one API process, for a single API
// pod with SQLite.

package registry

import (
	"slices"
	"strings"
	"sync"
	"time"
)

// MemoryRegistry tracks runners in-process (single API pod / SQLite mode).
type MemoryRegistry struct {
	mu             sync.Mutex
	runners        map[string]*Runner
	order          []string
	rrCounter      uint64
	heartbeatGrace time.Duration
	removedAt      map[string]time.Time
}

// NewMemory returns an empty in-memory registry.
func NewMemory(heartbeatGrace time.Duration) *MemoryRegistry {
	if heartbeatGrace <= 0 {
		heartbeatGrace = 45 * time.Second
	}
	return &MemoryRegistry{
		runners:        make(map[string]*Runner),
		heartbeatGrace: heartbeatGrace,
		removedAt:      make(map[string]time.Time),
	}
}

// New returns an empty in-memory registry. Alias for NewMemory.
func New(heartbeatGrace time.Duration) *MemoryRegistry {
	return NewMemory(heartbeatGrace)
}

func (r *MemoryRegistry) Upsert(id, httpBaseURL, controlGRPCAddr string, healthy, cordoned bool, capTotal, capUsed, capStopped int32) { //nolint:revive // cordoned is the state the runner reports, stored as it is.
	if id == "" || httpBaseURL == "" {
		return
	}
	httpBaseURL = strings.TrimRight(httpBaseURL, "/")
	controlGRPCAddr = strings.TrimSpace(controlGRPCAddr)

	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	var cordonedBy string
	var cordonedAt time.Time
	if prev, exists := r.runners[id]; !exists {
		r.order = append(r.order, id)
	} else if cordoned || now.Sub(prev.CordonedAt) < cordonOwnerSettle {
		cordonedBy, cordonedAt = prev.CordonedBy, prev.CordonedAt
	}

	r.runners[id] = &Runner{
		ID:              id,
		HTTPBaseURL:     httpBaseURL,
		ControlGRPCAddr: controlGRPCAddr,
		Healthy:         healthy,
		Cordoned:        cordoned,
		CordonedBy:      cordonedBy,
		CordonedAt:      cordonedAt,
		CapacityTotal:   capTotal,
		CapacityUsed:    capUsed,
		CapacityStopped: capStopped,
		LastSeen:        now,
	}
	delete(r.removedAt, id)
}

func (r *MemoryRegistry) ClaimCordon(id string, claimant CordonClaimant) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runners[id]
	if !ok {
		return false, nil
	}
	held := run.CordonedBy == claimant.Name
	if !claimant.MayTakeOver && !held && (run.CordonedBy != "" || run.Cordoned) {
		return false, nil
	}
	// A copy: Get hands out the stored pointer, which callers read unlocked.
	claimed := *run
	claimed.CordonedBy = claimant.Name
	if !held || claimed.CordonedAt.IsZero() {
		claimed.CordonedAt = time.Now()
	}
	r.runners[id] = &claimed
	return true, nil
}

func (r *MemoryRegistry) ReleaseCordon(id string, claimant CordonClaimant) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runners[id]
	if !ok {
		return true, nil
	}
	if !claimant.MayTakeOver && run.CordonedBy != "" && run.CordonedBy != claimant.Name {
		return false, nil
	}
	released := *run
	released.CordonedBy, released.CordonedAt = "", time.Time{}
	r.runners[id] = &released
	return true, nil
}

func (r *MemoryRegistry) Remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == "" {
		return
	}
	delete(r.runners, id)
	r.removedAt[id] = time.Now()
	out := r.order[:0]
	for _, runnerID := range r.order {
		if runnerID != id {
			out = append(out, runnerID)
		}
	}
	r.order = out
}

func (r *MemoryRegistry) Get(id string) (*Runner, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, ok := r.runners[id]
	if !ok {
		return nil, false
	}
	return run, true
}

func (r *MemoryRegistry) GoneLongEnough(runnerID string, buffer time.Duration, now time.Time) bool {
	if runnerID == "" || buffer <= 0 {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.runners[runnerID]; ok {
		return false
	}
	goneAt, ok := r.removedAt[runnerID]
	if !ok {
		return false
	}
	return !now.Before(goneAt.Add(buffer))
}

func (r *MemoryRegistry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runners)
}

func (r *MemoryRegistry) List() ([]Runner, error) {
	r.mu.Lock()
	out := make([]Runner, 0, len(r.runners))
	for _, run := range r.runners {
		out = append(out, *run)
	}
	r.mu.Unlock()
	slices.SortFunc(out, func(first, second Runner) int { return strings.Compare(first.ID, second.ID) })
	return out, nil
}

func (r *MemoryRegistry) eligibleLocked(now time.Time) []*Runner {
	var eligible []*Runner
	for _, id := range r.order {
		run, ok := r.runners[id]
		if !ok {
			continue
		}
		if now.Sub(run.LastSeen) > r.heartbeatGrace {
			continue
		}
		if !run.Healthy || run.Cordoned {
			continue
		}
		if run.CapacityTotal > 0 && run.CapacityUsed >= run.CapacityTotal {
			continue
		}
		eligible = append(eligible, run)
	}
	return eligible
}

func (r *MemoryRegistry) PickLowestUsed(exclude ...string) (*Runner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var best *Runner
	for _, run := range r.eligibleLocked(time.Now()) {
		if slices.Contains(exclude, run.ID) {
			continue
		}
		if best == nil || run.CapacityUsed < best.CapacityUsed ||
			(run.CapacityUsed == best.CapacityUsed && run.ID < best.ID) {
			best = run
		}
	}
	if best == nil {
		return nil, ErrNoRunners
	}
	return best, nil
}

// PickRoundRobin returns the next eligible runner in registration order.
func (r *MemoryRegistry) PickRoundRobin() (*Runner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	eligible := r.eligibleLocked(now)
	if len(eligible) == 0 {
		return nil, ErrNoRunners
	}

	idx := int(r.rrCounter % uint64(len(eligible))) //nolint:gosec // The remainder is below len(eligible), so it fits in int.
	r.rrCounter++
	return eligible[idx], nil
}
