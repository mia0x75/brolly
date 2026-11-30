package storage

import (
	"fmt"
	"testing"
)

func TestWindowDeltasMatch(t *testing.T) {
	day := func(dimension string, bucket int64, total uint64) MetricInput {
		return MetricInput{
			Dimension: dimension, Granularity: GranularityDay, BucketStart: bucket,
			Entity: "shared.test", Delta: rollupTestCounters(total),
		}
	}
	window := func(dimension string, total uint64) MetricInput {
		input := day(dimension, 0, total)
		input.Granularity = GranularityWindow7d

		return input
	}
	wrongCounter := window(DimensionDomain, 1)
	wrongCounter.Delta.Errors++
	wrongBucket := window(DimensionDomain, 1)
	wrongBucket.BucketStart = 1
	for _, tt := range []struct {
		name     string
		inputs   []MetricInput
		complete bool
		latest   int64
	}{
		{"empty", nil, true, 100},
		{"multiple_days", []MetricInput{day(DimensionDomain, 80, 1), day(DimensionDomain, 100, 2), window(DimensionDomain, 3)}, true, 100},
		{"same_entity_different_dimensions", []MetricInput{day(DimensionDomain, 100, 1), day(DimensionClient, 100, 2), window(DimensionDomain, 1), window(DimensionClient, 2)}, true, 100},
		{"missing_window", []MetricInput{day(DimensionDomain, 100, 1)}, false, 100},
		{"extra_window", []MetricInput{window(DimensionDomain, 1)}, false, 100},
		{"zero_window", []MetricInput{window(DimensionDomain, 0)}, true, 100},
		{"old_day", []MetricInput{day(DimensionDomain, 79, 1)}, true, 100},
		{"old_day_in_window", []MetricInput{day(DimensionDomain, 79, 1), window(DimensionDomain, 1)}, false, 100},
		{"future_day", []MetricInput{day(DimensionDomain, 101, 1)}, false, 101},
		{"zero_future_day", []MetricInput{day(DimensionDomain, 101, 0)}, true, 100},
		{"unranked_day", []MetricInput{day(DimensionGlobal, 101, 1)}, true, 100},
		{"unranked_window", []MetricInput{window(DimensionGlobal, 1)}, false, 100},
		{"counter_mismatch", []MetricInput{day(DimensionDomain, 100, 1), wrongCounter}, false, 100},
		{"nonzero_window_bucket", []MetricInput{day(DimensionDomain, 100, 1), wrongBucket}, false, 100},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inputs, _, err := mergeMetricInputs(tt.inputs)
			if err != nil {
				t.Fatal(err)
			}
			before := make(map[string]MetricInput, len(inputs))
			for id, input := range inputs {
				before[id] = *input
			}
			complete, latest := windowDeltasMatch(inputs, GranularityWindow7d,
				windowState{start: 80, end: 100, latest: 100})
			if complete != tt.complete || latest != tt.latest {
				t.Fatalf("got (%v, %d), want (%v, %d)", complete, latest, tt.complete, tt.latest)
			}
			for id, input := range inputs {
				if *input != before[id] {
					t.Fatalf("matching mutated metric %q", id)
				}
			}
		})
	}
}

func TestWindowDeltasMatchAllocations(t *testing.T) {
	inputs := windowDeltaTestInputs(t, 100)
	allocs := testing.AllocsPerRun(100, func() {
		complete, latest := windowDeltasMatch(inputs, GranularityWindow7d,
			windowState{start: 80, end: 100, latest: 100})
		if !complete || latest != 100 {
			t.Fatal("complete window did not match")
		}
	})
	if allocs > 10 {
		t.Fatalf("matching 100 entities allocated %.0f objects; want at most 10", allocs)
	}
}

func windowDeltaTestInputs(tb testing.TB, entities int) map[string]*MetricInput {
	tb.Helper()
	inputs := make([]MetricInput, 0, 3*entities)
	for entity := range entities {
		for _, bucket := range []int64{80, 100, 0} {
			input := MetricInput{
				Dimension: DimensionDomain, Granularity: GranularityDay, BucketStart: bucket,
				Entity: fmt.Sprintf("writer-%d.test", entity), Delta: rollupTestCounters(1),
			}
			if bucket == 0 {
				input.Granularity = GranularityWindow7d
				input.Delta = rollupTestCounters(2)
			}
			inputs = append(inputs, input)
		}
	}
	merged, _, err := mergeMetricInputs(inputs)
	if err != nil {
		tb.Fatal(err)
	}

	return merged
}
