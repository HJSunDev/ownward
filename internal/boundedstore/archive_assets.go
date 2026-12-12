package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

func readOnlySQLiteURI(path string) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	return u.String()
}

// projectAuthority builds a fresh current-format candidate from explicitly selected
// rows. A source schema is never installed or executed in the destination.
func projectAuthority(ctx context.Context, source, dest string, budget *resourcebudget.Budget) (err error) {
	if err := resourcebudget.CheckFree(dest, 64*uint64(resourcebudget.MiB)); err != nil {
		return err
	}
	fd, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = fd.Close(); err != nil {
		return err
	}
	src, err := sql.Open("sqlite", readOnlySQLiteURI(source))
	if err != nil {
		return err
	}
	defer src.Close()
	var integrity string
	if err = src.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return errors.New("备份源数据库未通过完整性核验")
	}
	var ins DeploymentInspection
	if err = inspectSQLiteOnce(ctx, readOnlySQLiteURI(source), &ins); err != nil {
		return err
	}
	if !ins.StructureValid || !ins.HasControl || !ins.HasAccessHeader {
		return fmt.Errorf("备份源权威结构无效：%s", ins.StructureIssue)
	}
	if ins.HasPendingPurge {
		return errors.New("擦除未完成")
	}
	lexical := true
	for _, spec := range sqliteFormat1Tables {
		if strings.HasPrefix(spec.name, "lexical_") || spec.name == "postings" {
			if e := checkTableContractQueryer(ctx, src, spec); e != nil {
				var shape structureIssueError
				if !errors.As(e, &shape) {
					return e
				}
				lexical = false
			}
		}
	}
	// A declared older derived contract may also change lexical meaning with identical columns.
	if old := ins.StoreCompat["derived_schema"]; old != "" && old != CurrentDerivedSchema {
		lexical = false
	}
	db, err := sql.Open("sqlite", dest)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	buildErr := func() error {
		conn, e := db.Conn(ctx)
		if e != nil {
			return e
		}
		defer conn.Close()
		if _, e = conn.ExecContext(ctx, "PRAGMA page_size=16384; PRAGMA auto_vacuum=INCREMENTAL; PRAGMA synchronous=FULL; PRAGMA temp_store=FILE; PRAGMA cache_size=-1024; PRAGMA foreign_keys=OFF; PRAGMA secure_delete=ON;"); e != nil {
			return e
		}
		if _, e = conn.ExecContext(ctx, "ATTACH DATABASE ? AS origin", readOnlySQLiteURI(source)); e != nil {
			return e
		}
		tx, e := conn.BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		if _, e = tx.ExecContext(ctx, schema+originalsSchema+retrievalSchema+maintenanceSchema+organizationJobsSchema+compatSchema+deliveryLeaseSchema); e != nil {
			return e
		}
		copyRows := func(name, where string) error {
			for _, spec := range sqliteFormat1Tables {
				if spec.name == name {
					cols := strings.Join(spec.cols, ",")
					_, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO main."+name+"("+cols+") SELECT "+cols+" FROM origin."+name+" AS s "+where)
					return err
				}
			}
			return fmt.Errorf("未知投影表 %s", name)
		}
		for _, r := range [][2]string{
			{"store_meta", "WHERE key IN ('format','instance_id','write_seq','business_write_seq','deletion_epoch','asset_epoch','operation_generation')"},
			{"store_compat", "WHERE key IN ('storage_format','asset_schema')"},
			{"storage_migration", ""}, {"authority_header", ""}, {"access_header", ""}, {"source_epochs", ""},
			{"purge_operations", "WHERE scope='asset' AND state='completed'"}, {"purge_targets", "WHERE operation IN (SELECT id FROM main.purge_operations)"},
			{"assets", "WHERE lifecycle_state IN (0,1) AND NOT EXISTS(SELECT 1 FROM main.purge_targets t WHERE t.asset=s.id)"},
			{"asset_originals", "WHERE asset IN (SELECT id FROM main.assets)"},
			{"payloads", "WHERE id IN (SELECT payload FROM main.assets UNION SELECT payload FROM main.asset_originals)"},
			{"content_chunks", "WHERE payload IN (SELECT id FROM main.payloads)"},
			{"explicit_links", "WHERE payload IN (SELECT payload FROM main.assets)"}, {"operation_receipts", ""},
		} {
			if e := copyRows(r[0], r[1]); e != nil {
				return fmt.Errorf("复制 %s 失败: %w", r[0], e)
			}
		}
		if _, e = tx.ExecContext(ctx, `UPDATE purge_operations SET error='';
UPDATE operation_receipts AS r SET results=CAST(json_set(CAST(r.results AS TEXT),'$.state','completed','$.targets',
 (SELECT json_group_array(json_set(t.value,'$.status','completed')) FROM json_each(CAST(r.results AS TEXT),'$.targets') t)) AS BLOB)
WHERE kind='ownward_purge' AND EXISTS(SELECT 1 FROM origin.purge_operations o WHERE o.id=json_extract(CAST(r.results AS TEXT),'$.operation_id') AND o.scope IN ('history','span_redact') AND o.state='completed');
DELETE FROM receipt_assets; DELETE FROM staging_owners;
INSERT OR REPLACE INTO store_compat VALUES('derived_state_mode','empty');
INSERT INTO semantic_jobs SELECT id,revision,'restored' FROM live_assets;`); e != nil {
			return e
		}
		if lexical {
			for _, name := range []string{"lexical_documents", "lexical_contexts", "lexical_payload_ids"} {
				if e := copyRows(name, "WHERE payload IN (SELECT payload FROM main.assets)"); e != nil {
					return e
				}
			}
			// 按主键顺序扫一遍，只复制保留的载荷。空目标的反向索引等装载完再建。
			if _, e := tx.ExecContext(ctx, `DROP INDEX main.postings_document;
INSERT INTO main.postings(term,payload,frequency)
 SELECT p.term,p.payload,p.frequency FROM origin.postings p
 CROSS JOIN main.lexical_payload_ids kept ON kept.id=p.payload ORDER BY p.term,p.payload;
`+postingsDocumentIndex); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, `INSERT OR REPLACE INTO lexical_stats SELECT 1,count(*),coalesce(sum(length),0) FROM lexical_documents`); e != nil {
				return e
			}
		}
		rows, e := tx.QueryContext(ctx, "PRAGMA main.foreign_key_check")
		if e != nil {
			return e
		}
		invalid := rows.Next()
		e = errors.Join(rows.Err(), rows.Close())
		if e != nil {
			return e
		}
		if invalid {
			return errors.New("权威投影包含悬空引用")
		}
		return tx.Commit()
	}()
	if err = errors.Join(buildErr, db.Close()); err != nil {
		return err
	}
	if !lexical {
		store, e := Open(ctx, dest, Options{Budget: budget, paused: true, lease: borrowedLock{}})
		if e != nil {
			return e
		}
		err = errors.Join(store.RebuildLexicalOnly(WithRebuildAccess(ctx)), store.Close())
		if err != nil {
			return err
		}
	}
	return nil
}

func stripArchiveDerived(ctx context.Context, path string, budget *resourcebudget.Budget) error {
	next := path + ".project"
	if _, err := os.Lstat(next); !errors.Is(err, os.ErrNotExist) {
		return errors.New("投影暂存位置已被占用")
	}
	defer func() {
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			_ = os.Remove(next + suffix)
		}
	}()
	if err := projectAuthority(ctx, path, next, budget); err != nil {
		return err
	}
	return replaceDurable(next, path)
}
