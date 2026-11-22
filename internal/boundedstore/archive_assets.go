package boundedstore

import (
	"context"
	"database/sql"
)

// Asset backups retain the authoritative originals and control decisions. The
// copied database is private; deleting caches here never changes the live store.
func stripArchiveDerived(ctx context.Context, path string) error {
	c, e := sql.Open("sqlite", path)
	if e != nil {
		return e
	}
	defer c.Close()
	c.SetMaxOpenConns(1)
	if _, e = c.ExecContext(ctx, "PRAGMA cache_size=-1024; PRAGMA temp_store=FILE; PRAGMA foreign_keys=OFF;"); e != nil {
		return e
	}
	for _, name := range []string{"vector_delta", "vector_members", "vector_filter_pages", "vector_blocks", "vectors", "organization_heads", "organization_headers", "organization_chunks", "dependencies", "organization_contexts", "graph_links", "graph_explicit", "graph_units", "graph_names", "navigation_cursors", "organizations", "derived_reclaim", "controlled_copies", "invalidation_jobs", "derived_state", "generations", "organization_execution"} {
		if _, e = c.ExecContext(ctx, "DELETE FROM "+name); e != nil {
			return e
		}
	}
	for _, opt := range []string{"organization_publications", "organization_current", "rebuild_state", "upgrade_sessions", "upgrade_progress", "precomputed_vectors"} {
		var exists bool
		if err := c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", opt).Scan(&exists); err == nil && exists {
			if _, e = c.ExecContext(ctx, "DELETE FROM "+opt); e != nil {
				return e
			}
		}
	}
	var seqExists bool
	if err := c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='sqlite_sequence')").Scan(&seqExists); err == nil && seqExists {
		if _, e = c.ExecContext(ctx, "DELETE FROM sqlite_sequence WHERE name IN ('generations','organizations','vector_blocks')"); e != nil {
			return e
		}
	}
	if _, e = c.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS store_compat(key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;
 INSERT INTO store_compat(key,value) VALUES('derived_state_mode','empty') ON CONFLICT(key) DO UPDATE SET value='empty';
 DELETE FROM store_compat WHERE key IN ('derived_schema','derived_layout','vector_capability');
 UPDATE store_meta SET value=0 WHERE key='pub_seq';`); e != nil {
		return e
	}
	if _, e = c.ExecContext(ctx, `DELETE FROM staging_owners WHERE kind!='payload'; DELETE FROM reclaim_estimates WHERE kind!='payload'; DELETE FROM semantic_jobs; INSERT INTO semantic_jobs SELECT id,revision,'restored' FROM live_assets;`); e != nil {
		return e
	}
	_, e = c.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE); VACUUM; PRAGMA wal_checkpoint(TRUNCATE);")
	return e
}
