package registry

import (
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

func TestMemoryRegistryPickWeightedByFreeSlots(t *testing.T) {
	testPickWeightedByFreeSlots(t, "r-", func(t *testing.T) (RunnerRegistry, func(id string)) {
		reg := NewMemory(45 * time.Second)
		return reg, func(id string) {
			reg.mu.Lock()
			defer reg.mu.Unlock()
			aged := *reg.runners[id]
			aged.LastSeen = aged.LastSeen.Add(-time.Hour)
			reg.runners[id] = &aged
		}
	})
}

// testPickWeightedByFreeSlots checks which runners a registry picks, and how
// often. open returns an empty registry, and a function that makes the last
// heartbeat of a runner too old.
func testPickWeightedByFreeSlots(t *testing.T, idPrefix string, open func(t *testing.T) (RunnerRegistry, func(id string))) {
	t.Helper()
	heartbeat := func(reg RunnerRegistry, runner Runner) {
		reg.Upsert(idPrefix+runner.ID, "http://127.0.0.1:8080", "127.0.0.1:9091", runner.Healthy, runner.Cordoned, runner.CapacityTotal, runner.CapacityUsed, 0)
	}

	type share struct {
		total, used int32
		want        float64 // Part of all picks.
	}
	for name, shares := range map[string][]share{
		"empty runners spread evenly": {
			{total: 1000, want: 0.25},
			{total: 1000, want: 0.25},
			{total: 1000, want: 0.25},
			{total: 1000, want: 0.25},
		},
		"picks follow free slots": {
			{total: 100, used: 90, want: 0.1},
			{total: 40, used: 10, want: 0.3},
			{total: 60, want: 0.6},
		},
		"unlimited runners spread evenly": {
			{want: 1.0 / 3},
			{used: 50, want: 1.0 / 3},
			{total: -1, want: 1.0 / 3},
		},
		"an unlimited runner counts as one free slot": {
			{used: 5, want: 0.1},
			{total: 10, used: 1, want: 0.9},
		},
	} {
		t.Run(name, func(t *testing.T) {
			reg, _ := open(t)
			for index, runner := range shares {
				heartbeat(reg, Runner{ID: string(rune('a' + index)), Healthy: true, CapacityTotal: runner.total, CapacityUsed: runner.used})
			}

			const picks = 2000
			var mutex sync.Mutex
			var group sync.WaitGroup
			picksByID := map[string]int{}
			for range picks {
				group.Go(func() {
					run, err := reg.PickWeightedByFreeSlots()
					if err != nil {
						t.Errorf("PickWeightedByFreeSlots() failed: %v", err)
						return
					}
					mutex.Lock()
					defer mutex.Unlock()
					picksByID[run.ID]++
				})
			}
			group.Wait()

			counted := 0
			for index, runner := range shares {
				id := idPrefix + string(rune('a'+index))
				got, mean := picksByID[id], picks*runner.want
				// Six standard deviations: chance alone does not get this far.
				if margin := 6 * math.Sqrt(mean*(1-runner.want)); math.Abs(float64(got)-mean) > margin {
					t.Errorf("%s got %d of %d picks, want %.0f ± %.0f", id, got, picks, mean, margin)
				}
				counted += got
			}
			if counted != picks {
				t.Errorf("picks by runner = %v, want %d picks of this test's runners", picksByID, picks)
			}
		})
	}

	t.Run("only eligible runners", func(t *testing.T) {
		reg, makeStale := open(t)
		for _, runner := range []Runner{
			{ID: "ok", Healthy: true, CapacityTotal: 10},
			{ID: "excluded", Healthy: true, CapacityTotal: 10},
			{ID: "cordoned", Healthy: true, Cordoned: true, CapacityTotal: 10},
			{ID: "unhealthy", CapacityTotal: 10},
			{ID: "full", Healthy: true, CapacityTotal: 10, CapacityUsed: 10},
			{ID: "stale", Healthy: true, CapacityTotal: 10},
		} {
			heartbeat(reg, runner)
		}
		makeStale(idPrefix + "stale")

		wantPick := func(want string, exclude ...string) {
			t.Helper()
			for index := range exclude {
				exclude[index] = idPrefix + exclude[index]
			}
			if run, err := reg.PickWeightedByFreeSlots(exclude...); err != nil || run.ID != idPrefix+want {
				t.Fatalf("PickWeightedByFreeSlots(%v) = %+v, %v; want %s", exclude, run, err, idPrefix+want)
			}
		}
		wantPick("ok", "excluded")
		if run, err := reg.PickWeightedByFreeSlots(idPrefix+"ok", idPrefix+"excluded"); !errors.Is(err, ErrNoRunners) {
			t.Fatalf("PickWeightedByFreeSlots with none left = %+v, %v; want ErrNoRunners", run, err)
		}

		heartbeat(reg, Runner{ID: "cordoned", Healthy: true, CapacityTotal: 10})
		wantPick("cordoned", "ok", "excluded")
	})
}
