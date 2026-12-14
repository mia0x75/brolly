package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNegativeMetricValues(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "negative.db")))
	conn, err := getDB()
	require.NoError(t, err)

	t.Run("series", func(t *testing.T) {
		row := conn.QueryRowContext(t.Context(), `SELECT 'day', 'client', 1, 'client', '',
			-1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1`)
		_, err := scanMetricRow(row)
		require.ErrorContains(t, err, "-1")
	})
	t.Run("aggregate", func(t *testing.T) {
		rows, err := conn.QueryContext(t.Context(), `SELECT 'client', '', 1, -1`)
		require.NoError(t, err)
		_, err = scanEntityMetrics(rows)
		require.ErrorContains(t, err, "-1")
	})
	t.Run("watermark", func(t *testing.T) {
		require.ErrorContains(t, writeWindowStart("7d", -1), "window start")
	})
}

func TestEntitySuggestions(t *testing.T) {
	resetStorageState()
	t.Cleanup(resetStorageState)
	require.NoError(t, InitDB(filepath.Join(t.TempDir(), "suggestions.db")))
	conn, err := getDB()
	require.NoError(t, err)
	for _, row := range []struct {
		entity, label string
		bucket, total int64
	}{
		{"10.0.0.1", "Match-old", 1, 10},
		{"10.0.0.1", "Match-z", 2, 20},
		{"10.0.0.2", "Match-a", 1, 30},
		{"10.0.0.3", "Other", 1, 1000},
		{"10.0.0.4", "Literal%_\\name", 1, 1},
		{"10.0.0.5", "", 1, 2},
		{"10.0.0.6", "MÜNCHEN", 1, 3},
	} {
		err := withTxContext(t.Context(), func(tx *sql.Tx) error {
			return UpsertMetrics(Batch{tx: tx}, []MetricInput{{
				Granularity: GranularityDay, Dimension: DimensionClient,
				BucketStart: row.bucket, Entity: row.entity, EntityLabel: row.label, Delta: MetricsDelta{Total: uint64(row.total)},
			}})
		})
		require.NoError(t, err)
	}

	t.Run("filters after aggregation and ranks before limiting", func(t *testing.T) {
		rows, err := GetEntitySuggestions(t.Context(), DimensionClient, MetricRange{Granularity: GranularityDay, Start: 1, End: 2}, "match", 2)
		require.NoError(t, err)
		require.Equal(t, []EntityMetric{
			{Entity: "10.0.0.2", Label: "Match-a", Total: 30},
			{Entity: "10.0.0.1", Label: "Match-z", Total: 30},
		}, rows)
		limited, err := GetEntitySuggestions(t.Context(), DimensionClient, MetricRange{Granularity: GranularityDay, Start: 1, End: 2}, "match", 1)
		require.NoError(t, err)
		require.Equal(t, rows[:1], limited)
		oldLabel, err := GetEntitySuggestions(t.Context(), DimensionClient, MetricRange{Granularity: GranularityDay, Start: 1, End: 2}, "old", 2)
		require.NoError(t, err)
		require.Empty(t, oldLabel)
	})
	t.Run("IP matching retains full counts and falls back to the IP", func(t *testing.T) {
		rows, err := GetEntitySuggestions(t.Context(), DimensionClient, MetricRange{Granularity: GranularityDay, Start: 1, End: 2}, "10.0.0.1", 1)
		require.NoError(t, err)
		require.Equal(t, []EntityMetric{{Entity: "10.0.0.1", Label: "Match-z", Total: 30}}, rows)
		rows, err = GetEntitySuggestions(t.Context(), DimensionClient, MetricRange{Granularity: GranularityDay, Start: 1, End: 2}, "10.0.0.5", 1)
		require.NoError(t, err)
		require.Equal(t, []EntityMetric{{Entity: "10.0.0.5", Label: "10.0.0.5", Total: 2}}, rows)
	})
	t.Run("wildcards are literal", func(t *testing.T) {
		rows, err := GetEntitySuggestions(t.Context(), DimensionClient, MetricRange{Granularity: GranularityDay, Start: 1, End: 2}, "%_\\", 10)
		require.NoError(t, err)
		require.Equal(t, []EntityMetric{{Entity: "10.0.0.4", Label: "Literal%_\\name", Total: 1}}, rows)
	})
	t.Run("Unicode matching works on new pooled connections", func(t *testing.T) {
		held, err := conn.Conn(t.Context())
		require.NoError(t, err)
		defer held.Close()

		rows, err := GetEntitySuggestions(t.Context(), DimensionClient, MetricRange{Granularity: GranularityDay, Start: 1, End: 2}, "münchen", 1)
		require.NoError(t, err)
		require.Equal(t, []EntityMetric{{Entity: "10.0.0.6", Label: "MÜNCHEN", Total: 3}}, rows)
	})
	t.Run("cancelled requests stop the query", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := GetEntitySuggestions(ctx, DimensionClient, MetricRange{Granularity: GranularityDay, Start: 1, End: 2}, "match", 1)
		require.ErrorIs(t, err, context.Canceled)
	})
}
