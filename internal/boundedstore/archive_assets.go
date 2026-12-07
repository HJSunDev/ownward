package boundedstore

import (
	"context"
	"database/sql"
)

// stripArchiveDerived strips all derived caches, transient queues, and non-asset
// purge history from a private backup/restore SQLite copy while preserving:
//   - Tier 1 (payloads / content_chunks): searchable_assets UNION (asset_originals JOIN searchable_assets)
//   - Tier 2 (explicit_links / lexical_*): strictly searchable_assets.payload ONLY,
//     recomputing lexical_stats from searchable_assets JOIN lexical_documents
//   - Completed whole-asset purge tombstones: purge_operations(scope='asset' AND state='completed') + purge_targets
func stripArchiveDerived(ctx context.Context, path string) error {
	c, e := sql.Open("sqlite", path)
	if e != nil {
		return e
	}
	defer c.Close()
	c.SetMaxOpenConns(1)
	if _, e = c.ExecContext(ctx, "PRAGMA secure_delete=ON; PRAGMA cache_size=-1024; PRAGMA temp_store=FILE; PRAGMA foreign_keys=OFF;"); e != nil {
		return e
	}
	for _, name := range []string{
		"vector_delta", "vector_members", "vector_filter_pages", "vector_blocks", "vectors",
		"organization_heads", "organization_headers", "organization_chunks", "dependencies",
		"organization_contexts", "graph_links", "graph_explicit", "graph_units", "graph_names",
		"organizations", "derived_reclaim", "controlled_copies",
		"invalidation_jobs", "derived_state", "generations", "organization_execution",
		"scrub_payloads", "reclaim_jobs", "staging_owners", "reclaim_estimates", "rebuild_state",
	} {
		var exists bool
		if err := c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", name).Scan(&exists); err == nil && exists {
			if _, e = c.ExecContext(ctx, "DELETE FROM "+name); e != nil {
				return e
			}
		}
	}
	for _, opt := range []string{"organization_publications", "organization_current"} {
		var exists bool
		if err := c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", opt).Scan(&exists); err == nil && exists {
			if _, e = c.ExecContext(ctx, "DELETE FROM "+opt); e != nil {
				return e
			}
		}
	}
	// Preserve ONLY completed whole-asset deletion tombstones (scope='asset' AND state='completed').
	for _, stmt := range []string{
		"DELETE FROM purge_targets WHERE operation NOT IN (SELECT id FROM purge_operations WHERE scope='asset' AND state='completed')",
		"DELETE FROM purge_operations WHERE NOT (scope='asset' AND state='completed')",
		"UPDATE purge_operations SET error=''",
	} {
		if _, e = c.ExecContext(ctx, stmt); e != nil {
			return e
		}
	}
	const tier2SearchablePayloadsSQL = "SELECT payload FROM searchable_assets"
	const tier1RetainedPayloadsSQL = "SELECT payload FROM searchable_assets UNION SELECT ao.payload FROM asset_originals ao JOIN searchable_assets sa ON sa.id=ao.asset"
	for _, stmt := range []string{
		"DELETE FROM asset_originals WHERE asset NOT IN (SELECT id FROM searchable_assets)",
		"DELETE FROM postings WHERE payload NOT IN (SELECT id FROM lexical_payload_ids WHERE payload IN (" + tier2SearchablePayloadsSQL + "))",
		"DELETE FROM lexical_payload_ids WHERE payload NOT IN (" + tier2SearchablePayloadsSQL + ")",
		"DELETE FROM lexical_documents WHERE payload NOT IN (" + tier2SearchablePayloadsSQL + ")",
		"DELETE FROM lexical_contexts WHERE payload NOT IN (" + tier2SearchablePayloadsSQL + ")",
		"DELETE FROM explicit_links WHERE payload NOT IN (" + tier2SearchablePayloadsSQL + ")",
		"DELETE FROM content_chunks WHERE payload NOT IN (" + tier1RetainedPayloadsSQL + ")",
		"DELETE FROM payloads WHERE id NOT IN (" + tier1RetainedPayloadsSQL + ")",
	} {
		if _, e = c.ExecContext(ctx, stmt); e != nil {
			return e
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
	if _, e = c.ExecContext(ctx, `DELETE FROM semantic_jobs; INSERT INTO semantic_jobs SELECT id,revision,'restored' FROM live_assets;`); e != nil {
		return e
	}
	if _, e = c.ExecContext(ctx, `INSERT INTO lexical_stats(singleton, documents, terms)
 SELECT 1, count(*), coalesce(sum(d.length), 0)
 FROM searchable_assets a JOIN lexical_documents d ON d.payload=a.payload
 ON CONFLICT(singleton) DO UPDATE SET documents=excluded.documents, terms=excluded.terms`); e != nil {
		return e
	}
	_, e = c.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE); VACUUM; PRAGMA wal_checkpoint(TRUNCATE);")
	return e
}
