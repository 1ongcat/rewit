//go:build darwin

package telemetry

import (
	"os"

	"rewit/internal/xnu"
)

// FootprintSample captures per-step Apple Silicon memory footprint telemetry
// measured via XNU rusage_info_v6 (ri_phys_footprint) and RLIMIT_FOOTPRINT_INTERVAL.
type FootprintSample struct {
	StartPhysFootprint       uint64 `json:"start_phys_footprint_bytes"`
	EndPhysFootprint         uint64 `json:"end_phys_footprint_bytes"`
	IntervalMaxPhysFootprint uint64 `json:"interval_max_phys_footprint_bytes"`
	LifetimeMaxPhysFootprint uint64 `json:"lifetime_max_phys_footprint_bytes"`
	DeltaBytes               int64  `json:"delta_bytes"`
}

// FootprintScope tracks a single step or counterfactual try interval.
type FootprintScope struct {
	pid   int
	start xnu.ProcRusage
}

// BeginFootprintInterval resets the kernel's interval peak phys_footprint counter
// via proc_rlimit_control(RLIMIT_FOOTPRINT_INTERVAL, FOOTPRINT_INTERVAL_RESET)
// and snapshots the baseline phys_footprint for the current process.
func BeginFootprintInterval() (FootprintScope, error) {
	pid := os.Getpid()
	if err := xnu.ResetFootprintInterval(pid); err != nil {
		return FootprintScope{}, err
	}
	start, err := xnu.GetProcRusage(pid)
	if err != nil {
		return FootprintScope{}, err
	}
	return FootprintScope{pid: pid, start: start}, nil
}

// End reads rusage_info_v6 at the end of the interval and returns the
// attributed phys_footprint delta and interval peak.
func (s FootprintScope) End() (FootprintSample, error) {
	end, err := xnu.GetProcRusage(s.pid)
	if err != nil {
		return FootprintSample{}, err
	}
	return FootprintSample{
		StartPhysFootprint:       s.start.PhysFootprint,
		EndPhysFootprint:         end.PhysFootprint,
		IntervalMaxPhysFootprint: end.IntervalMaxPhysFootprint,
		LifetimeMaxPhysFootprint: end.LifetimeMaxPhysFootprint,
		DeltaBytes:               int64(end.PhysFootprint) - int64(s.start.PhysFootprint),
	}, nil
}
