package boundedstore

const maintenanceSchema = `
INSERT OR IGNORE INTO store_meta VALUES('run_epoch',0),('reclaim_bytes',0),('pub_seq',0);
CREATE TABLE IF NOT EXISTS staging_owners(kind TEXT NOT NULL,id TEXT NOT NULL,epoch INTEGER NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS staging_epoch ON staging_owners(epoch,kind,id);
CREATE TABLE IF NOT EXISTS reclaim_estimates(kind TEXT NOT NULL,id TEXT NOT NULL,bytes INTEGER NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS reclaim_estimate_insert AFTER INSERT ON reclaim_estimates BEGIN UPDATE store_meta SET value=value+NEW.bytes WHERE key='reclaim_bytes'; END;
CREATE TRIGGER IF NOT EXISTS reclaim_estimate_delete AFTER DELETE ON reclaim_estimates BEGIN UPDATE store_meta SET value=value-OLD.bytes WHERE key='reclaim_bytes'; END;
CREATE TRIGGER IF NOT EXISTS reclaim_estimate_update AFTER UPDATE ON reclaim_estimates BEGIN UPDATE store_meta SET value=value+NEW.bytes-OLD.bytes WHERE key='reclaim_bytes'; END;
CREATE TRIGGER IF NOT EXISTS payload_staging_size AFTER INSERT ON content_chunks BEGIN
 UPDATE payloads SET content_bytes=content_bytes+CASE WHEN NEW.part=0 THEN length(NEW.bytes) ELSE 0 END,details_bytes=details_bytes+CASE WHEN NEW.part=1 THEN length(NEW.bytes) ELSE 0 END WHERE id=NEW.payload AND state='staging';
END;
CREATE TRIGGER IF NOT EXISTS payload_reclaim_size AFTER INSERT ON reclaim_jobs BEGIN
 INSERT OR IGNORE INTO reclaim_estimates SELECT 'payload',NEW.payload,content_bytes+details_bytes FROM payloads WHERE id=NEW.payload;
END;
CREATE TRIGGER IF NOT EXISTS payload_reclaim_done AFTER DELETE ON reclaim_jobs BEGIN DELETE FROM reclaim_estimates WHERE kind='payload' AND id=OLD.payload; END;
CREATE TRIGGER IF NOT EXISTS payload_reclaim_progress AFTER DELETE ON content_chunks BEGIN UPDATE reclaim_estimates SET bytes=max(0,bytes-length(OLD.bytes)) WHERE kind='payload' AND id=OLD.payload; END;
CREATE TRIGGER IF NOT EXISTS derived_reclaim_size AFTER INSERT ON derived_reclaim WHEN NEW.kind='organization' BEGIN
 INSERT OR IGNORE INTO reclaim_estimates VALUES(
  NEW.kind,
  NEW.id,
  coalesce((SELECT length(data) FROM organization_headers WHERE organization=CAST(NEW.id AS INTEGER)),0)+
  coalesce((SELECT sum(length(bytes)) FROM organization_chunks WHERE organization=CAST(NEW.id AS INTEGER)),0)
 );
END;
CREATE TRIGGER IF NOT EXISTS derived_reclaim_done AFTER DELETE ON derived_reclaim BEGIN DELETE FROM reclaim_estimates WHERE kind=OLD.kind AND id=OLD.id; END;
CREATE TRIGGER IF NOT EXISTS derived_reclaim_progress AFTER DELETE ON organization_chunks BEGIN UPDATE reclaim_estimates SET bytes=max(0,bytes-length(OLD.bytes)) WHERE kind='organization' AND id=CAST(OLD.organization AS TEXT); END;
CREATE TRIGGER IF NOT EXISTS derived_reclaim_header_progress AFTER DELETE ON organization_headers BEGIN UPDATE reclaim_estimates SET bytes=max(0,bytes-length(OLD.data)) WHERE kind='organization' AND id=CAST(OLD.organization AS TEXT); END;
CREATE TRIGGER IF NOT EXISTS payload_stage_owner AFTER INSERT ON payloads WHEN NEW.state<>'published' BEGIN INSERT INTO staging_owners SELECT 'payload',NEW.id,value FROM store_meta WHERE key='run_epoch'; END;
CREATE TRIGGER IF NOT EXISTS payload_stage_published AFTER UPDATE OF state ON payloads WHEN NEW.state='published' BEGIN DELETE FROM staging_owners WHERE kind='payload' AND id=NEW.id; END;
CREATE TRIGGER IF NOT EXISTS organization_stage_owner AFTER INSERT ON organizations WHEN NEW.state<>'active' BEGIN INSERT INTO staging_owners SELECT 'organization',CAST(NEW.id AS TEXT),value FROM store_meta WHERE key='run_epoch'; END;
CREATE TRIGGER IF NOT EXISTS organization_stage_published AFTER UPDATE OF state ON organizations WHEN NEW.state='active' BEGIN DELETE FROM staging_owners WHERE kind='organization' AND id=CAST(NEW.id AS TEXT); END;
CREATE TRIGGER IF NOT EXISTS block_stage_owner AFTER INSERT ON vector_blocks WHEN NEW.state<>'active' BEGIN INSERT INTO staging_owners SELECT 'vector_block',CAST(NEW.id AS TEXT),value FROM store_meta WHERE key='run_epoch'; END;
CREATE TRIGGER IF NOT EXISTS block_stage_published AFTER UPDATE OF state ON vector_blocks WHEN NEW.state='active' BEGIN DELETE FROM staging_owners WHERE kind='vector_block' AND id=CAST(NEW.id AS TEXT); END;
CREATE TABLE IF NOT EXISTS invalidation_jobs(asset TEXT NOT NULL,revision INTEGER NOT NULL,snapshot TEXT NOT NULL,forget INTEGER NOT NULL,cursor INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(asset,revision,snapshot,forget)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS purge_operations(
 id TEXT PRIMARY KEY, principal TEXT NOT NULL,
 scope TEXT NOT NULL CHECK(scope IN ('asset','history','span_redact')),
 state TEXT NOT NULL CHECK(state IN ('cleaning','completed')),
 barrier_del_epoch INTEGER NOT NULL,
 started_at INTEGER NOT NULL, completed_at INTEGER NOT NULL DEFAULT 0,
 error TEXT NOT NULL DEFAULT '') WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS purge_ops_state ON purge_operations(state,started_at,id);
CREATE TABLE IF NOT EXISTS purge_targets(
 operation TEXT NOT NULL REFERENCES purge_operations(id),
 asset TEXT NOT NULL, revision INTEGER NOT NULL,
 barrier_source_epoch INTEGER NOT NULL DEFAULT 0,
 affected_versions INTEGER NOT NULL DEFAULT 0 CHECK(affected_versions BETWEEN 0 AND 3),
 PRIMARY KEY(operation,asset)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS purge_target_asset ON purge_targets(asset,operation);
CREATE TABLE IF NOT EXISTS scrub_payloads(
 operation TEXT NOT NULL REFERENCES purge_operations(id),
 payload TEXT NOT NULL REFERENCES payloads(id),
 reason TEXT NOT NULL,
 PRIMARY KEY(operation,payload)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS scrub_payloads_payload ON scrub_payloads(payload,operation);
CREATE VIEW IF NOT EXISTS live_assets AS
 SELECT a.* FROM assets a
 WHERE a.lifecycle_state=0
   AND NOT EXISTS(
     SELECT 1 FROM purge_targets t JOIN purge_operations o ON o.id=t.operation
     WHERE t.asset=a.id AND o.scope='asset' AND o.state IN ('cleaning','completed'));
CREATE VIEW IF NOT EXISTS searchable_assets AS
 SELECT a.* FROM assets a
 WHERE a.lifecycle_state IN (0,1)
   AND NOT EXISTS(
     SELECT 1 FROM purge_targets t JOIN purge_operations o ON o.id=t.operation
     WHERE t.asset=a.id AND o.scope='asset' AND o.state IN ('cleaning','completed'));
CREATE INDEX IF NOT EXISTS organization_state ON organizations(state,id) WHERE state<>'active';
CREATE INDEX IF NOT EXISTS block_state ON vector_blocks(state,id);
CREATE TABLE IF NOT EXISTS controlled_copies(id TEXT PRIMARY KEY,epoch INTEGER NOT NULL,state TEXT NOT NULL,temp_path TEXT,destination_path TEXT) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS organization_heads(gen_id INTEGER NOT NULL,asset TEXT NOT NULL,organization INTEGER NOT NULL,PRIMARY KEY(gen_id,asset)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS rebuild_state(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1),
 generation TEXT NOT NULL,
 source_generation TEXT NOT NULL,
 space TEXT NOT NULL,
 derived_schema TEXT NOT NULL,
 derived_layout INTEGER NOT NULL,
 kernel_generation TEXT NOT NULL,
 phase TEXT NOT NULL,
 cursor TEXT NOT NULL DEFAULT '',
 round INTEGER NOT NULL DEFAULT 0,
 updated_at INTEGER NOT NULL
);
`
