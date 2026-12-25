package chdb

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"testing"

	_ "github.com/chdb-io/chdb-go/v2/chdb/driver"
)

func TestSnapshotter_BackupAndRestore(t *testing.T) {
	ctx := context.Background()

	// 1. Setup temporary directories for chDB storage and backup archives
	dbDir := t.TempDir()
	backupDir := t.TempDir()

	// Open a persistent chDB instance in dbDir
	conn, err := sql.Open("chdb", fmt.Sprintf("session=%s/data.db?backups.allowed_path=%s", dbDir, backupDir))
	if err != nil {
		t.Fatalf("failed to open chdb: %v", err)
	}
	defer conn.Close()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	snap := NewSQLSnapshotter(backupDir, conn, logger)

	// 2. Seed initial state (Database, Table, and Rows)
	seedQueries := []string{
		"CREATE DATABASE IF NOT EXISTS app_db",
		"CREATE TABLE app_db.kv_store (key String, val Int64) ENGINE = MergeTree() ORDER BY key",
		"INSERT INTO app_db.kv_store VALUES ('alpha', 100), ('beta', 200)",
	}
	for _, q := range seedQueries {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("failed to seed query %q: %v", q, err)
		}
	}

	// 3. Create Snapshot
	backupPath, err := snap.SnapshotData(ctx)
	if err != nil {
		t.Fatalf("SnapshotData failed: %v", err)
	}
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("expected backup file at %s, got error: %v", backupPath, err)
	}

	// 4. Mutate/Corrupt current state to prove restore actually overwrites it
	mutationQueries := []string{
		"INSERT INTO app_db.kv_store VALUES ('gamma', 300)",
		"CREATE DATABASE IF NOT EXISTS dirty_db",
		"CREATE TABLE dirty_db.temp (id Int32) ENGINE = MergeTree() ORDER BY id",
	}
	for _, q := range mutationQueries {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("failed to mutate state: %v", err)
		}
	}

	// 5. Restore from Snapshot
	if err := snap.LoadSnapshotData(ctx, backupPath); err != nil {
		t.Fatalf("LoadSnapshotData failed: %v", err)
	}

	// 6. Verify dirty_db was wiped
	var dirtyDBCount int
	err = conn.QueryRowContext(ctx, "SELECT count() FROM system.databases WHERE name = 'dirty_db'").Scan(&dirtyDBCount)
	if err != nil {
		t.Fatalf("failed to query system.databases: %v", err)
	}
	if dirtyDBCount != 0 {
		t.Errorf("expected dirty_db to be wiped on restore, but it still exists")
	}

	// 7. Verify app_db.kv_store matches the exact snapshot state (2 rows, not 3)
	var rowCount int
	err = conn.QueryRowContext(ctx, "SELECT count() FROM app_db.kv_store").Scan(&rowCount)
	if err != nil {
		t.Fatalf("failed to count restored rows: %v", err)
	}
	if rowCount != 2 {
		t.Fatalf("expected 2 rows after restore, got %d", rowCount)
	}

	var alphaVal, betaVal int64
	if err := conn.QueryRowContext(ctx, "SELECT val FROM app_db.kv_store WHERE key = 'alpha'").Scan(&alphaVal); err != nil {
		t.Fatalf("failed to read 'alpha': %v", err)
	}
	if err := conn.QueryRowContext(ctx, "SELECT val FROM app_db.kv_store WHERE key = 'beta'").Scan(&betaVal); err != nil {
		t.Fatalf("failed to read 'beta': %v", err)
	}

	if alphaVal != 100 || betaVal != 200 {
		t.Errorf("unexpected restored values: alpha=%d, beta=%d", alphaVal, betaVal)
	}
}
