// Package storage provides an embedded SQLite-backed store for brolly's query
// logs and dashboard metrics.
//
// Query logs and metrics share immutable client and entity dictionaries.
// The SQLite amalgamation is compiled into the binary by the CGO
// driver, so no external database service or system library is required.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Fact table names used by the dashboard.
const (
	TableQueryLogs = "query_logs"
	TableMetrics   = "metrics"
)

const (
	// dbFileName is used when the configured target is a directory, so the
	// same Docker volume (or systemd StateDirectory) can hold the database
	// without the operator having to name the file.
	dbFileName = "brolly.db"

	// Leave two connections available for dictionary cleanup and writer prerequisites.
	writeConnections = 8
	readConnections  = writeConnections - 2

	// dirPerm is the mode of the directories the store creates.
	dirPerm = 0o750
	dbPerm  = 0o600
)

//nolint:gochecknoglobals // process-wide database handle, initialised once
var (
	initMu           sync.Mutex
	dbPtr            atomic.Pointer[database]
	sqliteDriverOnce sync.Once
)

type database struct {
	*sql.DB

	readers chan struct{}
}

// InitDB opens (or reuses) the local SQLite database and creates the schema if
// it does not exist yet. It is idempotent: the database is opened at most once
// per process.
//
// dbPath may point at a file or at a directory. A directory (including a path
// with a trailing separator) stores the database as <dir>/brolly.db, which
// lets the Docker volume and the systemd state directory keep working without
// naming the file.
func InitDB(dbPath string) error {
	return InitDBContext(context.Background(), dbPath)
}

// InitDBContext opens the database and runs migrations under the caller's deadline.
func InitDBContext(ctx context.Context, dbPath string) error {
	if dbPath == "" {
		return errors.New("SQLite query log requires a target path")
	}

	initMu.Lock()
	defer initMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	if dbPtr.Load() != nil {
		return nil
	}

	path, err := resolveDBPath(dbPath)
	if err != nil {
		return err
	}

	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := secureDBFile(path+suffix, suffix == ""); err != nil {
			return err
		}
	}

	conn, err := openSQLite(path)
	if err != nil {
		return fmt.Errorf("can't open SQLite database: %w", err)
	}

	conn.SetMaxOpenConns(writeConnections)
	conn.SetMaxIdleConns(writeConnections)
	conn.SetConnMaxIdleTime(0)

	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()

		return fmt.Errorf("can't open SQLite database %s: %w", path, err)
	}

	if err := ensureSchemaContext(ctx, conn); err != nil {
		_ = conn.Close()

		return err
	}

	windowRollupsReady.Store(false)
	dbPtr.Store(&database{DB: conn, readers: make(chan struct{}, readConnections)})

	return nil
}

// CloseDB closes the database. The next InitDB call opens it again; tests use
// this to simulate a process restart.
func CloseDB() error {
	initMu.Lock()
	defer initMu.Unlock()

	conn := dbPtr.Swap(nil)
	if conn == nil {
		return nil
	}

	return conn.Close()
}

// getDB returns the open database handle.
func getDB() (*sql.DB, error) {
	if conn := dbPtr.Load(); conn != nil {
		return conn.DB, nil
	}

	return nil, errors.New("storage is not initialised")
}

func getReadDB(ctx context.Context) (*sql.DB, func(), error) {
	conn := dbPtr.Load()
	if conn == nil {
		return nil, nil, errors.New("storage is not initialised")
	}
	select {
	case conn.readers <- struct{}{}:
		return conn.DB, func() { <-conn.readers }, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

// resolveDBPath maps the configured target to the SQLite file path.
func resolveDBPath(dbPath string) (string, error) {
	info, err := os.Stat(dbPath)
	switch {
	case err == nil && info.IsDir():
		return filepath.Join(dbPath, dbFileName), nil
	case err == nil:
		return dbPath, nil
	case !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("can't stat SQLite target %s: %w", dbPath, err)
	}

	if strings.HasSuffix(dbPath, string(os.PathSeparator)) {
		if err := os.MkdirAll(dbPath, dirPerm); err != nil {
			return "", fmt.Errorf("can't create SQLite directory %s: %w", dbPath, err)
		}

		return filepath.Join(dbPath, dbFileName), nil
	}

	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return "", fmt.Errorf("can't create SQLite directory %s: %w", dir, err)
	}

	return dbPath, nil
}

func secureDBFile(path string, create bool) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("can't open SQLite directory: %w", err)
	}
	defer root.Close()
	name := filepath.Base(path)
	before, err := root.Lstat(name)
	flags := os.O_RDWR
	switch {
	case errors.Is(err, os.ErrNotExist):
		if !create {
			return nil
		}
		flags |= os.O_CREATE | os.O_EXCL
	case err != nil:
		return fmt.Errorf("can't stat SQLite file %s: %w", path, err)
	case !before.Mode().IsRegular():
		return fmt.Errorf("SQLite file %s is not a regular file", path)
	}

	file, err := root.OpenFile(name, flags, dbPerm)
	if err != nil {
		return fmt.Errorf("can't open SQLite file %s: %w", path, err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("can't stat SQLite file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("SQLite file %s is not a regular file", path)
	}
	// Confinement and identity checks prevent a replaced path from redirecting chmod.
	if before != nil && !os.SameFile(before, info) {
		return fmt.Errorf("SQLite file %s changed while opening", path)
	}
	if err := file.Chmod(dbPerm); err != nil {
		return fmt.Errorf("can't secure SQLite file %s: %w", path, err)
	}

	return nil
}

// dsn builds the driver connection string. The pragmas are applied to every
// pooled connection, which is what makes them effective.
func dsn(path string) string {
	params := []string{
		"_busy_timeout=25",
		"_journal_mode=WAL",
		"_synchronous=NORMAL",
		"_txlock=immediate",
		"_foreign_keys=off",
		"_cache_size=-65536",   // 64 MiB page cache
		"_mmap_size=268435456", // 256 MiB memory map
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}

	uriPath := filepath.ToSlash(abs)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	uri := url.URL{Scheme: "file", Path: uriPath, RawQuery: strings.Join(params, "&")}

	return uri.String()
}

func openSQLite(path string) (*sql.DB, error) {
	sqliteDriverOnce.Do(func() {
		sql.Register("brolly-sqlite3", &sqlite3.SQLiteDriver{
			ConnectHook: func(conn *sqlite3.SQLiteConn) error {
				if err := conn.RegisterFunc("search_tokens", searchTokens, true); err != nil {
					return err
				}
				// SQLite's built-in lower() only handles ASCII.
				return conn.RegisterFunc("unicode_lower", strings.ToLower, true)
			},
		})
	})

	return sql.Open("brolly-sqlite3", dsn(path))
}

type schemaMigration struct {
	version int
	apply   func(context.Context, *sql.Tx) error
}

// Append migrations in ascending order. The last entry sets PRAGMA user_version.
func schemaMigrations() []schemaMigration {
	return []schemaMigration{
		{1, migrateV1},
		{2, migrateV2},
		{3, migrateV3},
		{normalizedSchemaVersion, migrateV4},
		{5, migrateV5},
		{6, migrateV6},
	}
}

func schemaVersion() int {
	migrations := schemaMigrations()

	return migrations[len(migrations)-1].version
}

// ensureSchemaContext creates the tables and validates the schema version.
func ensureSchemaContext(ctx context.Context, conn *sql.DB) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("can't begin SQLite schema transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("can't read SQLite schema version: %w", err)
	}

	latest := schemaVersion()
	if version > latest {
		return fmt.Errorf("SQLite schema version %d is newer than this binary supports (%d)",
			version, latest)
	}

	var fts5 bool
	if err := tx.QueryRowContext(ctx, "SELECT sqlite_compileoption_used('ENABLE_FTS5')").Scan(&fts5); err != nil {
		return fmt.Errorf("check SQLite FTS5 support: %w", err)
	}
	if !fts5 {
		return errors.New("SQLite query logs require FTS5: rebuild with -tags=sqlite_fts5")
	}

	if version >= normalizedSchemaVersion {
		if err := ensureNormalizedSchema(ctx, tx); err != nil {
			return err
		}
		if err := ensureNormalizedIndexes(ctx, tx); err != nil {
			return err
		}
	}

	for _, migration := range schemaMigrations() {
		if version >= migration.version {
			continue
		}
		if err := migration.apply(ctx, tx); err != nil {
			return fmt.Errorf("migrate SQLite schema to v%d: %w", migration.version, err)
		}
	}

	if version < latest {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", latest)); err != nil {
			return fmt.Errorf("can't set SQLite schema version: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("can't commit SQLite schema transaction: %w", err)
	}

	return nil
}

// Batch is a transaction that spans multiple tables. Callers stage all writes
// for one flush cycle into it and call CommitBatch once, making the entire
// cycle atomic. An uncommitted SQLite transaction keeps the write lock, so
// every error path must call RollbackBatch.
type Batch struct {
	tx   *sql.Tx
	refs *references
}

// NewBatch starts a write transaction.
func NewBatch() (Batch, error) {
	return NewBatchContext(context.Background())
}

// NewBatchContext retries short native busy waits so cancellation is observed promptly.
func NewBatchContext(ctx context.Context) (Batch, error) {
	conn, err := getDB()
	if err != nil {
		return Batch{}, err
	}

	tx, err := beginTxWithRetry(ctx, conn.BeginTx)
	if err != nil {
		return Batch{}, err
	}

	return Batch{tx: tx, refs: newReferences()}, nil
}

func beginTxWithRetry(
	ctx context.Context, begin func(context.Context, *sql.TxOptions) (*sql.Tx, error),
) (*sql.Tx, error) {
	retryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		tx, err := begin(ctx, nil)
		if err == nil {
			return tx, nil
		}
		var sqliteErr sqlite3.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code != sqlite3.ErrBusy {
			return nil, fmt.Errorf("can't begin SQLite transaction: %w", err)
		}
		select {
		case <-retryCtx.Done():
			return nil, fmt.Errorf("can't begin SQLite transaction: %w", retryCtx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

// CommitBatch atomically applies every operation staged in batch.
func CommitBatch(batch Batch) error {
	if batch.tx == nil {
		return nil
	}

	if err := batch.tx.Commit(); err != nil {
		return fmt.Errorf("can't commit SQLite transaction: %w", err)
	}

	return nil
}

// RollbackBatch discards every operation staged in batch. It is safe to call
// after CommitBatch: the transaction is already finished and the error is
// ignored.
func RollbackBatch(batch Batch) {
	if batch.tx != nil {
		_ = batch.tx.Rollback()
	}
}

// withTx runs fn inside a write transaction, committing on success and rolling
// back on failure.
func withTx(fn func(*sql.Tx) error) error {
	return withTxContext(context.Background(), fn)
}

func withTxContext(ctx context.Context, fn func(*sql.Tx) error) error {
	batch, err := NewBatchContext(ctx)
	if err != nil {
		return err
	}

	defer RollbackBatch(batch)
	if err := fn(batch.tx); err != nil {
		return err
	}

	if err := CommitBatch(batch); err != nil {
		return errors.Join(err, ctx.Err())
	}

	return nil
}

// updatedAt returns the row modification timestamp in Unix seconds.
func updatedAt() int64 {
	return time.Now().Unix()
}
