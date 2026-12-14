package storage

import (
	"context"
	"database/sql"
	"fmt"
)

func migrateV2(ctx context.Context, tx *sql.Tx) error {
	exists, err := tableExists(ctx, tx, "query_logs")
	if err != nil || !exists {
		return err
	}
	_, err = tx.ExecContext(ctx, `
CREATE TABLE query_logs_v2 (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    timestamp INTEGER NOT NULL,
    client_ip TEXT NOT NULL,
    client_name TEXT NOT NULL,
    domain TEXT NOT NULL,
    query_type TEXT NOT NULL,
    response_type TEXT NOT NULL,
    reason TEXT NOT NULL,
    duration_ms INTEGER NOT NULL
);
INSERT INTO query_logs_v2
    (id,timestamp,client_ip,client_name,domain,query_type,response_type,reason,duration_ms)
SELECT id,timestamp,client_ip,client_name,domain,query_type,response_type,reason,duration_ms
FROM query_logs;
DROP TABLE query_logs;
ALTER TABLE query_logs_v2 RENAME TO query_logs;
CREATE INDEX idx_query_logs_timestamp ON query_logs (timestamp);`)
	if err != nil {
		return fmt.Errorf("rebuild query log IDs: %w", err)
	}

	return nil
}
