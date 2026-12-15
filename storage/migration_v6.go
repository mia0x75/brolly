package storage

import (
	"context"
	"database/sql"
	"fmt"
)

func migrateV6(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
		CREATE INDEX idx_query_logs_response_type ON query_logs(response_type_code, response_type, id);
		CREATE INDEX idx_query_logs_query_type ON query_logs(query_type_code, query_type, id)`); err != nil {
		return fmt.Errorf("create SQLite query log type indexes: %w", err)
	}

	return nil
}
