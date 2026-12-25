package chdb

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
)

type Snapshotter struct {
	dir  string
	conn *sql.DB
	log  *slog.Logger
}

func NewSQLSnapshotter(dir string, conn *sql.DB, log *slog.Logger) *Snapshotter {
	return &Snapshotter{
		dir:  dir,
		conn: conn,
		log:  log,
	}
}

// todo: add restore from snapshot (hm dejavu. make more streamline later [integrate more with etcd lib])

func (s *Snapshotter) SnapshotData(ctx context.Context) (string, error) { // todo: add error return; add ctx input.
	backupFilePath := s.dir + "/backup.tar.gz"
	s.log.Info(fmt.Sprintf("BACKING UP at %v", backupFilePath))

	_, err := s.conn.ExecContext(context.Background(), fmt.Sprintf("BACKUP ALL TO File('%v')", backupFilePath))
	if err != nil {
		s.log.Error(fmt.Sprintf("BACKING UP err: %v", err))
		return "", err
	}

	s.log.Info(fmt.Sprintf("BACKING UP FILE CREATED at %v", backupFilePath))

	return backupFilePath, nil
}

func (s *Snapshotter) LoadSnapshotData(ctx context.Context, path string) error {
	s.log.Info("RESTORING SNAPSHOT", "path", path)

	// 1. Find and drop all existing user databases (acts as a full database truncate)
	rows, err := s.conn.QueryContext(ctx, "SELECT name FROM system.databases WHERE name NOT IN ('system', 'information_schema', 'INFORMATION_SCHEMA')")
	if err != nil {
		return fmt.Errorf("failed to list databases: %w", err)
	}
	defer rows.Close()

	var dbs []string
	for rows.Next() {
		var db string
		if err := rows.Scan(&db); err != nil {
			return err
		}
		dbs = append(dbs, db)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, db := range dbs {
		// Using SYNC ensures the drop completes before RESTORE starts
		dropQuery := fmt.Sprintf("DROP DATABASE IF EXISTS `%s` SYNC", db)
		if _, err := s.conn.ExecContext(ctx, dropQuery); err != nil {
			return fmt.Errorf("failed to drop database %s: %w", db, err)
		}
	}

	// 2. Restore everything from the backup archive
	restoreQuery := fmt.Sprintf("RESTORE ALL FROM File('%s') SETTINGS allow_different_database_def = true;", path)
	if _, err := s.conn.ExecContext(ctx, restoreQuery); err != nil {
		s.log.Error("RESTORE failed", "err", err)
		return err
	}

	s.log.Info("SNAPSHOT RESTORED", "path", path)
	return nil
}
