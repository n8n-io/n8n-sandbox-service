package registry

import (
	"testing"
	"time"
)

func TestMemoryListReturnsCopiesOrderedByID(t *testing.T) {
	reg := NewMemory(45 * time.Second)
	reg.Upsert("r-b", "http://127.0.0.1:8081", "127.0.0.1:9092", false, true, 10, 4, 1)
	reg.Upsert("r-a", "http://127.0.0.1:8080", "127.0.0.1:9091", true, false, 8, 2, 0)

	runners, err := reg.List()
	if err != nil {
		t.Fatalf("List() failed: %v", err)
	}
	if len(runners) != 2 || runners[0].ID != "r-a" || runners[1].ID != "r-b" {
		t.Fatalf("List() = %+v, want r-a then r-b", runners)
	}
	if runner := runners[1]; runner.Healthy || !runner.Cordoned || runner.CapacityTotal != 10 || runner.CapacityUsed != 4 || runner.CapacityStopped != 1 {
		t.Fatalf("List() r-b = %+v, want unhealthy, cordoned, 10/4/1", runner)
	}
	if runners[0].Cordoned {
		t.Fatalf("List() r-a = %+v, want not cordoned", runners[0])
	}

	runners[0].CapacityUsed = 99
	if run, _ := reg.Get("r-a"); run.CapacityUsed != 2 {
		t.Fatalf("mutating List() result changed the registry: CapacityUsed = %d", run.CapacityUsed)
	}
}
