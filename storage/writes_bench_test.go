package storage

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func BenchmarkStorageBatch(b *testing.B) {
	for _, churn := range []bool{false, true} {
		name := "repeated"
		if churn {
			name = "unique"
		}
		b.Run(name, func(b *testing.B) {
			require.NoError(b, InitDB(filepath.Join(b.TempDir(), "writes.db")))
			b.Cleanup(func() { require.NoError(b, CloseDB()) })
			logs := make([]*QueryLogEntry, 100)
			metrics := make([]MetricInput, 100)
			for i := range logs {
				domain := fmt.Sprintf("host-%06d.example", i)
				logs[i] = &QueryLogEntry{
					Timestamp: 1795824000000, ClientIP: "192.0.2.1", ClientName: "client", Domain: domain,
					QueryType: "A", ResponseType: "RESOLVED", Reason: "RESOLVED (upstream: mock)",
				}
				metrics[i] = MetricInput{
					Granularity: GranularityDay, Dimension: DimensionDomain, Entity: domain,
					EntityLabel: domain, Delta: MetricsDelta{Total: 1},
				}
			}
			var beginTime, logTime, metricTime, commitTime time.Duration
			iteration := 0
			b.ReportAllocs()
			for b.Loop() {
				if churn {
					for i := range logs {
						domain := fmt.Sprintf("host-%06d.example", iteration*len(logs)+i)
						logs[i].Domain = domain
						metrics[i].Entity, metrics[i].EntityLabel = domain, domain
					}
				}
				start := time.Now()
				batch, err := NewBatch()
				require.NoError(b, err)
				beginTime += time.Since(start)
				start = time.Now()
				require.NoError(b, BatchInsertQueryLogs(logs, batch))
				logTime += time.Since(start)
				start = time.Now()
				require.NoError(b, UpsertMetrics(batch, metrics))
				metricTime += time.Since(start)
				start = time.Now()
				require.NoError(b, CommitBatch(batch))
				commitTime += time.Since(start)
				iteration++
			}
			for unit, elapsed := range map[string]time.Duration{
				"begin-ns/op": beginTime, "logs-ns/op": logTime, "metrics-ns/op": metricTime, "commit-ns/op": commitTime,
			} {
				b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), unit)
			}
		})
	}
}
