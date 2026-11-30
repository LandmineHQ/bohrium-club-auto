package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestOpenMigratesLegacyUsageTable is a boot-blocking regression guard: a database created
// before the error-provenance columns existed must still open, because the gateway usage
// table already exists and only gains those columns through ALTER TABLE.
func TestOpenMigratesLegacyUsageTable(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "bohrium.db")

	// Minimal pre-error-provenance shape: the columns the surviving DDL indexes reference,
	// and none of the columns that are added by migrations.
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	const legacyDDL = `
CREATE TABLE gateway_usage_logs (
    id                TEXT PRIMARY KEY,
    created_at        INTEGER NOT NULL,
    api_key_id        TEXT NOT NULL DEFAULT '',
    api_key_name      TEXT NOT NULL DEFAULT '',
    account_id        TEXT NOT NULL DEFAULT '',
    account_label     TEXT NOT NULL DEFAULT '',
    model             TEXT NOT NULL DEFAULT '',
    endpoint          TEXT NOT NULL DEFAULT '',
    upstream_api      TEXT NOT NULL DEFAULT '',
    routing_mode      TEXT NOT NULL DEFAULT '',
    stream            INTEGER NOT NULL DEFAULT 0,
    status            INTEGER NOT NULL DEFAULT 0,
    duration_ms       INTEGER NOT NULL DEFAULT 0,
    prompt_tokens     INTEGER NOT NULL DEFAULT 0,
    completion_tokens INTEGER NOT NULL DEFAULT 0,
    reasoning_tokens  INTEGER NOT NULL DEFAULT 0,
    cached_tokens     INTEGER NOT NULL DEFAULT 0,
    total_tokens      INTEGER NOT NULL DEFAULT 0,
    error             TEXT NOT NULL DEFAULT ''
);
INSERT INTO gateway_usage_logs (id, created_at, model, status) VALUES ('legacy-1', 1, 'dsflash-high', 200);
`
	if _, err := raw.Exec(legacyDDL); err != nil {
		_ = raw.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := Open(dataDir)
	if err != nil {
		t.Fatalf("Open must migrate a legacy usage table: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for _, col := range []string{"error_origin", "error_stage", "error_code", "upstream_status", "request_group", "counted"} {
		rows, qErr := st.db.Query(`PRAGMA table_info(gateway_usage_logs)`)
		if qErr != nil {
			t.Fatalf("table_info: %v", qErr)
		}
		found := false
		for rows.Next() {
			var (
				cid       int
				name, typ string
				notnull   int
				dflt      any
				pk        int
			)
			if rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk) == nil && name == col {
				found = true
			}
		}
		_ = rows.Close()
		if !found {
			t.Fatalf("column %q missing after migration", col)
		}
	}

	idxRows, err := st.db.Query(`PRAGMA index_list(gateway_usage_logs)`)
	if err != nil {
		t.Fatalf("index_list: %v", err)
	}
	defer idxRows.Close()
	indexes := map[string]bool{}
	for idxRows.Next() {
		var (
			seq     int
			name    string
			unique  int
			origin  string
			partial int
		)
		if idxRows.Scan(&seq, &name, &unique, &origin, &partial) == nil {
			indexes[name] = true
		}
	}
	for _, want := range []string{"idx_usage_origin_created", "idx_usage_code_created"} {
		if !indexes[want] {
			t.Fatalf("index %q missing after migration: %v", want, indexes)
		}
	}

	// The legacy row must survive, and the new columns must read as their defaults.
	recs := st.RecentGatewayUsage(10)
	if len(recs) != 1 || recs[0].ID != "legacy-1" {
		t.Fatalf("legacy row lost during migration: %+v", recs)
	}
	if recs[0].ErrorOrigin != "" || recs[0].ErrorCode != "" {
		t.Fatalf("migrated columns should default to empty: %+v", recs[0])
	}
}
