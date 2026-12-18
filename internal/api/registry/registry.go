// Package registry tracks registered runners (in memory or in Postgres) and
// picks a runner for new sandboxes.
package registry

import (
	"errors"
	"time"
)

// ErrNoRunners is returned when no runners are registered or eligible for placement.
var ErrNoRunners = errors.New("no sandbox runners are registered or available")

// cordonOwnerSettle: a heartbeat that says uncordoned clears the cordon's
// owner, unless the owner was recorded this recently. Such a heartbeat may
// have left the runner before the cordon reached it.
const cordonOwnerSettle = 30 * time.Second

// Runner describes a registered sandbox runner.
type Runner struct {
	ID              string
	HTTPBaseURL     string // Endpoints proxied to the sandbox
	ControlGRPCAddr string // Sandbox lifecycle methods
	Healthy         bool
	// Cordoned is set by an operator on the runner: it takes no new sandboxes,
	// and the API deletes its stopped ones instead of waking them.
	Cordoned bool
	// CordonedBy is who cordoned the runner through the API, and CordonedAt
	// when that was recorded. The API records them before it asks the runner,
	// so they can be set while Cordoned is still false. Empty when unknown,
	// such as for a cordon set on the runner directly.
	CordonedBy      string
	CordonedAt      time.Time
	CapacityTotal   int32
	CapacityUsed    int32
	CapacityStopped int32
	LastSeen        time.Time
}

// CordonClaimant is who claims or releases a runner's cordon.
type CordonClaimant struct {
	Name        string
	MayTakeOver bool
}

// RunnerRegistry tracks runners and supports load-aware placement.
type RunnerRegistry interface {
	// Upsert records a heartbeat. It never sets the cordon's owner, and
	// clears it when the heartbeat says uncordoned (see cordonOwnerSettle).
	Upsert(id, httpBaseURL, controlGRPCAddr string, healthy, cordoned bool, capTotal, capUsed, capStopped int32)
	// ClaimCordon records the claimant as who cordons the runner. With
	// MayTakeOver it replaces any owner. Without, it records only when the
	// claimant already holds the cordon, or when the runner has neither a
	// cordon nor an owner. It reports whether it recorded the claimant.
	// CordonedAt stays when the claimant already held the cordon.
	ClaimCordon(id string, claimant CordonClaimant) (bool, error)
	// ReleaseCordon forgets who cordoned the runner. Without MayTakeOver it
	// keeps an owner other than the claimant, and reports false. It reports
	// true for an unknown runner.
	ReleaseCordon(id string, claimant CordonClaimant) (bool, error)
	Remove(id string)
	Get(id string) (*Runner, bool)
	GoneLongEnough(runnerID string, buffer time.Duration, now time.Time) bool
	Len() int
	// List returns every registered runner, stale ones included, ordered by ID.
	List() ([]Runner, error)
	// PickLowestUsed returns the eligible runner with the lowest capacity_used,
	// skipping the runners in exclude. Unhealthy, cordoned, full and stale
	// runners are not eligible.
	PickLowestUsed(exclude ...string) (*Runner, error)
}
