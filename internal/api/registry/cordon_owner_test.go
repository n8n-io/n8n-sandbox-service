package registry

import (
	"testing"
	"time"
)

func TestMemoryRegistryCordonOwner(t *testing.T) {
	reg := NewMemory(45 * time.Second)
	testCordonOwner(t, reg, "r-", func(id string, by time.Duration) {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		aged := *reg.runners[id]
		aged.CordonedAt = aged.CordonedAt.Add(-by)
		reg.runners[id] = &aged
	})
}

// testCordonOwner checks the cordon owner rules on reg. age moves the time the
// owner was recorded back by the given duration.
func testCordonOwner(t *testing.T, reg RunnerRegistry, idPrefix string, age func(id string, by time.Duration)) {
	t.Helper()
	id := idPrefix + "cordon-owner"
	heartbeat := func(cordoned bool) {
		t.Helper()
		reg.Upsert(id, "http://127.0.0.1:8080", "127.0.0.1:9091", true, cordoned, 10, 0, 0)
	}
	claim := func(owner string, takeOver, want bool) {
		t.Helper()
		claimed, err := reg.ClaimCordon(id, CordonClaimant{Name: owner, MayTakeOver: takeOver})
		if err != nil || claimed != want {
			t.Fatalf("ClaimCordon(%s, takeOver=%v) = %v, %v; want %v", owner, takeOver, claimed, err, want)
		}
	}
	owner := func() (string, time.Time) {
		t.Helper()
		run, ok := reg.Get(id)
		if !ok {
			t.Fatalf("Get(%s) found nothing", id)
		}
		return run.CordonedBy, run.CordonedAt
	}
	wantOwner := func(step, want string) time.Time {
		t.Helper()
		got, at := owner()
		if got != want {
			t.Fatalf("%s: owner = %q, want %q", step, got, want)
		}
		if want == "" && !at.IsZero() {
			t.Fatalf("%s: owner time = %v, want none", step, at)
		}
		if want != "" && time.Since(at) > time.Minute+10*time.Second {
			t.Fatalf("%s: owner time = %v, want about now", step, at)
		}
		return at
	}

	heartbeat(false)
	claim("scaler", false, true)
	since := wantOwner("scaler claim", "scaler")

	heartbeat(false)
	wantOwner("uncordoned heartbeat sent before the cordon", "scaler")
	heartbeat(true)
	wantOwner("cordoned heartbeat", "scaler")

	age(id, time.Minute)
	claim("scaler", false, true)
	if _, at := owner(); !at.Equal(since.Add(-time.Minute)) {
		t.Fatalf("a repeated claim moved the owner time from %v to %v", since.Add(-time.Minute), at)
	}

	claim("admin", false, false)
	wantOwner("refused claim", "scaler")
	claim("admin", true, true)
	if at := wantOwner("takeover", "admin"); time.Since(at) > 10*time.Second {
		t.Fatalf("takeover kept the old owner time %v", at)
	}
	claim("scaler", false, false)
	wantOwner("scaler claim on an admin cordon", "admin")

	release := func(owner string, takeOver, want bool) {
		t.Helper()
		released, err := reg.ReleaseCordon(id, CordonClaimant{Name: owner, MayTakeOver: takeOver})
		if err != nil || released != want {
			t.Fatalf("ReleaseCordon(%s, takeOver=%v) = %v, %v; want %v", owner, takeOver, released, err, want)
		}
	}
	release("scaler", false, false)
	wantOwner("scaler release of an admin cordon", "admin")
	release("scaler", true, true)
	wantOwner("release", "")
	release("scaler", false, true)
	claim("scaler", false, false)
	wantOwner("scaler claim on a cordon with no owner", "")
	heartbeat(false)
	claim("scaler", false, true)

	age(id, time.Minute)
	heartbeat(true)
	wantOwner("old owner, cordoned heartbeat", "scaler")
	heartbeat(false)
	wantOwner("old owner, uncordoned heartbeat", "")

	if claimed, err := reg.ClaimCordon(idPrefix+"unknown", CordonClaimant{Name: "admin", MayTakeOver: true}); err != nil || claimed {
		t.Fatalf("ClaimCordon(unknown runner) = %v, %v; want false, nil", claimed, err)
	}
	if released, err := reg.ReleaseCordon(idPrefix+"unknown", CordonClaimant{Name: "scaler"}); err != nil || !released {
		t.Fatalf("ReleaseCordon(unknown runner) = %v, %v; want true, nil", released, err)
	}
}
