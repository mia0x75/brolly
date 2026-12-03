package server

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/mia0x75/brolly/storage"
	"github.com/stretchr/testify/require"
)

func TestSmallBlockedRankingDoesNotRetainSourceCapacity(t *testing.T) {
	t.Parallel()
	for _, count := range []int{0, 1, topSnapshotCap, topSnapshotCap + 1} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			entities := make([]storage.EntityMetric, 10000)
			for i := range entities {
				entities[i].Entity = fmt.Sprintf("host-%05d.example", i)
				entities[i].Total = 1
				if i < count {
					entities[i].Blocked = 1
				}
			}
			all, blocked := rankTopEntities(entities)
			require.Len(t, all, topSnapshotCap)
			require.NotNil(t, blocked)
			require.Len(t, blocked, min(count, topSnapshotCap))
			require.LessOrEqual(t, cap(blocked), 2*topSnapshotCap)
			for i, item := range blocked {
				require.Equal(t, fmt.Sprintf("host-%05d.example", i), item.Name)
				require.Equal(t, uint64(1), item.Count)
			}
		})
	}
}

func BenchmarkRankTopEntitiesSparseBlocked(b *testing.B) {
	for _, count := range []int{0, 1, topSnapshotCap} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			entities := make([]storage.EntityMetric, 10000)
			for i := range entities {
				entities[i].Entity = fmt.Sprintf("host-%05d.example", i)
				entities[i].Total = 1
				if i < count {
					entities[i].Blocked = 1
				}
			}
			b.ReportAllocs()
			var blocked []topEntitySnapshot
			for b.Loop() {
				_, blocked = rankTopEntities(entities)
			}
			b.ReportMetric(float64(cap(blocked)), "blocked-cap")
		})
	}
}
