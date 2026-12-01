package storage

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMetricReadsCancelWhileWaitingForPool(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "pool.db")))
	db, err := getDB()
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	held, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer held.Close()
	for name, read := range map[string]func(context.Context) error{
		"series": func(ctx context.Context) error {
			_, err := GetMetricSeriesContext(ctx, DimensionGlobal, GranularityHour, "", 0, 1)

			return err
		},
		"global": func(ctx context.Context) error {
			_, err := GetGlobalStatsContext(ctx, GranularityAllTime, 0)

			return err
		},
		"entities": func(ctx context.Context) error {
			_, err := GetTopEntitiesContext(ctx, DimensionDomain, GranularityDay, 0, 1)

			return err
		},
		"query types": func(ctx context.Context) error {
			_, err := GetQueryTypeCountsContext(ctx, GranularityAllTime, 0, 0)

			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := db.Stats().WaitCount
			done := make(chan error, 1)
			go func() { done <- read(ctx) }()
			require.Eventually(t, func() bool { return db.Stats().WaitCount > before }, time.Second, time.Millisecond)
			cancel()
			select {
			case err := <-done:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(time.Second):
				t.Fatal("canceled read is still waiting for a pooled connection")
			}
		})
	}
}
