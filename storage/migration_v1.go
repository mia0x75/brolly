package storage

import (
	"context"
	"database/sql"
	"fmt"
)

// migrateV1 creates the original query-log and metrics tables.
func migrateV1(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS query_logs (
        id INTEGER PRIMARY KEY,
        timestamp INTEGER NOT NULL,
        client_ip TEXT NOT NULL,
        client_name TEXT NOT NULL,
        domain TEXT NOT NULL,
        query_type TEXT NOT NULL,
        response_type TEXT NOT NULL,
        reason TEXT NOT NULL,
        duration_ms INTEGER NOT NULL
    );
CREATE INDEX IF NOT EXISTS idx_query_logs_timestamp ON query_logs (timestamp);
CREATE TABLE IF NOT EXISTS metrics (
        granularity TEXT NOT NULL,
        dimension TEXT NOT NULL,
        bucket_start INTEGER NOT NULL,
        entity TEXT NOT NULL,
        entity_label TEXT NOT NULL DEFAULT '',
        total INTEGER NOT NULL DEFAULT 0,
        blocked INTEGER NOT NULL DEFAULT 0,
        cached INTEGER NOT NULL DEFAULT 0,
        forwarded INTEGER NOT NULL DEFAULT 0,
        filtered INTEGER NOT NULL DEFAULT 0,
        local INTEGER NOT NULL DEFAULT 0,
        other INTEGER NOT NULL DEFAULT 0,
        dropped INTEGER NOT NULL DEFAULT 0,
        errors INTEGER NOT NULL DEFAULT 0,
        total_latency_ms INTEGER NOT NULL DEFAULT 0,
        updated_at INTEGER NOT NULL DEFAULT 0,
        PRIMARY KEY (granularity, dimension, bucket_start, entity)
    ) WITHOUT ROWID`)
	if err != nil {
		return fmt.Errorf("create initial tables: %w", err)
	}

	return nil
}
