package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

const normalizedSchemaVersion = 4

// The primary key keeps bucket ranges contiguous. The secondary index groups buckets by entity.
const normalizedSchema = `CREATE TABLE IF NOT EXISTS clients (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ip TEXT NOT NULL, name TEXT NOT NULL,
		revision INTEGER NOT NULL DEFAULT 1 CHECK(typeof(revision)='integer' AND revision>0),
		UNIQUE(ip,name));
CREATE TABLE IF NOT EXISTS entities (
		id INTEGER PRIMARY KEY AUTOINCREMENT, value TEXT NOT NULL UNIQUE,
		revision INTEGER NOT NULL DEFAULT 1 CHECK(typeof(revision)='integer' AND revision>0));
CREATE TABLE IF NOT EXISTS kinds (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		granularity TEXT NOT NULL, dimension TEXT NOT NULL, UNIQUE(granularity,dimension));
INSERT OR IGNORE INTO clients(id,ip,name) VALUES(0,'','');
INSERT OR IGNORE INTO entities(id,value) VALUES(0,'');
CREATE TABLE IF NOT EXISTS query_logs (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp     INTEGER NOT NULL,
		client_id     INTEGER NOT NULL,
		domain_id     INTEGER NOT NULL,
		query_type_code INTEGER NOT NULL DEFAULT 0,
		query_type    TEXT    NOT NULL DEFAULT '',
		response_type_code INTEGER NOT NULL DEFAULT 0,
		response_type TEXT    NOT NULL DEFAULT '',
		reason        TEXT    NOT NULL,
		duration_ms   INTEGER NOT NULL
	);
CREATE TABLE IF NOT EXISTS metrics (
		kind_id          INTEGER NOT NULL,
		bucket_start     INTEGER NOT NULL,
		entity_id        INTEGER NOT NULL,
		entity_label_id  INTEGER NOT NULL DEFAULT 0,
		total            INTEGER NOT NULL DEFAULT 0,
		blocked          INTEGER NOT NULL DEFAULT 0,
		cached           INTEGER NOT NULL DEFAULT 0,
		forwarded        INTEGER NOT NULL DEFAULT 0,
		filtered         INTEGER NOT NULL DEFAULT 0,
		local            INTEGER NOT NULL DEFAULT 0,
		other            INTEGER NOT NULL DEFAULT 0,
		dropped          INTEGER NOT NULL DEFAULT 0,
		errors           INTEGER NOT NULL DEFAULT 0,
		total_latency_ms INTEGER NOT NULL DEFAULT 0,
		updated_at       INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (kind_id, bucket_start, entity_id)
	) WITHOUT ROWID`

func ensureNormalizedSchema(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, normalizedSchema); err != nil {
		return fmt.Errorf("create normalized schema: %w", err)
	}

	return nil
}

func ensureNormalizedIndexes(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
        CREATE INDEX IF NOT EXISTS idx_query_logs_timestamp ON query_logs (timestamp);
        CREATE INDEX IF NOT EXISTS idx_metrics_entity ON metrics (kind_id, entity_id, bucket_start)`)
	if err != nil {
		return fmt.Errorf("create SQLite v4 indexes: %w", err)
	}

	return nil
}

func restoreLogSequence(ctx context.Context, tx *sql.Tx, sequence int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE sqlite_sequence SET seq=MAX(seq,?) WHERE name='query_logs';
        INSERT INTO sqlite_sequence(name,seq) SELECT 'query_logs',?
        WHERE NOT EXISTS(SELECT 1 FROM sqlite_sequence WHERE name='query_logs')`, sequence, sequence)
	if err != nil {
		return fmt.Errorf("can't restore query log sequence: %w", err)
	}

	return nil
}

func tableExists(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name=?)", name).Scan(&exists)

	return exists, err
}

// Convert the v3 tables to the normalized v4 schema.
func migrateV4(ctx context.Context, tx *sql.Tx) error {
	logs, err := tableExists(ctx, tx, "query_logs")
	if err != nil {
		return fmt.Errorf("can't inspect legacy logs: %w", err)
	}
	metrics, err := tableExists(ctx, tx, "metrics")
	if err != nil {
		return fmt.Errorf("can't inspect legacy metrics: %w", err)
	}
	var sequence int64
	if logs {
		sequence, err = stageLegacyLogs(ctx, tx)
		if err != nil {
			return err
		}
	}
	if metrics {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE metrics RENAME TO metrics_legacy"); err != nil {
			return err
		}
	}
	if err := ensureNormalizedSchema(ctx, tx); err != nil {
		return err
	}
	if logs {
		if err := migrateLogs(ctx, tx); err != nil {
			return err
		}
	}
	if metrics {
		if err := migrateMetrics(ctx, tx); err != nil {
			return err
		}
	}
	if logs {
		if _, err := tx.ExecContext(ctx, "DROP TABLE query_logs_legacy"); err != nil {
			return err
		}
		if err := restoreLogSequence(ctx, tx, sequence); err != nil {
			return err
		}
	}
	if metrics {
		if _, err := tx.ExecContext(ctx, "DROP TABLE metrics_legacy"); err != nil {
			return err
		}
	}

	return ensureNormalizedIndexes(ctx, tx)
}

func stageLegacyLogs(ctx context.Context, tx *sql.Tx) (int64, error) {
	exists, err := tableExists(ctx, tx, "sqlite_sequence")
	if err != nil {
		return 0, err
	}
	var sequence int64
	if exists {
		err = tx.QueryRowContext(ctx,
			"SELECT COALESCE(MAX(seq),0) FROM sqlite_sequence WHERE name='query_logs'").Scan(&sequence)
		if err != nil {
			return 0, err
		}
	}
	_, err = tx.ExecContext(ctx, "ALTER TABLE query_logs RENAME TO query_logs_legacy")

	return sequence, err
}

func codecSQL(column string, query bool, decode bool) string {
	codes := queryTypes()
	if !query {
		codes = responseTypes()
	}
	var result strings.Builder
	result.WriteString("CASE " + column)
	if decode {
		result.WriteString("_code")
	}
	for _, code := range codes {
		if decode {
			fmt.Fprintf(&result, " WHEN %d THEN '%s'", code.code, code.name)
		} else {
			fmt.Fprintf(&result, " WHEN '%s' THEN %d", code.name, code.code)
		}
	}
	if decode {
		result.WriteString(" ELSE " + column + " END")
	} else {
		result.WriteString(" ELSE 0 END")
	}

	return result.String()
}

func migrateLogs(ctx context.Context, tx *sql.Tx) error {
	qcode, rcode := codecSQL("query_type", true, false), codecSQL("response_type", false, false)
	// Substitute only frozen codec expressions; every persisted value stays in the SELECT source.
	query := strings.NewReplacer("@query", qcode, "@response", rcode).Replace(`
		INSERT INTO clients(ip,name) SELECT DISTINCT client_ip,client_name FROM query_logs_legacy
		WHERE client_ip<>'' OR client_name<>'';
		INSERT INTO entities(value) SELECT DISTINCT domain FROM query_logs_legacy WHERE domain<>'';
		INSERT INTO query_logs(id,timestamp,client_id,domain_id,query_type_code,query_type,
		                       response_type_code,response_type,reason,duration_ms)
		SELECT l.id,l.timestamp,c.id,e.id,@query,CASE WHEN (@query)=0 THEN query_type ELSE '' END,
		@response,CASE WHEN (@response)=0 THEN response_type ELSE '' END,reason,duration_ms
		FROM query_logs_legacy l JOIN clients c ON c.ip=l.client_ip AND c.name=l.client_name
		JOIN entities e ON e.value=l.domain`)
	_, err := tx.ExecContext(ctx, query)
	if err != nil {
		return fmt.Errorf("can't migrate query logs: %w", err)
	}

	return validateMigration(ctx, tx,
		"SELECT id,timestamp,client_ip,client_name,domain,query_type,response_type,reason,duration_ms FROM query_logs_legacy",
		`SELECT l.id,l.timestamp,c.ip,c.name,e.value,`+codecSQL("query_type", true, true)+`,`+
			codecSQL("response_type", false, true)+`,reason,duration_ms
		FROM query_logs l JOIN clients c ON c.id=l.client_id JOIN entities e ON e.id=l.domain_id`)
}

const metricCounters = `total,blocked,cached,forwarded,filtered,local,other,dropped,errors,total_latency_ms,updated_at`

func migrateMetrics(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO kinds(granularity,dimension) SELECT DISTINCT granularity,dimension FROM metrics_legacy;
		INSERT INTO entities(value) SELECT value FROM (
		  SELECT entity AS value FROM metrics_legacy UNION SELECT entity_label FROM metrics_legacy
		) WHERE value NOT IN (SELECT value FROM entities);
		INSERT INTO metrics(kind_id,bucket_start,entity_id,entity_label_id,`+metricCounters+`)
		SELECT k.id,m.bucket_start,e.id,l.id,`+metricCounters+`
		FROM metrics_legacy m JOIN kinds k ON k.granularity=m.granularity AND k.dimension=m.dimension
		JOIN entities e ON e.value=m.entity JOIN entities l ON l.value=m.entity_label`)
	if err != nil {
		return fmt.Errorf("can't migrate metrics: %w", err)
	}

	return validateMigration(ctx, tx,
		`SELECT granularity,dimension,bucket_start,entity,entity_label,`+metricCounters+` FROM metrics_legacy`,
		`SELECT k.granularity,k.dimension,m.bucket_start,e.value,l.value,`+metricCounters+`
		FROM metrics m JOIN kinds k ON k.id=m.kind_id
		JOIN entities e ON e.id=m.entity_id JOIN entities l ON l.id=m.entity_label_id`)
}

func validateMigration(ctx context.Context, tx *sql.Tx, before, after string) error {
	var different bool
	query := "SELECT EXISTS(" + before + " EXCEPT " + after + ") OR EXISTS(" + after + " EXCEPT " + before + ")"
	err := tx.QueryRowContext(ctx, query).Scan(&different)
	if err != nil {
		return fmt.Errorf("can't verify storage migration: %w", err)
	}
	if different {
		return errors.New("storage migration changed persisted rows")
	}

	return nil
}
