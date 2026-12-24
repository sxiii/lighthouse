// Package db opens the SQLite database (WAL mode) and runs migrations.
package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite" // pure-Go driver, no CGO
)

// Open creates (or opens) the database at path with WAL enabled and
// applies the schema.
func Open(path string) (*sql.DB, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("db: create dir: %w", err)
		}
	}
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("db: open: %w", err)
	}
	d.SetMaxOpenConns(1) // sqlite: serialize writes
	if err := d.Ping(); err != nil {
		return nil, fmt.Errorf("db: ping: %w", err)
	}
	if _, err := d.Exec(schema); err != nil {
		return nil, fmt.Errorf("db: migrate: %w", err)
	}
	return d, nil
}

const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	id_hash   BLOB PRIMARY KEY,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS discovery_cache (
	source     TEXT PRIMARY KEY,
	payload    TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS access_tokens (
	token_hash    TEXT PRIMARY KEY,
	label         TEXT NOT NULL DEFAULT '',
	scope_node_ids TEXT NOT NULL DEFAULT '',
	expires_at    INTEGER
);
`
