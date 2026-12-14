package limits

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The cap has to hold under contention, not just in sequence: a check-then-add
// would let a burst of callers all pass the check.
func TestKeyedLimiterNeverAdmitsMoreThanCapConcurrently(t *testing.T) {
	const max = 5
	limiter := NewKeyedLimiter(max)
	var holders, peak atomic.Int64
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			if !limiter.TryAcquire("a") {
				return
			}
			holderCount := holders.Add(1)
			for {
				currentPeak := peak.Load()
				if holderCount <= currentPeak || peak.CompareAndSwap(currentPeak, holderCount) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			holders.Add(-1)
			limiter.Release("a")
		})
	}
	wg.Wait()
	if currentPeak := peak.Load(); currentPeak > max {
		t.Fatalf("peak holders = %d, want at most %d", currentPeak, max)
	}
	if len(limiter.counts) != 0 {
		t.Fatalf("counts after all released = %v, want empty", limiter.counts)
	}
}

func TestKeyedLimiterCapsEachKeySeparately(t *testing.T) {
	limiter := NewKeyedLimiter(1)
	if !limiter.TryAcquire("a") {
		t.Fatal("expected the first acquire for a to succeed")
	}
	if limiter.TryAcquire("a") {
		t.Fatal("expected the second acquire for a to be turned away")
	}
	if !limiter.TryAcquire("b") {
		t.Fatal("a full key must not affect another key")
	}
	limiter.Release("a")
	if !limiter.TryAcquire("a") {
		t.Fatal("expected a released slot for a to be available again")
	}
}

// Keys are sandbox and tenant IDs, which come and go; a limiter that kept every
// key it ever saw would grow for the life of the process.
func TestKeyedLimiterForgetsKeysWithNothingInProgress(t *testing.T) {
	limiter := NewKeyedLimiter(3)
	limiter.TryAcquire("a")
	limiter.TryAcquire("a")
	limiter.TryAcquire("b")
	limiter.Release("a")
	limiter.Release("b")
	if _, ok := limiter.counts["b"]; ok {
		t.Error("key b is still tracked with nothing in progress")
	}
	if got := limiter.counts["a"]; got != 1 {
		t.Errorf("counts[a] = %d, want 1", got)
	}
	limiter.Release("a")
	if len(limiter.counts) != 0 {
		t.Errorf("counts = %v, want empty", limiter.counts)
	}
}

func TestKeyedLimiterWithoutCapTracksNothing(t *testing.T) {
	limiter := NewKeyedLimiter(0)
	for range 10 {
		if !limiter.TryAcquire("a") {
			t.Fatal("turned away with no cap")
		}
	}
	limiter.Release("a")
	if len(limiter.counts) != 0 {
		t.Errorf("counts = %v, want empty with no cap", limiter.counts)
	}
}
