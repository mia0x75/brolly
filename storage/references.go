package storage

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

type referenceKey struct{ first, second string }

const (
	clientTable        = "clients"
	entityTable        = "entities"
	kindTable          = "kinds"
	referenceChunkSize = 128
)

// Copies of Batch share only these transaction-local IDs, never IDs from a rolled-back transaction.
type references struct {
	clients  map[referenceKey]int64
	entities map[referenceKey]int64
	kinds    map[referenceKey]int64
}

func newReferences() *references {
	return &references{
		clients:  map[referenceKey]int64{{}: 0},
		entities: map[referenceKey]int64{{}: 0},
		kinds:    make(map[referenceKey]int64),
	}
}

func (b Batch) references() *references {
	if b.refs != nil {
		return b.refs
	}

	return newReferences()
}

func resolveReferences(
	ctx context.Context, tx *sql.Tx, table string, keys []referenceKey, cache map[referenceKey]int64,
) error {
	missing := make([]referenceKey, 0, len(keys))
	seen := make(map[referenceKey]bool, len(keys))
	for _, key := range keys {
		if _, ok := cache[key]; !ok && !seen[key] {
			missing = append(missing, key)
			seen[key] = true
		}
	}
	for start := 0; start < len(missing); start += referenceChunkSize {
		chunk := missing[start:min(start+referenceChunkSize, len(missing))]
		if err := resolveReferenceChunk(ctx, tx, table, chunk, cache); err != nil {
			return err
		}
	}

	return nil
}

func referenceColumns(table string) (string, string) {
	switch table {
	case clientTable:
		return "ip, name", "(?, ?)"
	case kindTable:
		return "granularity, dimension", "(?, ?)"
	default:
		return "value", "(?)"
	}
}

func referenceValues(keys []referenceKey, pair bool) []any {
	args := make([]any, 0, len(keys)*2)
	for _, key := range keys {
		args = append(args, key.first)
		if pair {
			args = append(args, key.second)
		}
	}

	return args
}

func resolveReferenceChunk(
	ctx context.Context, tx *sql.Tx, table string, keys []referenceKey, cache map[referenceKey]int64,
) error {
	columns, placeholder := referenceColumns(table)
	values := strings.TrimSuffix(strings.Repeat(placeholder+",", len(keys)), ",")
	predicate := "(" + columns + ") IN (VALUES " + values + ")"
	query := "UPDATE " + table + " SET revision=revision+1 WHERE " + predicate + " RETURNING id, " + columns
	if table == kindTable {
		query = "SELECT id, " + columns + " FROM kinds WHERE " + predicate
	}
	if err := readReferences(ctx, tx, query, referenceValues(keys, table != entityTable), table, cache); err != nil {
		return err
	}
	missing := make([]referenceKey, 0, len(keys))
	for _, key := range keys {
		if _, ok := cache[key]; !ok {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	values = strings.TrimSuffix(strings.Repeat(placeholder+",", len(missing)), ",")
	query = "INSERT INTO " + table + " (" + columns + ") VALUES " + values + " RETURNING id, " + columns

	return readReferences(ctx, tx, query, referenceValues(missing, table != entityTable), table, cache)
}

func readReferences(
	ctx context.Context, tx *sql.Tx, query string, args []any, table string, cache map[referenceKey]int64,
) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("can't resolve %s references: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var key referenceKey
		var err error
		if table == entityTable {
			err = rows.Scan(&id, &key.first)
		} else {
			err = rows.Scan(&id, &key.first, &key.second)
		}
		if err != nil {
			return fmt.Errorf("can't scan %s reference: %w", table, err)
		}
		cache[key] = id
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("can't read %s references: %w", table, err)
	}

	return nil
}

func (r *references) resolveMetrics(ctx context.Context, tx *sql.Tx, inputs []MetricInput) error {
	kinds := make([]referenceKey, 0, len(inputs))
	entities := make([]referenceKey, 0, len(inputs)*2)
	for _, input := range inputs {
		kinds = append(kinds, referenceKey{input.Granularity, input.Dimension})
		entities = append(entities, referenceKey{first: input.Entity}, referenceKey{first: input.EntityLabel})
	}
	if err := resolveReferences(ctx, tx, kindTable, kinds, r.kinds); err != nil {
		return err
	}

	return resolveReferences(ctx, tx, entityTable, entities, r.entities)
}
