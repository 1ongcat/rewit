package telemetry

import "testing"

func TestFootprintInterval(t *testing.T) {
	scope, err := BeginFootprintInterval()
	if err != nil {
		t.Fatalf("BeginFootprintInterval: %v", err)
	}
	// Allocate a modest buffer so the interval has live work.
	buf := make([]byte, 512*1024)
	for i := range buf {
		buf[i] = byte(i)
	}
	sample, err := scope.End()
	if err != nil {
		t.Fatalf("FootprintScope.End: %v", err)
	}
	if sample.StartPhysFootprint == 0 || sample.EndPhysFootprint == 0 {
		t.Fatalf("expected non-zero phys_footprint values, got %+v", sample)
	}
	if sample.LifetimeMaxPhysFootprint < sample.EndPhysFootprint {
		t.Fatalf("unexpected lifetime max < end: %+v", sample)
	}
}
