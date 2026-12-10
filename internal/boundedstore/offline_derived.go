package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

// WithOfflineAuthority holds the deployment lock for the entire operation. This
// entry never runs ordinary business queries against an incompatible derived layout.
func WithOfflineAuthority(ctx context.Context, root string, target DataContract, budget *resourcebudget.Budget, run func(*Store, DeploymentInspection) error) (err error) {
	var inspection DeploymentInspection
	if _, err := os.Stat(filepath.Join(root, "storage.json")); err != nil {
		return err
	}
	store, err := OpenDeployment(ctx, root, DeploymentOptions{Options: Options{Budget: budget, authorityOnly: true, paused: true, PauseMaintenance: true},
		Assess: func(ins DeploymentInspection) error {
			inspection = ins
			_, err := AuthoritativeContract(ins, target)
			return err
		},
		Initialize: func(context.Context, *Store, string) error { return errors.New("缺少既有权威库") },
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	return run(store, inspection)
}

// projectPrivate records ownership before creating any temporary database bytes.
func (s *Store) projectPrivate(ctx context.Context, state string) (StorageSnapshot, error) {
	var out StorageSnapshot
	id, err := newID()
	if err != nil {
		return out, err
	}
	path, err := s.copyPath(id)
	if err != nil {
		return out, err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return out, err
	}
	err = s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
		if err := management(ctx, tx); err != nil {
			return err
		}
		var pending bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE state='cleaning')").Scan(&pending); err != nil {
			return err
		}
		if pending {
			return errors.New("擦除尚未完成")
		}
		var e error
		out.Stamp, e = readStoreStampWithTables(ctx, tx, map[string]bool{"access_header": true})
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO controlled_copies(id,epoch,state) VALUES(?,?,'building')", id, out.Stamp.AssetEpoch)
		return e
	})
	if err != nil {
		return out, err
	}
	if err = projectAuthority(ctx, s.path, path, s.budget); err == nil {
		err = s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "UPDATE controlled_copies SET state=? WHERE id=?", state, id)
			return e
		})
	}
	if err != nil {
		s.releaseTemporaryCopy(ctx, id, true)
		return out, err
	}
	out.Path = path
	return out, nil
}

func (s *Store) OfflineDerivedRebuild(ctx context.Context, action string, target DataContract, build func(*Store) error) (any, error) {
	if !s.authorityOnly {
		return nil, errors.New("派生布局替换需要离线独占")
	}
	s.copyMu.Lock()
	defer s.copyMu.Unlock()
	// Bind the reusable prepared candidate to the actual source and requested contract.
	stamp, err := readStoreStampWithTables(ctx, s.writer, map[string]bool{"access_header": true})
	if err != nil {
		return nil, err
	}
	state := fmt.Sprintf("derived-rebuild/%s/%d/%d/%d/%d", target.CompatibilityDigest(), stamp.AssetEpoch, stamp.ControlRevision, stamp.BusinessWriteSeq, stamp.DeletionEpoch)
	var id, oldState string
	err = s.writer.QueryRowContext(ctx, "SELECT id,state FROM controlled_copies WHERE state LIKE 'derived-rebuild/%' LIMIT 1").Scan(&id, &oldState)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if action == "status" {
		return map[string]any{"active": id != "" && oldState == state}, nil
	}
	if action == "cancel" {
		if id != "" {
			s.releaseTemporaryCopy(ctx, id, true)
		}
		return map[string]any{"cancelled": id != ""}, nil
	}
	if action != "run" || build == nil {
		return nil, errors.New("无效的离线重建请求")
	}
	if id != "" && oldState != state {
		s.releaseTemporaryCopy(ctx, id, true)
		id = ""
	}
	var path string
	if id == "" {
		snapshot, err := s.projectPrivate(ctx, state)
		if err != nil {
			return nil, err
		}
		path = snapshot.Path
		id = strings.TrimSuffix(filepath.Base(path), ".sqlite")
	} else {
		path, err = s.copyPath(id)
		if err != nil {
			return nil, err
		}
	}
	candidate, err := Open(ctx, path, Options{Budget: s.budget, paused: true, PauseMaintenance: true, lease: borrowedLock{}})
	if err != nil {
		return nil, err
	}
	// The candidate is private until all reconstruction and validation succeed.
	err = errors.Join(build(candidate), candidate.Close())
	if err != nil {
		return nil, err
	}
	if err = s.installDerived(ctx, path, target); err != nil {
		return nil, err
	}
	s.releaseTemporaryCopy(ctx, id, true)
	return map[string]any{"rebuilt": true}, nil
}

func (s *Store) installDerived(ctx context.Context, path string, target DataContract) (err error) {
	if _, err = s.writer.ExecContext(ctx, "ATTACH DATABASE ? AS built", readOnlySQLiteURI(path)); err != nil {
		return err
	}
	defer func() {
		_, e := s.writer.ExecContext(context.WithoutCancel(ctx), "DETACH DATABASE built")
		err = errors.Join(err, e)
	}()
	if _, err = s.writer.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return err
	}
	defer func() {
		_, e := s.writer.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys=ON")
		err = errors.Join(err, e)
	}()
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Active operational state is not derivable from assets. Keep valid runtime
	// tables intact; only an empty incompatible runtime table can be recreated.
	// Foreign runtime tables may contain non-reconstructible obligations. Do not
	// discard records whose meaning this executable cannot establish.
	var pending bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_operations WHERE state='cleaning')").Scan(&pending); err != nil {
		return err
	}
	if pending {
		return errors.New("擦除义务未关闭，不能切换派生布局")
	}
	// Replace definitions as well as tables. A previous view can still exist with
	// a different column set or visibility predicate.
	if _, err = tx.ExecContext(ctx, "DROP VIEW IF EXISTS main.live_assets; DROP VIEW IF EXISTS main.searchable_assets"); err != nil {
		return err
	}
	var rebuilt []sqliteTableContract
	for _, spec := range sqliteFormat1Tables {
		if authorityTable(spec.name) {
			continue
		}
		switch spec.name {
		case "delivery_leases", "delivery_lease_members", "reclaim_jobs", "staging_owners", "organization_execution":
			shapeErr := checkTableContractQueryer(ctx, tx, spec)
			if shapeErr == nil {
				continue
			}
			var issue structureIssueError
			if !errors.As(shapeErr, &issue) {
				return shapeErr
			}
			exists, e := tableExistsQueryer(ctx, tx, spec.name)
			if e != nil {
				return e
			}
			if exists {
				var nonempty bool
				if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM "+spec.name+")").Scan(&nonempty); e != nil {
					return e
				}
				if nonempty {
					return fmt.Errorf("运行态表 %s 仍含未核实义务，不能替换", spec.name)
				}
			}
		}
		if _, e := tx.ExecContext(ctx, "DROP TABLE IF EXISTS main."+spec.name); e != nil {
			return e
		}
		rebuilt = append(rebuilt, spec)
	}
	if _, err = tx.ExecContext(ctx, schema+originalsSchema+retrievalSchema+maintenanceSchema+organizationJobsSchema+compatSchema+deliveryLeaseSchema); err != nil {
		return err
	}
	for _, spec := range rebuilt {
		if spec.name == "receipt_assets" || spec.name == "reclaim_estimates" {
			continue
		}
		cols := strings.Join(spec.cols, ",")
		if _, err = tx.ExecContext(ctx, "INSERT OR REPLACE INTO main."+spec.name+"("+cols+") SELECT "+cols+" FROM built."+spec.name); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM staging_owners WHERE kind IN ('generation','organization','vector_block');
 INSERT OR IGNORE INTO receipt_assets(asset,system,principal,id) SELECT json_extract(item.value,'$.asset.id'),r.system,r.principal,r.id FROM operation_receipts r JOIN json_each(CAST(r.results AS TEXT)) item WHERE json_type(CAST(r.results AS TEXT))='array' AND coalesce(json_extract(item.value,'$.asset.id'),'')<>'';
 UPDATE store_meta SET value=(SELECT value FROM built.store_meta WHERE key='pub_seq') WHERE key='pub_seq';
 DELETE FROM reclaim_estimates;
 INSERT INTO reclaim_estimates(kind,id,bytes)
 SELECT 'payload',j.payload,coalesce((SELECT sum(length(c.bytes)) FROM content_chunks c WHERE c.payload=j.payload),0) FROM reclaim_jobs j
 UNION ALL
 SELECT 'organization',j.id,coalesce((SELECT length(h.data) FROM organization_headers h WHERE h.organization=CAST(j.id AS INTEGER)),0)
 +coalesce((SELECT sum(length(c.bytes)) FROM organization_chunks c WHERE c.organization=CAST(j.id AS INTEGER)),0)
 FROM derived_reclaim j WHERE j.kind='organization';
 UPDATE store_meta SET value=(SELECT coalesce(sum(bytes),0) FROM reclaim_estimates) WHERE key='reclaim_bytes';`); err != nil {
		return err
	}
	var mode string
	if err = tx.QueryRowContext(ctx, "SELECT value FROM built.store_compat WHERE key='derived_state_mode'").Scan(&mode); err != nil {
		return err
	}
	if err = writeStoreCompatTx(ctx, tx, target, mode); err != nil {
		return err
	}
	if err = verifySQLiteShape(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}
