package storage

import (
	"context"
	"database/sql"
	"fmt"
)

// Snapshot candidates without the writer semaphore; revisions guard references acquired later.
func cleanupReferences(ctx context.Context) error {
	db, err := getDB()
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("can't acquire dictionary cleanup connection: %w", err)
	}
	defer conn.Close()
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `DROP TABLE IF EXISTS temp.unused_clients;
			DROP TABLE IF EXISTS temp.unused_entities`)
	}()
	_, err = conn.ExecContext(ctx, `
		DROP TABLE IF EXISTS temp.unused_clients;
		DROP TABLE IF EXISTS temp.unused_entities;
		CREATE TEMP TABLE unused_clients AS
		SELECT id,revision FROM clients WHERE id<>0 AND id NOT IN (SELECT client_id FROM query_logs);
		CREATE UNIQUE INDEX unused_clients_id ON unused_clients(id);
		CREATE TEMP TABLE unused_entities AS
		SELECT id,revision FROM entities WHERE id<>0 AND id NOT IN (
		  SELECT domain_id FROM query_logs UNION SELECT entity_id FROM metrics UNION SELECT entity_label_id FROM metrics);
		CREATE UNIQUE INDEX unused_entities_id ON unused_entities(id);`)
	if err != nil {
		return fmt.Errorf("can't snapshot unused dictionary entries: %w", err)
	}
	for _, table := range []string{clientTable, entityTable} {
		if err := collectReferences(ctx, conn, table); err != nil {
			return err
		}
	}
	tx, err := beginTxWithRetry(ctx, conn.BeginTx)
	if err != nil {
		return fmt.Errorf("can't begin metric kinds collection: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// The leading metrics primary-key column makes each kind existence check selective.
	_, err = tx.ExecContext(ctx, "DELETE FROM kinds WHERE NOT EXISTS(SELECT 1 FROM metrics WHERE kind_id=kinds.id)")
	if err != nil {
		return fmt.Errorf("can't collect metric kinds: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("can't commit metric kinds collection: %w", err)
	}

	return nil
}

func collectReferences(ctx context.Context, conn *sql.Conn, table string) error {
	for {
		tx, err := beginTxWithRetry(ctx, conn.BeginTx)
		if err != nil {
			return fmt.Errorf("can't begin dictionary collection: %w", err)
		}
		count, err := collectReferenceBatch(ctx, tx, table)
		if err != nil {
			_ = tx.Rollback()

			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("can't commit dictionary collection: %w", err)
		}
		if count < cleanupBatchSize {
			return nil
		}
	}
}

func collectReferenceBatch(ctx context.Context, tx *sql.Tx, table string) (int64, error) {
	var remove, advance string
	switch table {
	case clientTable:
		remove = `DELETE FROM clients WHERE (id,revision) IN
			(SELECT id,revision FROM temp.unused_clients ORDER BY id LIMIT ?)`
		advance = `DELETE FROM temp.unused_clients WHERE id IN
			(SELECT id FROM temp.unused_clients ORDER BY id LIMIT ?)`
	case entityTable:
		remove = `DELETE FROM entities WHERE (id,revision) IN
			(SELECT id,revision FROM temp.unused_entities ORDER BY id LIMIT ?)`
		advance = `DELETE FROM temp.unused_entities WHERE id IN
			(SELECT id FROM temp.unused_entities ORDER BY id LIMIT ?)`
	default:
		return 0, fmt.Errorf("invalid dictionary table %q", table)
	}
	_, err := tx.ExecContext(ctx, remove, cleanupBatchSize)
	if err != nil {
		return 0, fmt.Errorf("can't collect %s: %w", table, err)
	}
	result, err := tx.ExecContext(ctx, advance, cleanupBatchSize)
	if err != nil {
		return 0, fmt.Errorf("can't advance %s collection: %w", table, err)
	}

	return result.RowsAffected()
}
