package storage

import (
	"fmt"
	"testing"
)

func BenchmarkWindowDeltasMatch(b *testing.B) {
	for _, entities := range []int{100, 1000} {
		b.Run(fmt.Sprintf("entities=%d", entities), func(b *testing.B) {
			inputs := windowDeltaTestInputs(b, entities)
			state := windowState{start: 80, end: 100, latest: 100}
			b.ReportAllocs()
			for b.Loop() {
				complete, latest := windowDeltasMatch(inputs, GranularityWindow7d, state)
				if !complete || latest != 100 {
					b.Fatal("complete window did not match")
				}
			}
		})
	}
}
