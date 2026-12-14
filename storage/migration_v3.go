package storage

import (
	"context"
	"database/sql"
	"fmt"
)

func migrateV3(ctx context.Context, tx *sql.Tx) error {
	exists, err := tableExists(ctx, tx, "metrics")
	if err != nil {
		return fmt.Errorf("inspect SQLite v3 metrics table: %w", err)
	}
	if !exists {
		return nil
	}
	_, err = tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_metrics_entity
        ON metrics (granularity, dimension, entity, bucket_start)`)
	if err != nil {
		return fmt.Errorf("index metric entities: %w", err)
	}

	return nil
}
