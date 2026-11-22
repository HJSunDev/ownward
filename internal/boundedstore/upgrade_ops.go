package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
)

// ManifestDiffItem is one bounded entry returned by ManifestDiffPage for
// Regime B online delta pre-warming (deterministic paginated diff).
type ManifestDiffItem struct {
	AssetID       string `json:"asset_id"`
	Revision      uint64 `json:"revision"`
	PayloadDigest string `json:"payload_digest"`
	OrgSnapshot   string `json:"org_snapshot"`
	OrgStatus     string `json:"org_status"`
	OrgValid      bool   `json:"org_valid"`
	ContentBytes  int64  `json:"content_bytes"`
}

// ManifestDiffPage returns up to limit (max 512) live assets after cursor with
// their current payload digest, active organization snapshot/status, and
// recursive dependency validity (organizationInputsCurrent).
func (s *Store) ManifestDiffPage(ctx context.Context, cursor string, limit int) ([]ManifestDiffItem, string, uint64, error) {
	if limit < 1 || limit > 512 {
		limit = 512
	}
	var items []ManifestDiffItem
	var next string
	var writeSeq uint64
	err := s.view(ctx, func(q queryer) error {
		var ws int64
		if e := q.QueryRowContext(ctx, "SELECT coalesce((SELECT value FROM store_meta WHERE key='write_seq'),0)").Scan(&ws); e != nil {
			return e
		}
		writeSeq = uint64(ws)
		var activeGenSeq int64
		_ = q.QueryRowContext(ctx, "SELECT g.seq FROM derived_state d JOIN generations g ON g.id=d.generation WHERE d.singleton=1").Scan(&activeGenSeq)

		rows, e := q.QueryContext(ctx, `SELECT a.id,a.revision,p.digest,p.content_bytes,coalesce(o.id,0),coalesce(o.snapshot,''),coalesce(o.status,'')
 FROM live_assets a
 JOIN payloads p ON p.id=a.payload
 LEFT JOIN organizations o ON o.gen_id=? AND o.asset=a.id AND o.state='active'
 WHERE a.deleted=0 AND a.id>?
 ORDER BY a.id LIMIT ?`, activeGenSeq, cursor, limit+1)
		if e != nil {
			return e
		}
		type rowItem struct {
			item  ManifestDiffItem
			orgID int64
		}
		var raw []rowItem
		for rows.Next() {
			var r rowItem
			if e = rows.Scan(&r.item.AssetID, &r.item.Revision, &r.item.PayloadDigest, &r.item.ContentBytes, &r.orgID, &r.item.OrgSnapshot, &r.item.OrgStatus); e != nil {
				rows.Close()
				return e
			}
			raw = append(raw, r)
		}
		if e = rows.Err(); e != nil {
			rows.Close()
			return e
		}
		rows.Close()

		if len(raw) > limit {
			next = raw[limit-1].item.AssetID
			raw = raw[:limit]
		}
		for i := range raw {
			if raw[i].orgID > 0 {
				valid, vErr := organizationInputsCurrent(ctx, q, raw[i].orgID)
				if vErr != nil {
					return vErr
				}
				raw[i].item.OrgValid = valid
			}
			items = append(items, raw[i].item)
		}
		return nil
	})
	return items, next, writeSeq, err
}

// EmbeddingInput carries the strictly bounded representation input for a live
// asset so online pre-warming and normal rebuild execute identical embedding
// rules without reading arbitrary-size raw payloads.
type EmbeddingInput struct {
	Eligible     bool               `json:"eligible"`
	HasSemantic  bool               `json:"has_semantic"`
	Analysis     semantics.Analysis `json:"analysis,omitempty"`
	OrgSnapshot  string             `json:"org_snapshot,omitempty"`
	RawShortText string             `json:"raw_short_text,omitempty"`
	ContentBytes int64              `json:"content_bytes"`
}

// ReadEmbeddingInput returns the bounded canonical embedding input for
// (assetID, revision):
//   - If the active generation holds a valid, recursively-current semantic
//     result for this exact revision, returns its bounded Analysis without
//     reading raw payload bytes.
//   - Otherwise, if ContentBytes <= maxRawBytes, reads at most maxRawBytes of
//     raw text via io.LimitReader.
//   - Otherwise (long asset awaiting semantic organization), returns
//     Eligible=false without reading any payload bytes.
func (s *Store) ReadEmbeddingInput(ctx context.Context, assetID string, revision uint64, maxRawBytes int64) (EmbeddingInput, error) {
	if maxRawBytes <= 0 {
		return EmbeddingInput{}, errors.New("原始文本读取上限无效")
	}
	var contentBytes int64
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT p.content_bytes FROM live_assets a JOIN payloads p ON p.id=a.payload WHERE a.id=? AND a.revision=? AND a.deleted=0", assetID, revision).Scan(&contentBytes)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return EmbeddingInput{}, ErrNotFound
	}
	if err != nil {
		return EmbeddingInput{}, err
	}

	out := EmbeddingInput{ContentBytes: contentBytes}
	activeGen, _, gErr := s.Generation(ctx)
	if gErr == nil && activeGen != "" {
		if org, oErr := s.CurrentOrganization(ctx, activeGen, assetID); oErr == nil && org.Revision == revision {
			out.OrgSnapshot = org.Snapshot
			if hdr, hErr := s.RecordHeader(ctx, org); hErr == nil && hdr.HasSemanticResult() {
				out.Eligible = true
				out.HasSemantic = true
				out.Analysis = hdr.Analysis
				return out, nil
			}
		}
	}

	if contentBytes > maxRawBytes {
		return out, nil
	}
	reader, err := s.OpenContent(ctx, assetID, revision)
	if err != nil {
		return EmbeddingInput{}, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(reader, maxRawBytes+1))
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return EmbeddingInput{}, err
	}
	if int64(len(raw)) > maxRawBytes {
		return out, nil
	}
	out.Eligible = true
	out.RawShortText = string(raw)
	return out, nil
}

// PutPrecomputedVector caches an exact normalized vector keyed by
// (asset, revision, payload_digest, org_snapshot, space) for Regime B pre-warm
// and quiescent harvest.
func (s *Store) PutPrecomputedVector(ctx context.Context, asset string, revision uint64, payloadDigest, orgSnapshot, space string, values []float32) error {
	if len(values) != vectorDimensions {
		return fmt.Errorf("预计算向量维度 %d 与存储维度 %d 不符", len(values), vectorDimensions)
	}
	norm := normalizeVector(values)
	raw := make([]byte, vectorDimensions*4)
	for i, v := range norm {
		binary.LittleEndian.PutUint32(raw[i*4:], math.Float32bits(v))
	}
	digest := sha256.Sum256(raw)
	encoded := encodeVectorBytes(raw)
	return s.write(withBookkeepingSeq(ctx), func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO precomputed_vectors(asset,revision,payload_digest,org_snapshot,space,dimensions,data,digest)
 VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(asset,revision,payload_digest,org_snapshot,space) DO UPDATE SET dimensions=excluded.dimensions,data=excluded.data,digest=excluded.digest`,
			asset, revision, payloadDigest, orgSnapshot, space, vectorDimensions, encoded, digest[:])
		return e
	})
}

// LookupPrecomputedVector returns a verified cached vector matching exact
// asset provenance for space, or (nil, false, nil) if absent.
func (s *Store) LookupPrecomputedVector(ctx context.Context, asset string, revision uint64, payloadDigest, orgSnapshot, space string) ([]float32, bool, error) {
	var data, digest []byte
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, `SELECT data,digest FROM precomputed_vectors WHERE asset=? AND revision=? AND payload_digest=? AND org_snapshot=? AND space=?`,
			asset, revision, payloadDigest, orgSnapshot, space).Scan(&data, &digest)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	vec, err := decodeVector(data, digest)
	if err != nil {
		return nil, false, err
	}
	return vec, true, nil
}

// PayloadDigest returns the stored payload digest for a live asset revision.
func (s *Store) PayloadDigest(ctx context.Context, asset string, revision uint64) (string, error) {
	var digest string
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT p.digest FROM live_assets a JOIN payloads p ON p.id=a.payload WHERE a.id=? AND a.revision=? AND a.deleted=0", asset, revision).Scan(&digest)
	})
	return digest, err
}

// HarvestPrecomputedVectors opens prebuiltDBPath strictly read-only under a
// bounded cache and harvests exact targetSpace vectors ONLY for assets still
// live in s with identical (asset, revision, payload_digest, org_snapshot).
// Forgotten, deleted, or modified assets are strictly skipped.
func (s *Store) HarvestPrecomputedVectors(ctx context.Context, prebuiltDBPath, targetSpace string) (int, error) {
	slash := filepath.ToSlash(prebuiltDBPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return 0, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, "PRAGMA query_only=ON; PRAGMA mmap_size=0; PRAGMA cache_size=-512; PRAGMA temp_store=FILE;"); err != nil {
		return 0, err
	}

	var prebuiltFormat int
	_ = conn.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&prebuiltFormat)
	var prebuiltGen, prebuiltSpace string
	var prebuiltGenSeq int64
	_ = conn.QueryRowContext(ctx, "SELECT generation FROM derived_state WHERE singleton=1").Scan(&prebuiltGen)
	if prebuiltFormat >= 7 && prebuiltGen != "" {
		_ = conn.QueryRowContext(ctx, "SELECT seq,space FROM generations WHERE id=?", prebuiltGen).Scan(&prebuiltGenSeq, &prebuiltSpace)
	}

	harvested := 0
	cursor := ""
	for {
		page, err := s.ScanAssets(ctx, cursor, 64*1024)
		if err != nil {
			return harvested, err
		}
		if err := s.CheckRuntimeDiskFloor(); err != nil {
			return harvested, err
		}
		activeGen, _, _ := s.Generation(ctx)
		for _, m := range page.Items {
			payloadDigest, err := s.PayloadDigest(ctx, m.ID, m.Revision)
			if err != nil {
				continue
			}
			orgSnap := ""
			if activeGen != "" {
				if v, err := s.CurrentOrganization(ctx, activeGen, m.ID); err == nil {
					orgSnap = v.Snapshot
				}
			}
			var data, digest []byte
			var dims int
			// 1) Try precomputed_vectors cache in prebuilt DB first.
			found := false
			qErr := conn.QueryRowContext(ctx, `SELECT dimensions,data,digest FROM precomputed_vectors WHERE asset=? AND revision=? AND payload_digest=? AND org_snapshot=? AND space=?`,
				m.ID, m.Revision, payloadDigest, orgSnap, targetSpace).Scan(&dims, &data, &digest)
			if qErr == nil {
				found = true
			}
			// 2) Fall back to active generation vectors in prebuilt DB matching exact (asset, revision, payload_digest, org_snapshot, targetSpace).
			if !found && prebuiltGen != "" {
				if prebuiltFormat >= 7 {
					if prebuiltGenSeq > 0 && prebuiltSpace == targetSpace {
						qErr = conn.QueryRowContext(ctx, `SELECT ?,v.data,v.digest
 FROM organizations o
 JOIN vectors v ON v.organization=o.id
 JOIN assets a ON a.id=o.asset AND a.revision=o.revision AND a.deleted=0
 JOIN payloads p ON p.id=a.payload
 WHERE o.gen_id=? AND o.asset=? AND o.state='active' AND o.revision=? AND p.digest=? AND o.snapshot=?`,
							vectorDimensions, prebuiltGenSeq, m.ID, m.Revision, payloadDigest, orgSnap).Scan(&dims, &data, &digest)
						if qErr == nil {
							found = true
						}
					}
				} else {
					qErr = conn.QueryRowContext(ctx, `SELECT v.dimensions,v.data,v.digest
 FROM organization_current c
 JOIN organizations o ON o.id=c.organization
 JOIN vectors v ON v.organization=o.id
 JOIN assets a ON a.id=o.asset AND a.revision=o.revision AND a.deleted=0
 JOIN payloads p ON p.id=a.payload
 WHERE c.generation=? AND c.asset=? AND o.revision=? AND p.digest=? AND o.snapshot=? AND v.space=?`,
						prebuiltGen, m.ID, m.Revision, payloadDigest, orgSnap, targetSpace).Scan(&dims, &data, &digest)
					if qErr == nil {
						found = true
					}
				}
			}
			if !found || dims != vectorDimensions {
				continue
			}
			vec, decErr := decodeVector(data, digest)
			if decErr != nil {
				continue
			}
			if err := s.PutPrecomputedVector(ctx, m.ID, m.Revision, payloadDigest, orgSnap, targetSpace, vec); err != nil {
				return harvested, err
			}
			harvested++
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	return harvested, nil
}

// RelabelVectorSpace atomically updates vector space labels across generations,
// vector_blocks, and vector_delta for a verified CompatibleSpace upgrade, and
// updates any explicit-space compact organization_headers in bounded batches
// with resumable upgrade_progress checkpoints (zero re-embedding, zero chunk I/O).
func (s *Store) RelabelVectorSpace(ctx context.Context, oldSpace, targetSpace string) error {
	if oldSpace == "" || targetSpace == "" {
		return errors.New("空间重标参数无效")
	}
	if oldSpace == targetSpace {
		return nil
	}
	var doneVal string
	if err := s.view(ctx, func(q queryer) error {
		e := q.QueryRowContext(ctx, "SELECT value FROM upgrade_progress WHERE key='relabel_done'").Scan(&doneVal)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		return e
	}); err != nil {
		return err
	}
	if doneVal == targetSpace {
		return nil
	}

	// Step 1: Atomic SQLite table relabel for generations, vector_blocks, and vector_delta.
	// Note: vectors no longer duplicates space, vectorHeader binary format & vectors.digest
	// do not embed space string, and organization_chunks contains only analysis.organization.
	if err := s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		for _, stmt := range []string{
			"UPDATE generations SET space=? WHERE space=?",
			"UPDATE vector_blocks SET space=? WHERE space=?",
			"UPDATE vector_delta SET space=? WHERE space=?",
		} {
			if _, e := tx.ExecContext(ctx, stmt, targetSpace, oldSpace); e != nil {
				return e
			}
		}
		return nil
	}); err != nil {
		return err
	}

	// Step 2: Resumable bounded scan of organization_headers for any explicit
	// embedding_space override (records using UseGenSpace inherit generations.space automatically).
	var cursor int64
	_ = s.view(ctx, func(q queryer) error {
		var curStr string
		if q.QueryRowContext(ctx, "SELECT value FROM upgrade_progress WHERE key='relabel_cursor'").Scan(&curStr) == nil {
			if v, pErr := parseIntID(curStr); pErr == nil {
				cursor = v
			}
		}
		return nil
	})
	for {
		if err := s.CheckRuntimeDiskFloor(); err != nil {
			return err
		}
		type hdrRow struct {
			orgID    int64
			genSpace string
			blob     []byte
		}
		var batch []hdrRow
		if err := s.view(ctx, func(q queryer) error {
			rows, e := q.QueryContext(ctx, `SELECT o.id,g.space,h.data
 FROM organizations o
 JOIN generations g ON g.seq=o.gen_id
 JOIN organization_headers h ON h.organization=o.id
 WHERE o.state<>'retired' AND o.id>?
 ORDER BY o.id LIMIT 64`, cursor)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var r hdrRow
				if e = rows.Scan(&r.orgID, &r.genSpace, &r.blob); e != nil {
					return e
				}
				batch = append(batch, r)
			}
			return rows.Err()
		}); err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		type hdrUpdate struct {
			orgID int64
			blob  []byte
		}
		var updates []hdrUpdate
		for _, r := range batch {
			ch, err := decodeCompactHeaderBlob(r.blob)
			if err != nil {
				return err
			}
			if !ch.UseGenSpace && ch.ExplicitSpace == oldSpace {
				rec := reconstructHeaderRecord(ch, "", 0, "", "", r.genSpace)
				rec.EmbeddingSpace = targetSpace
				orgSchema := ch.OrgSchema
				newBlob, err := encodeCompactHeader(rec, r.genSpace, ch.HasOrg, orgSchema)
				if err != nil {
					return err
				}
				updates = append(updates, hdrUpdate{orgID: r.orgID, blob: newBlob})
			}
		}
		cursor = batch[len(batch)-1].orgID
		if err := s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
			for _, u := range updates {
				if _, e := tx.ExecContext(ctx, "UPDATE organization_headers SET data=? WHERE organization=?", u.blob, u.orgID); e != nil {
					return e
				}
			}
			_, e := tx.ExecContext(ctx, "INSERT INTO upgrade_progress(key,value) VALUES('relabel_cursor',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", formatIntID(cursor))
			return e
		}); err != nil {
			return err
		}
	}

	return s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "INSERT INTO upgrade_progress(key,value) VALUES('relabel_done',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", targetSpace)
		return e
	})
}

// ClearUpgradeSessionInStore removes a cancelled/failed/rolled-back Regime B
// session row from a quiescent source store under the caller's exclusive
// deployment locks. Phase 1 uses native SQLite read-only inspection (immutable=1
// only when quiescent with no WAL/rollback journal; native mode=ro when a WAL or
// rollback journal is present) BEFORE any writable handle can touch the database.
// If native SQLite requires exclusive log recovery (ErrNeedsExclusiveRecovery) or
// encounters persistent BUSY, it returns that error without modifying main DB or logs.
func ClearUpgradeSessionInStore(ctx context.Context, dbPath, sessionID string, _ *resourcebudget.Budget) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	if !filepath.IsAbs(dbPath) {
		return errors.New("数据库路径必须为绝对路径")
	}
	storeID := filepath.Base(filepath.Dir(dbPath))
	if !validStoreID(storeID) {
		return errors.New("源存储副本身份无效")
	}
	if _, err := os.Stat(dbPath); err != nil {
		return err
	}

	// Phase 1: Native SQLite read-only verification — zero writes, zero WAL checkpoint/truncate.
	sessionExists, isWAL, err := inspectQuiescentSessionCleanupReadOnly(ctx, dbPath, storeID, sessionID)
	if err != nil {
		return err
	}
	if !sessionExists {
		return nil
	}

	// Phase 2: Identity and target session presence are confirmed.
	return deleteUpgradeSessionWritable(ctx, dbPath, storeID, sessionID, isWAL)
}

// PrepareTakeoverStoreUnderJournal verifies and prepares takeoverID BEFORE any
// caller switches storage.json, restores entrypoints, or deletes the currently
// active store copy (protectedCurrentID):
//  1. Performs native SQLite read-only structural + storage_migration(id==takeoverID, activated==1)
//     inspection on stores/<takeoverID>/ownward.sqlite.
//  2. If native mode=ro reports ErrNeedsExclusiveRecovery (hot rollback journal or
//     unindexed WAL), allocates and persists a controlled probe copy in j.Copies,
//     lets native SQLite recover the probe copy to verify structural & store identity,
//     destroys the probe copy, and fails closed if verification failed (leaving both
//     protectedCurrentID and stores/<takeoverID> untouched).
//  3. Once takeoverID identity is proven, recovers any pending log on stores/<takeoverID>
//     under caller-held L3, clears j.SessionID if applicable, and re-verifies clean
//     read-only openability before returning nil.
func PrepareTakeoverStoreUnderJournal(ctx context.Context, dataDir, protectedCurrentID, takeoverID string, j *UpgradeJournal, budget *resourcebudget.Budget) error {
	if !validStoreID(takeoverID) {
		return errors.New("接管目标存储身份无效")
	}
	if j != nil && takeoverID == j.SourceID && j.RollbackSourceState == RollbackStateDeleted {
		return fmt.Errorf("回退源 %s 已标记删除，拒绝回写指针或删除当前副本", takeoverID)
	}
	needSessionClear := j != nil && strings.TrimSpace(j.SessionID) != "" && takeoverID == j.SourceID
	takeoverDB := filepath.Join(dataDir, "stores", takeoverID, "ownward.sqlite")

	_, insErr := InspectStoreCopy(ctx, dataDir, takeoverID)
	if insErr == nil {
		if needSessionClear {
			if err := ClearUpgradeSessionInStore(ctx, takeoverDB, j.SessionID, budget); err != nil {
				return err
			}
		}
		_, postErr := InspectStoreCopy(ctx, dataDir, takeoverID)
		return postErr
	}
	if !errors.Is(insErr, ErrNeedsExclusiveRecovery) {
		return fmt.Errorf("回退目标库 %s 缺失或不可用，拒绝回写指针或删除当前副本: %w", takeoverID, insErr)
	}
	if j == nil {
		return insErr
	}

	if fsErr := CheckUpgradeFreeSpace(dataDir, takeoverID, 1.0, UpgradeModeExclusiveLegacy, false); fsErr != nil {
		return fsErr
	}
	probeID, idErr := newID()
	if idErr != nil {
		return idErr
	}
	if rErr := j.RegisterCopy(UpgradeCopy{
		ID:    probeID,
		Role:  CopyRoleCandidate,
		State: CopyStateAllocated,
	}); rErr != nil {
		return rErr
	}
	if wErr := WriteUpgradeJournal(dataDir, *j); wErr != nil {
		return wErr
	}
	guardID := protectedCurrentID
	if !validStoreID(guardID) {
		guardID = takeoverID
	}
	cleanupProbe := func() error {
		j.SetCopyState(probeID, CopyStateDeleting)
		if e := WriteUpgradeJournal(dataDir, *j); e != nil {
			return e
		}
		if e := DeleteStoreCopyDir(dataDir, guardID, probeID); e != nil {
			return e
		}
		j.RemoveCopyEntry(probeID)
		return WriteUpgradeJournal(dataDir, *j)
	}

	probeDir := filepath.Join(dataDir, "stores", probeID)
	if mkErr := os.MkdirAll(probeDir, 0o700); mkErr != nil {
		_ = cleanupProbe()
		return mkErr
	}
	probeDB := filepath.Join(probeDir, "ownward.sqlite")
	for _, ext := range []string{"", "-wal", "-journal"} {
		if _, sErr := os.Stat(takeoverDB + ext); errors.Is(sErr, os.ErrNotExist) {
			continue
		} else if sErr != nil {
			_ = cleanupProbe()
			return sErr
		}
		if cErr := copyFileSynced(ctx, takeoverDB+ext, probeDB+ext); cErr != nil {
			_ = cleanupProbe()
			return cErr
		}
	}

	var isWAL bool
	verifyProbe := func() error {
		probeRW, oErr := sql.Open("sqlite", probeDB)
		if oErr != nil {
			return oErr
		}
		defer probeRW.Close()
		probeRW.SetMaxOpenConns(1)
		conn, cErr := probeRW.Conn(ctx)
		if cErr != nil {
			return cErr
		}
		defer conn.Close()
		if _, e := conn.ExecContext(ctx, "PRAGMA query_only=ON; PRAGMA temp_store=FILE; PRAGMA mmap_size=0; PRAGMA cache_size=-512; PRAGMA busy_timeout=1000;"); e != nil {
			return e
		}
		var jm string
		if e := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&jm); e != nil {
			return e
		}
		isWAL = strings.EqualFold(jm, "wal")
		tx, tErr := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if tErr != nil {
			return tErr
		}
		defer tx.Rollback()
		probeIns := DeploymentInspection{
			Root:    dataDir,
			Kind:    DeploymentSQLite,
			StoreID: takeoverID,
		}
		if e := populateInspectionFromQueryer(ctx, tx, &probeIns); e != nil {
			return e
		}
		if !probeIns.StructureValid {
			if probeIns.StructureIssue != "" {
				return errors.New(probeIns.StructureIssue)
			}
			return fmt.Errorf("存储副本 %s 结构无效", takeoverID)
		}
		if needSessionClear {
			if probeIns.SQLiteFormat < MinSQLiteFormat {
				return fmt.Errorf("数据库格式 %d 不支持在线升级会话清理", probeIns.SQLiteFormat)
			}
			hasSess, sErr := tableExistsQueryer(ctx, tx, "upgrade_sessions")
			if sErr != nil {
				return sErr
			}
			if !hasSess {
				return errors.New("源存储缺少 upgrade_sessions 会话表")
			}
		}
		return nil
	}
	vErr := verifyProbe()
	cErr := cleanupProbe()
	if vErr != nil {
		return vErr
	}
	if cErr != nil {
		return cErr
	}

	if needSessionClear {
		if err := deleteUpgradeSessionWritable(ctx, takeoverDB, takeoverID, j.SessionID, isWAL); err != nil {
			return err
		}
	} else {
		if err := recoverVerifiedStoreWritable(ctx, takeoverDB, takeoverID, isWAL); err != nil {
			return err
		}
	}
	_, postErr := InspectStoreCopy(ctx, dataDir, takeoverID)
	return postErr
}

func recoverVerifiedStoreWritable(ctx context.Context, dbPath, storeID string, isWAL bool) error {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous=FULL; PRAGMA foreign_keys=ON; PRAGMA temp_store=FILE; PRAGMA mmap_size=0; PRAGMA cache_size=-512; PRAGMA busy_timeout=1000;"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	var migCount, activated int
	var migID string
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM storage_migration").Scan(&migCount); err != nil {
		return err
	}
	if migCount != 1 {
		return errors.New("存储活动身份记录数量无效")
	}
	if err := conn.QueryRowContext(ctx, "SELECT id,activated FROM storage_migration LIMIT 1").Scan(&migID, &activated); err != nil {
		return err
	}
	if migID != storeID || activated != 1 {
		return errors.New("存储副本身份与活动迁移记录不匹配")
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	if isWAL {
		_, err = conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
		return err
	}
	return nil
}

// ClearUpgradeSessionUnderJournal invokes ClearUpgradeSessionInStore and, if
// native read-only inspection reports ErrNeedsExclusiveRecovery (e.g. a hot
// rollback journal or unindexed WAL that SQLite refuses to recover under mode=ro),
// performs controlled exclusive recovery strictly through a journal-registered
// candidate copy in j.Copies BEFORE opening the source store writable:
//   - Registers probe copy in upgrade.json BEFORE copying any bytes (zero unregistered copies).
//   - Lets native SQLite recover the probe copy to verify SourceID identity and format.
//   - Deletes the probe copy and updates upgrade.json.
//   - If identity/format verification failed, returns that error with SourceID main DB and logs untouched.
//   - Only after SourceID identity is proven does native SQLite recover SourceID and clear sessionID.
func ClearUpgradeSessionUnderJournal(ctx context.Context, dataDir string, j *UpgradeJournal, budget *resourcebudget.Budget) error {
	if j == nil || strings.TrimSpace(j.SessionID) == "" {
		return nil
	}
	srcDB := filepath.Join(dataDir, "stores", j.SourceID, "ownward.sqlite")
	err := ClearUpgradeSessionInStore(ctx, srcDB, j.SessionID, budget)
	if err == nil || !errors.Is(err, ErrNeedsExclusiveRecovery) {
		return err
	}
	if fsErr := CheckUpgradeFreeSpace(dataDir, j.SourceID, 1.0, UpgradeModeExclusiveLegacy, false); fsErr != nil {
		return fsErr
	}
	probeID, idErr := newID()
	if idErr != nil {
		return idErr
	}
	if rErr := j.RegisterCopy(UpgradeCopy{
		ID:    probeID,
		Role:  CopyRoleCandidate,
		State: CopyStateAllocated,
	}); rErr != nil {
		return rErr
	}
	if wErr := WriteUpgradeJournal(dataDir, *j); wErr != nil {
		return wErr
	}
	cleanupProbe := func() error {
		j.SetCopyState(probeID, CopyStateDeleting)
		if e := WriteUpgradeJournal(dataDir, *j); e != nil {
			return e
		}
		if e := DeleteStoreCopyDir(dataDir, j.SourceID, probeID); e != nil {
			return e
		}
		j.RemoveCopyEntry(probeID)
		return WriteUpgradeJournal(dataDir, *j)
	}
	probeDir := filepath.Join(dataDir, "stores", probeID)
	if mkErr := os.MkdirAll(probeDir, 0o700); mkErr != nil {
		_ = cleanupProbe()
		return mkErr
	}
	probeDB := filepath.Join(probeDir, "ownward.sqlite")
	for _, ext := range []string{"", "-wal", "-journal"} {
		if _, sErr := os.Stat(srcDB + ext); errors.Is(sErr, os.ErrNotExist) {
			continue
		} else if sErr != nil {
			_ = cleanupProbe()
			return sErr
		}
		if cErr := copyFileSynced(ctx, srcDB+ext, probeDB+ext); cErr != nil {
			_ = cleanupProbe()
			return cErr
		}
	}
	probeRW, oErr := sql.Open("sqlite", probeDB)
	if oErr != nil {
		_ = cleanupProbe()
		return oErr
	}
	probeRW.SetMaxOpenConns(1)
	_, isWAL, vErr := verifyQuiescentCleanupDB(ctx, probeRW, j.SourceID, j.SessionID)
	_ = probeRW.Close()
	cErr := cleanupProbe()
	if vErr != nil {
		return vErr
	}
	if cErr != nil {
		return cErr
	}
	return deleteUpgradeSessionWritable(ctx, srcDB, j.SourceID, j.SessionID, isWAL)
}

func deleteUpgradeSessionWritable(ctx context.Context, dbPath, storeID, sessionID string, isWAL bool) error {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA synchronous=FULL; PRAGMA secure_delete=ON; PRAGMA foreign_keys=ON; PRAGMA temp_store=FILE; PRAGMA mmap_size=0; PRAGMA cache_size=-512; PRAGMA busy_timeout=1000;"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	var fmtVer, migCount, activated int
	var migID string
	if err := conn.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&fmtVer); err != nil {
		return err
	}
	if fmtVer < MinSQLiteFormat || fmtVer > CurrentSQLiteFormat {
		return fmt.Errorf("数据库格式 %d 不支持在线升级会话清理", fmtVer)
	}
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM storage_migration").Scan(&migCount); err != nil {
		return err
	}
	if migCount != 1 {
		return errors.New("源存储活动身份记录数量无效")
	}
	if err := conn.QueryRowContext(ctx, "SELECT id,activated FROM storage_migration LIMIT 1").Scan(&migID, &activated); err != nil {
		return err
	}
	if migID != storeID || activated != 1 {
		return errors.New("源存储身份与活动迁移记录不匹配")
	}
	if _, err := conn.ExecContext(ctx, "DELETE FROM upgrade_sessions WHERE id=?", sessionID); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	if isWAL {
		_, err = conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
		return err
	}
	return nil
}

func inspectQuiescentSessionCleanupReadOnly(ctx context.Context, dbPath, storeID, sessionID string) (sessionExists bool, isWAL bool, err error) {
	walAbsentOrEmpty := false
	if walInfo, walErr := os.Stat(dbPath + "-wal"); errors.Is(walErr, os.ErrNotExist) || (walErr == nil && walInfo.Size() == 0) {
		walAbsentOrEmpty = true
	} else if walErr != nil {
		return false, false, walErr
	}

	journalAbsentOrEmpty := false
	if jInfo, jErr := os.Stat(dbPath + "-journal"); errors.Is(jErr, os.ErrNotExist) || (jErr == nil && jInfo.Size() == 0) {
		journalAbsentOrEmpty = true
	} else if jErr != nil {
		return false, false, jErr
	}

	slash := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	// Match VerifyQuiescentSessionActive: use immutable=1 ONLY when quiescent with no active WAL/rollback journal;
	// otherwise use native mode=ro so SQLite itself decides which transactions committed without checkpointing or truncating logs.
	rawQuery := "mode=ro"
	if walAbsentOrEmpty && journalAbsentOrEmpty {
		rawQuery = "mode=ro&immutable=1"
	}
	roURI := (&url.URL{Scheme: "file", Path: slash, RawQuery: rawQuery}).String()

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * 150 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, false, ctx.Err()
			case <-timer.C:
			}
		}
		exists, walMode, vErr := inspectQuiescentCleanupOnce(ctx, roURI, storeID, sessionID)
		if vErr == nil {
			return exists, walMode, nil
		}
		if isSQLiteReadonlyRecovery(vErr) {
			return false, false, ErrNeedsExclusiveRecovery
		}
		lastErr = vErr
		if !isSQLiteBusy(vErr) {
			return false, false, vErr
		}
	}
	return false, false, lastErr
}

func inspectQuiescentCleanupOnce(ctx context.Context, roURI, storeID, sessionID string) (bool, bool, error) {
	roDB, err := sql.Open("sqlite", roURI)
	if err != nil {
		return false, false, err
	}
	defer roDB.Close()
	roDB.SetMaxOpenConns(1)
	return verifyQuiescentCleanupDB(ctx, roDB, storeID, sessionID)
}

func verifyQuiescentCleanupDB(ctx context.Context, roDB *sql.DB, storeID, sessionID string) (bool, bool, error) {
	conn, err := roDB.Conn(ctx)
	if err != nil {
		return false, false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only=ON; PRAGMA temp_store=FILE; PRAGMA mmap_size=0; PRAGMA cache_size=-512; PRAGMA busy_timeout=1000;"); err != nil {
		return false, false, err
	}
	var pageSize, autoVacuum, fmtVer int
	var journalMode string
	if err := conn.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return false, false, err
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&autoVacuum); err != nil {
		return false, false, err
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return false, false, err
	}
	if pageSize != 16384 || autoVacuum != 2 {
		return false, false, errors.New("数据库物理格式不匹配")
	}
	if hasMeta, mErr := tableExistsQueryer(ctx, conn, "store_meta"); mErr != nil || !hasMeta {
		if mErr != nil {
			return false, false, mErr
		}
		return false, false, errors.New("源存储缺少 store_meta 元数据表")
	}
	if err := conn.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='format'").Scan(&fmtVer); err != nil {
		return false, false, err
	}
	if fmtVer < MinSQLiteFormat || fmtVer > CurrentSQLiteFormat {
		return false, false, fmt.Errorf("不支持的数据库格式版本 %d", fmtVer)
	}
	hasMig, err := tableExistsQueryer(ctx, conn, "storage_migration")
	if err != nil {
		return false, false, err
	}
	if !hasMig {
		return false, false, errors.New("源存储缺少活动身份记录表 storage_migration")
	}
	var migCount int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM storage_migration").Scan(&migCount); err != nil {
		return false, false, err
	}
	if migCount != 1 {
		return false, false, errors.New("源存储活动身份记录数量无效")
	}
	var migID string
	var activated int
	if err := conn.QueryRowContext(ctx, "SELECT id,activated FROM storage_migration LIMIT 1").Scan(&migID, &activated); err != nil {
		return false, false, err
	}
	if migID != storeID || activated != 1 {
		return false, false, errors.New("源存储身份与活动迁移记录不匹配")
	}
	if fmtVer < MinSQLiteFormat {
		return false, false, fmt.Errorf("数据库格式 %d 不支持在线升级会话清理", fmtVer)
	}
	hasSessions, err := tableExistsQueryer(ctx, conn, "upgrade_sessions")
	if err != nil {
		return false, false, err
	}
	if !hasSessions {
		return false, false, errors.New("源存储缺少 upgrade_sessions 会话表")
	}
	var sessionExists bool
	if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM upgrade_sessions WHERE id=?)", sessionID).Scan(&sessionExists); err != nil {
		return false, false, err
	}
	return sessionExists, strings.EqualFold(journalMode, "wal"), nil
}

// SanitizeUpgradeTarget seals a target store copy before entering verifying:
//  1. Explicitly removes all source runtime management tables (controlled_copies,
//     upgrade_sessions, rebuild_state, upgrade_progress, precomputed_vectors) so
//     the activated store can NEVER self-delete on a future forget!
//  2. Updates storage_migration to (id=targetStoreID, activated=1).
//  3. Updates authority_header audit identities and store_compat under audit seq.
//  4. Runs PRAGMA integrity_check and PRAGMA wal_checkpoint(TRUNCATE).
func (s *Store) SanitizeUpgradeTarget(ctx context.Context, targetStoreID string, initial contract.ControlState, dc DataContract) (StoreStamp, error) {
	if !validStoreID(targetStoreID) {
		return StoreStamp{}, errors.New("目标存储身份无效")
	}
	if err := s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		for _, stmt := range []string{
			"DELETE FROM controlled_copies",
			"DELETE FROM upgrade_sessions",
			"DELETE FROM rebuild_state",
			"DELETE FROM upgrade_progress",
			"DELETE FROM precomputed_vectors",
			"DELETE FROM storage_migration",
		} {
			if _, e := tx.ExecContext(ctx, stmt); e != nil {
				return e
			}
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO storage_migration(id,activated) VALUES(?,1)", targetStoreID); e != nil {
			return e
		}
		var b []byte
		e := tx.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&b)
		if e == nil {
			var h contract.ControlState
			if e = json.Unmarshal(b, &h); e != nil {
				return e
			}
			h.ActiveComposition = initial.ActiveComposition
			h.ActiveKernelGeneration = initial.ActiveKernelGeneration
			nb, e := json.Marshal(h)
			if e != nil {
				return e
			}
			if _, e = tx.ExecContext(ctx, "UPDATE authority_header SET data=? WHERE singleton=1", nb); e != nil {
				return e
			}
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var hasGen bool
		if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM derived_state WHERE singleton=1)").Scan(&hasGen); e != nil {
			return e
		}
		mode := DerivedStateEmpty
		if hasGen {
			mode = DerivedStatePopulated
		}
		return writeStoreCompatTx(ctx, tx, dc, mode)
	}); err != nil {
		return StoreStamp{}, err
	}
	var check string
	if err := s.writer.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		return StoreStamp{}, fmt.Errorf("升级目标库完整性检查失败 (%q): %w", check, err)
	}
	if _, err := s.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return StoreStamp{}, err
	}
	return s.StoreStamp(ctx)
}

// CopyQuiescentStore copies a quiescent store (ownward.sqlite plus any
// un-checkpointed -wal or hot -journal files) from srcDir into dstDir without
// touching a single byte in srcDir. If a non-empty WAL or rollback journal was
// copied, dstDir (already pre-registered in upgrade.json) is opened once with
// allowIsolatedNativeRecovery so SQLite natively recovers and checkpoints inside
// dstDir, then integrity_check is verified and SHA-256 of ownward.sqlite returned.
func CopyQuiescentStore(ctx context.Context, srcDir, dstDir string, budget *resourcebudget.Budget, allowFormatUpgrade bool) (string, error) {
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return "", err
	}
	srcDB := filepath.Join(srcDir, "ownward.sqlite")
	dstInit := filepath.Join(dstDir, "ownward.sqlite.init")
	dstDB := filepath.Join(dstDir, "ownward.sqlite")
	if err := copyFileSynced(ctx, srcDB, dstInit); err != nil {
		return "", err
	}
	hasWAL := false
	if info, err := os.Stat(srcDB + "-wal"); err == nil && info.Size() > 0 {
		hasWAL = true
		if err := copyFileSynced(ctx, srcDB+"-wal", dstDB+"-wal"); err != nil {
			_ = os.Remove(dstInit)
			return "", err
		}
	}
	hasJrnl := false
	if info, err := os.Stat(srcDB + "-journal"); err == nil && info.Size() > 0 {
		hasJrnl = true
		if err := copyFileSynced(ctx, srcDB+"-journal", dstDB+"-journal"); err != nil {
			_ = os.Remove(dstInit)
			_ = os.Remove(dstDB + "-wal")
			return "", err
		}
	}
	if err := replaceDurable(dstInit, dstDB); err != nil {
		return "", err
	}
	if hasWAL || hasJrnl {
		// Let SQLite natively recover WAL or rollback journal inside the isolated dstDir copy and checkpoint cleanly.
		s, err := Open(ctx, dstDB, Options{
			Budget:                      budget,
			AllowFormatUpgrade:          allowFormatUpgrade,
			allowIsolatedNativeRecovery: true,
			paused:                      true,
			lease:                       borrowedLock{},
		})
		if err != nil {
			return "", err
		}
		var check string
		cErr := s.writer.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check)
		if cErr == nil && check != "ok" {
			cErr = fmt.Errorf("副本恢复后完整性检查失败: %s", check)
		}
		if cErr == nil {
			_, cErr = s.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
		}
		cErr = errors.Join(cErr, s.Close())
		if cErr != nil {
			return "", cErr
		}
	}
	return sourceDigest(ctx, dstDB)
}

// CheckUpgradeFreeSpace estimates required ADDITIONAL free space (never double
// counting already-occupied source bytes) scaled by dimRatio + 320 MiB floor.
func CheckUpgradeFreeSpace(root string, sourceStoreID string, dimRatio float64, mode string, needsRebuild bool) error {
	if dimRatio < 1.0 {
		dimRatio = 1.0
	}
	srcDB := filepath.Join(filepath.Clean(root), "stores", sourceStoreID, "ownward.sqlite")
	var srcBytes uint64
	if info, err := os.Stat(srcDB); err == nil {
		srcBytes += uint64(info.Size())
	}
	if info, err := os.Stat(srcDB + "-wal"); err == nil {
		srcBytes += uint64(info.Size())
	}
	if info, err := os.Stat(srcDB + "-journal"); err == nil {
		srcBytes += uint64(info.Size())
	}
	var mult float64
	if needsRebuild {
		if mode == UpgradeModeCollaborativeOnline {
			mult = 2.0 + dimRatio
		} else {
			mult = 1.0 + dimRatio
		}
	} else {
		if mode == UpgradeModeCollaborativeOnline {
			mult = 2.0
		} else {
			mult = 1.0
		}
	}
	need := uint64(float64(srcBytes)*mult) + 320*uint64(resourcebudget.MiB)
	if err := resourcebudget.CheckFree(filepath.Join(filepath.Clean(root), "storage.json"), need); err != nil {
		return fmt.Errorf("%w: %v", ErrInsufficientDiskSpace, err)
	}
	return nil
}

// ReadIsolationMarker reads the current format and store ID from assets/manifest.json without mutating disk state.
func ReadIsolationMarker(root string) (string, string, error) {
	var marker storagePointer
	if err := readSmallJSON(filepath.Join(filepath.Clean(root), "assets", "manifest.json"), &marker); err != nil {
		return "", "", err
	}
	return marker.Format, marker.ID, nil
}

// ErrRetainedSourceUnverified is returned when a retained source directory fails
// structural or identity ownership verification and is preserved untouched.
var ErrRetainedSourceUnverified = errors.New("保留源目录归属未通过核验，拒绝自动删除")

var (
	copyTransitionLocksMu sync.Mutex
	copyTransitionLocks   = map[string]chan struct{}{}

	// testRetainedReclaimAfterRenameHook is nil in production; used only by crash/race
	// tests to terminate a subprocess between atomic directory rename and physical unlink.
	testRetainedReclaimAfterRenameHook func(ctx context.Context, reclaimID string)
)

// acquireCopyTransitionLock serializes in-process retained-source verification,
// ReclaimID claiming, atomic directory rename, and physical deletion per
// (cleanRoot, targetCopyID). Lock hierarchy: L4 -> copyTransitionLock -> upgradeJournalMu.
func acquireCopyTransitionLock(ctx context.Context, cleanRoot, targetCopyID string) (func(), error) {
	key := cleanRoot + "\x00" + targetCopyID
	copyTransitionLocksMu.Lock()
	ch, ok := copyTransitionLocks[key]
	if !ok {
		ch = make(chan struct{}, 1)
		copyTransitionLocks[key] = ch
	}
	copyTransitionLocksMu.Unlock()

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// inspectRetainedStoreOwnership inspects stores/<targetCopyID>/ownward.sqlite
// strictly read-only and classifies errors into:
//   - disqualified == true: file was actually read and proven NOT to be an
//     activated Ownward store matching targetCopyID (wrong storage_migration ID,
//     missing core tables, unsupported format, or SQLITE_NOTADB/SQLITE_CORRUPT).
//   - needsExclusiveRecovery == true: native mode=ro reported 264/776/1288.
//   - transient error (disqualified == false, needsExclusiveRecovery == false):
//     SQLITE_BUSY/SQLITE_LOCKED, OS sharing violations, I/O failure, or ctx cancellation.
func inspectRetainedStoreOwnership(ctx context.Context, cleanRoot, targetCopyID string) (disqualified bool, needsExclusiveRecovery bool, err error) {
	dbPath := filepath.Join(cleanRoot, "stores", targetCopyID, "ownward.sqlite")
	if _, statErr := os.Stat(dbPath); statErr != nil {
		return false, false, statErr
	}
	out := DeploymentInspection{
		Root:    cleanRoot,
		Kind:    DeploymentSQLite,
		StoreID: targetCopyID,
	}
	slash := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash, RawQuery: "mode=ro"}
	if qErr := inspectSQLiteOnce(ctx, u.String(), &out); qErr != nil {
		if isSQLiteReadonlyRecovery(qErr) {
			return false, true, ErrNeedsExclusiveRecovery
		}
		if ctx.Err() == nil && isSQLiteDefiniteInvalidFile(qErr) {
			return true, false, qErr
		}
		return false, false, qErr
	}
	if !out.StructureValid {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, false, ctxErr
		}
		if out.StructureIssue != "" {
			return true, false, errors.New(out.StructureIssue)
		}
		return true, false, fmt.Errorf("存储副本 %s 结构无效", targetCopyID)
	}
	return false, false, nil
}

// validateRetainedStoreDirectoryEntries checks that a non-empty retained store
// directory contains ownward.sqlite and ONLY Ownward-created SQLite/scratch/snapshot
// entries (never arbitrary user files or subdirectories), distinguishing transient
// directory read errors from positive ownership disqualification.
func validateRetainedStoreDirectoryEntries(targetDir, targetCopyID string, entries []os.DirEntry) (disqualified bool, err error) {
	hasMainDB := false
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			if name != "snapshots" {
				return true, fmt.Errorf("保留源目录 %s 含有子目录 %q，无法证明归属", targetCopyID, name)
			}
			snapEntries, rErr := os.ReadDir(filepath.Join(targetDir, "snapshots"))
			if rErr != nil {
				return false, rErr
			}
			for _, se := range snapEntries {
				if se.IsDir() || !se.Type().IsRegular() {
					return true, fmt.Errorf("保留源快照目录 %s/snapshots 含有非常规项 %q，无法证明归属", targetCopyID, se.Name())
				}
				if !isKnownSnapshotFilename(se.Name()) {
					return true, fmt.Errorf("保留源快照目录 %s/snapshots 含有未知文件 %q，无法证明归属", targetCopyID, se.Name())
				}
			}
			continue
		}
		if !entry.Type().IsRegular() {
			return true, fmt.Errorf("保留源目录 %s 含有非常规文件 %q，无法证明归属", targetCopyID, name)
		}
		switch name {
		case "ownward.sqlite":
			hasMainDB = true
		case "ownward.sqlite-wal", "ownward.sqlite-shm", "ownward.sqlite-journal":
		default:
			if !isKnownStoreScratchFilename(name) {
				return true, fmt.Errorf("保留源目录 %s 含有未知文件 %q，无法证明归属", targetCopyID, name)
			}
		}
	}
	if !hasMainDB {
		return true, fmt.Errorf("保留源目录 %s 非空但缺少主库文件 ownward.sqlite，无法核实归属", targetCopyID)
	}
	return false, nil
}

func isKnownSnapshotFilename(name string) bool {
	for _, suffix := range []string{".sqlite", ".sqlite-wal", ".sqlite-shm", ".sqlite-journal"} {
		if strings.HasSuffix(name, suffix) {
			id := strings.TrimSuffix(name, suffix)
			return validStoreID(id)
		}
	}
	return false
}

func isKnownStoreScratchFilename(name string) bool {
	for _, prefix := range []string{
		"rpc-body-", "rpc-index-", "selector-", "basis-order-",
		"semantic-source-", "evidence-", "name-word-",
		"owner-links-", "owner-input-", "lexical-rebuild-",
	} {
		if strings.HasPrefix(name, prefix) {
			rest := strings.TrimPrefix(name, prefix)
			return rest != "" && strings.Trim(rest, "0123456789") == ""
		}
	}
	return false
}

// computeDirMetadataSignature digests only directory entry metadata (name, mode,
// size, mtime) without opening or copying any file bytes.
func computeDirMetadataSignature(dir string) (string, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return fmt.Sprintf("nondir:%d:%d:%d", info.Mode(), info.Size(), info.ModTime().UnixNano()), nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, entry := range entries {
		_, _ = fmt.Fprintf(h, "%s|%d|", entry.Name(), entry.Type())
		if fi, iErr := entry.Info(); iErr == nil {
			_, _ = fmt.Fprintf(h, "%d|%d|%d\n", fi.Mode(), fi.Size(), fi.ModTime().UnixNano())
		} else {
			_, _ = fmt.Fprintf(h, "stat-err\n")
		}
		if entry.IsDir() && entry.Name() == "snapshots" {
			subEntries, sErr := os.ReadDir(filepath.Join(dir, "snapshots"))
			if sErr != nil {
				return "", sErr
			}
			for _, sub := range subEntries {
				_, _ = fmt.Fprintf(h, "snapshots/%s|%d|", sub.Name(), sub.Type())
				if sfi, siErr := sub.Info(); siErr == nil {
					_, _ = fmt.Fprintf(h, "%d|%d|%d\n", sfi.Mode(), sfi.Size(), sfi.ModTime().UnixNano())
				} else {
					_, _ = fmt.Fprintf(h, "stat-err\n")
				}
			}
		}
	}
	return "dir:" + hex.EncodeToString(h.Sum(nil)), nil
}

// DeleteUpgradeJournalCopyDir is the SINGLE shared deletion boundary for all
// online, offline, admission auto-commit, rollback, and forget copy-cleanup
// executors:
//   - Unpublished candidate / rollback-candidate / probe copies keep their
//     existing candidate lifecycle removal (DeleteStoreCopyDir).
//   - Retained source copies (isRetainedSource == true) serialize transitions per
//     (cleanRoot, targetCopyID) and strictly separate ownership verification,
//     compare-and-swap ReclaimID claiming, atomic takeover, and physical deletion:
//       1) If ReclaimID is already persisted, check targetDir BEFORE reclaimDir
//          (causal rename order) and finish deleting stores/<ReclaimID>, clearing
//          ReclaimID via ClearCopyReclaimIDMatch only after physical removal.
//       2) Inspect stores/<targetCopyID>: cache BlockedSignature ONLY on positive
//          structural/ownership disqualification (never on SQLITE_BUSY, sharing
//          locks, cancellation, or transient I/O errors).
//       3) Claim ReclaimID via compare-and-swap ClaimCopyReclaimID, atomically
//          rename stores/<targetCopyID> -> stores/<ReclaimID>, then remove
//          stores/<ReclaimID> and clear matching ReclaimID.
func DeleteUpgradeJournalCopyDir(
	ctx context.Context,
	root, activeStoreID, targetCopyID string,
	isRetainedSource bool,
	autoSkipUnchangedBlocked bool,
	mutateJournal func(fn func(*UpgradeJournal) error) error,
) error {
	if !filepath.IsAbs(root) {
		return errors.New("资料路径必须为绝对路径")
	}
	if !validStoreID(targetCopyID) {
		return fmt.Errorf("拒绝删除非法存储身份 %q", targetCopyID)
	}
	if targetCopyID == activeStoreID {
		return errors.New("拒绝删除当前活动存储")
	}
	if !isRetainedSource {
		return DeleteStoreCopyDir(root, activeStoreID, targetCopyID)
	}

	cleanRoot := filepath.Clean(root)
	unlockTransition, lockErr := acquireCopyTransitionLock(ctx, cleanRoot, targetCopyID)
	if lockErr != nil {
		return lockErr
	}
	defer unlockTransition()

	targetDir := filepath.Join(cleanRoot, "stores", targetCopyID)

	var existingCopy UpgradeCopy
	if curJ, jErr := ReadUpgradeJournal(cleanRoot); jErr == nil {
		existingCopy, _ = curJ.FindCopy(targetCopyID)
	} else if !errors.Is(jErr, os.ErrNotExist) {
		return jErr
	}

	// Step 1: Resume any already-claimed ReclaimID directory using causal stat order
	// (stat targetDir FIRST, then stat reclaimDir SECOND, so concurrent/interrupted
	// forward rename targetDir -> reclaimDir can never appear "both absent").
	if reclaimID := existingCopy.ReclaimID; reclaimID != "" {
		if !validStoreID(reclaimID) || reclaimID == activeStoreID || reclaimID == targetCopyID {
			return fmt.Errorf("保留源 %s 回收凭据身份无效: %q", targetCopyID, reclaimID)
		}
		reclaimDir := filepath.Join(cleanRoot, "stores", reclaimID)
		if err := rejectSymlinkTree(reclaimDir); err != nil {
			return err
		}
		_, srcStatFirst := os.Stat(targetDir)
		_, recStatSecond := os.Stat(reclaimDir)
		if recStatSecond == nil {
			if err := DeleteStoreCopyDir(cleanRoot, activeStoreID, reclaimID); err != nil {
				return err
			}
			if mutateJournal != nil {
				if err := mutateJournal(func(j *UpgradeJournal) error {
					return j.ClearCopyReclaimIDMatch(targetCopyID, reclaimID)
				}); err != nil {
					return err
				}
			}
			existingCopy.ReclaimID = ""
		} else if !errors.Is(recStatSecond, os.ErrNotExist) {
			return recStatSecond
		} else if errors.Is(srcStatFirst, os.ErrNotExist) {
			if mutateJournal != nil {
				if err := mutateJournal(func(j *UpgradeJournal) error {
					return j.ClearCopyReclaimIDMatch(targetCopyID, reclaimID)
				}); err != nil {
					return err
				}
			}
			return nil
		}
	}

	// Step 2: Inspect stores/<targetCopyID>.
	if err := rejectSymlinkTree(targetDir); err != nil {
		return err
	}
	dirInfo, statErr := os.Stat(targetDir)
	if errors.Is(statErr, os.ErrNotExist) {
		if mutateJournal != nil && (existingCopy.ReclaimID != "" || existingCopy.BlockedSignature != "") {
			expectedReclaim := existingCopy.ReclaimID
			if err := mutateJournal(func(j *UpgradeJournal) error {
				if expectedReclaim != "" {
					if e := j.ClearCopyReclaimIDMatch(targetCopyID, expectedReclaim); e != nil {
						return e
					}
				}
				j.SetCopyBlockedSignature(targetCopyID, "")
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}
	if statErr != nil {
		return statErr
	}

	recordRefusal := func(cause error) error {
		if mutateJournal != nil {
			if sig, sigErr := computeDirMetadataSignature(targetDir); sigErr == nil && sig != "" && sig != existingCopy.BlockedSignature {
				_ = mutateJournal(func(j *UpgradeJournal) error {
					j.SetCopyBlockedSignature(targetCopyID, sig)
					return nil
				})
			}
		}
		return fmt.Errorf("%w: %v", ErrRetainedSourceUnverified, cause)
	}
	clearStaleBlockedOnTransient := func() {
		if mutateJournal != nil && existingCopy.ReclaimID == "" && existingCopy.BlockedSignature != "" {
			_ = mutateJournal(func(j *UpgradeJournal) error {
				j.SetCopyBlockedSignature(targetCopyID, "")
				return nil
			})
		}
	}

	if !dirInfo.IsDir() {
		return recordRefusal(fmt.Errorf("保留源路径 %s 不是目录", targetCopyID))
	}
	if autoSkipUnchangedBlocked && existingCopy.ReclaimID == "" && existingCopy.BlockedSignature != "" {
		if sig, sigErr := computeDirMetadataSignature(targetDir); sigErr == nil && sig == existingCopy.BlockedSignature {
			return fmt.Errorf("%w: 保留源 %s 未变化，跳过重复核验", ErrRetainedSourceUnverified, targetCopyID)
		}
	}

	entries, rErr := os.ReadDir(targetDir)
	if rErr != nil {
		clearStaleBlockedOnTransient()
		return rErr
	}
	if len(entries) == 0 {
		if err := os.Remove(targetDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := os.Stat(targetDir); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				return fmt.Errorf("空保留源目录 %s 未能物理删除", targetCopyID)
			}
			return err
		}
		if mutateJournal != nil && (existingCopy.ReclaimID != "" || existingCopy.BlockedSignature != "") {
			expectedReclaim := existingCopy.ReclaimID
			if err := mutateJournal(func(j *UpgradeJournal) error {
				if expectedReclaim != "" {
					if e := j.ClearCopyReclaimIDMatch(targetCopyID, expectedReclaim); e != nil {
						return e
					}
				}
				j.SetCopyBlockedSignature(targetCopyID, "")
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}

	if dirDisq, dirErr := validateRetainedStoreDirectoryEntries(targetDir, targetCopyID, entries); dirErr != nil {
		if dirDisq {
			return recordRefusal(dirErr)
		}
		clearStaleBlockedOnTransient()
		return dirErr
	}

	disqualified, needsRecovery, insErr := inspectRetainedStoreOwnership(ctx, cleanRoot, targetCopyID)
	if insErr != nil {
		if disqualified {
			return recordRefusal(fmt.Errorf("保留源副本 %s 身份或结构未通过核验: %w", targetCopyID, insErr))
		}
		if !needsRecovery {
			clearStaleBlockedOnTransient()
			return insErr
		}
		if mutateJournal == nil {
			clearStaleBlockedOnTransient()
			return insErr
		}
		if fsErr := CheckUpgradeFreeSpace(cleanRoot, targetCopyID, 1.0, UpgradeModeExclusiveLegacy, false); fsErr != nil {
			clearStaleBlockedOnTransient()
			return fsErr
		}
		probeID, idErr := newID()
		if idErr != nil {
			return idErr
		}
		if regErr := mutateJournal(func(j *UpgradeJournal) error {
			return j.RegisterCopy(UpgradeCopy{
				ID:    probeID,
				Role:  CopyRoleCandidate,
				State: CopyStateAllocated,
			})
		}); regErr != nil {
			return regErr
		}
		guardID := activeStoreID
		if !validStoreID(guardID) {
			guardID = targetCopyID
		}
		cleanupProbe := func() error {
			if e := mutateJournal(func(j *UpgradeJournal) error {
				j.SetCopyState(probeID, CopyStateDeleting)
				return nil
			}); e != nil {
				return e
			}
			if e := DeleteStoreCopyDir(cleanRoot, guardID, probeID); e != nil {
				return e
			}
			return mutateJournal(func(j *UpgradeJournal) error {
				j.RemoveCopyEntry(probeID)
				return nil
			})
		}
		copyDB := filepath.Join(targetDir, "ownward.sqlite")
		probeDir := filepath.Join(cleanRoot, "stores", probeID)
		if mkErr := os.MkdirAll(probeDir, 0o700); mkErr != nil {
			_ = cleanupProbe()
			clearStaleBlockedOnTransient()
			return mkErr
		}
		probeDB := filepath.Join(probeDir, "ownward.sqlite")
		for _, ext := range []string{"", "-wal", "-journal"} {
			if _, sErr := os.Stat(copyDB + ext); errors.Is(sErr, os.ErrNotExist) {
				continue
			} else if sErr != nil {
				_ = cleanupProbe()
				clearStaleBlockedOnTransient()
				return sErr
			}
			if cErr := copyFileSynced(ctx, copyDB+ext, probeDB+ext); cErr != nil {
				_ = cleanupProbe()
				clearStaleBlockedOnTransient()
				return cErr
			}
		}
		probeDisqualified := false
		checkProbe := func() error {
			probeRW, oErr := sql.Open("sqlite", probeDB)
			if oErr != nil {
				return oErr
			}
			defer probeRW.Close()
			probeRW.SetMaxOpenConns(1)
			conn, cErr := probeRW.Conn(ctx)
			if cErr != nil {
				return cErr
			}
			defer conn.Close()
			if _, e := conn.ExecContext(ctx, "PRAGMA query_only=ON; PRAGMA temp_store=FILE; PRAGMA mmap_size=0; PRAGMA cache_size=-512; PRAGMA busy_timeout=1000;"); e != nil {
				if ctx.Err() == nil && isSQLiteDefiniteInvalidFile(e) {
					probeDisqualified = true
				}
				return e
			}
			tx, tErr := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			if tErr != nil {
				if ctx.Err() == nil && isSQLiteDefiniteInvalidFile(tErr) {
					probeDisqualified = true
				}
				return tErr
			}
			defer tx.Rollback()
			probeIns := DeploymentInspection{
				Root:    cleanRoot,
				Kind:    DeploymentSQLite,
				StoreID: targetCopyID,
			}
			if e := populateInspectionFromQueryer(ctx, tx, &probeIns); e != nil {
				if ctx.Err() == nil && isSQLiteDefiniteInvalidFile(e) {
					probeDisqualified = true
				}
				return e
			}
			if !probeIns.StructureValid {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				probeDisqualified = true
				if probeIns.StructureIssue != "" {
					return errors.New(probeIns.StructureIssue)
				}
				return fmt.Errorf("保留源副本 %s 结构无效", targetCopyID)
			}
			return nil
		}
		vErr := checkProbe()
		cErr := cleanupProbe()
		if vErr != nil {
			if probeDisqualified {
				return recordRefusal(fmt.Errorf("保留源副本 %s 身份未通过核验: %w", targetCopyID, vErr))
			}
			clearStaleBlockedOnTransient()
			return vErr
		}
		if cErr != nil {
			clearStaleBlockedOnTransient()
			return cErr
		}
	}

	// Step 3: Ownership of targetDir is proven. Claim durable ReclaimID via
	// compare-and-swap (never overwriting an existing ReclaimID), atomically rename
	// stores/<targetCopyID> -> stores/<reclaimID> BEFORE unlinking any file, then
	// physically delete stores/<reclaimID> and clear the matching ReclaimID.
	proposedID := existingCopy.ReclaimID
	for !validStoreID(proposedID) || proposedID == activeStoreID || proposedID == targetCopyID {
		var idErr error
		proposedID, idErr = newID()
		if idErr != nil {
			return idErr
		}
	}
	reclaimID := proposedID
	if mutateJournal != nil {
		alreadyDeleted := false
		if err := mutateJournal(func(j *UpgradeJournal) error {
			claimed, cErr := j.ClaimCopyReclaimID(targetCopyID, proposedID)
			if cErr != nil {
				return cErr
			}
			if claimed == "" {
				alreadyDeleted = true
				return nil
			}
			reclaimID = claimed
			return nil
		}); err != nil {
			return err
		}
		if alreadyDeleted {
			if _, sErr := os.Stat(targetDir); errors.Is(sErr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("副本 %s 已标记删除但源目录仍存在", targetCopyID)
		}
	}

	reclaimDir := filepath.Join(cleanRoot, "stores", reclaimID)
	if renErr := os.Rename(targetDir, reclaimDir); renErr != nil {
		clearStaleBlockedOnTransient()
		if mutateJournal != nil {
			_, srcStillErr := os.Stat(targetDir)
			_, recExistsErr := os.Stat(reclaimDir)
			if srcStillErr == nil && errors.Is(recExistsErr, os.ErrNotExist) {
				_ = mutateJournal(func(j *UpgradeJournal) error {
					return j.ClearCopyReclaimIDMatch(targetCopyID, reclaimID)
				})
			}
		}
		return renErr
	}
	if hook := testRetainedReclaimAfterRenameHook; hook != nil {
		hook(ctx, reclaimID)
	}
	if err := DeleteStoreCopyDir(cleanRoot, activeStoreID, reclaimID); err != nil {
		return err
	}
	if mutateJournal != nil {
		if err := mutateJournal(func(j *UpgradeJournal) error {
			return j.ClearCopyReclaimIDMatch(targetCopyID, reclaimID)
		}); err != nil {
			return err
		}
	}
	if _, err := os.Stat(targetDir); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return fmt.Errorf("保留源目录 %s 未能物理删除", targetCopyID)
		}
		return err
	}
	return nil
}

// WriteIsolationMarker updates assets/manifest.json atomically (used for
// upgrading-v1 lockout and retired-v1 restoration/publishing).
func WriteIsolationMarker(root, format, id string) error {
	if !validStoreID(id) {
		return errors.New("隔离标记存储身份无效")
	}
	if err := os.MkdirAll(filepath.Join(filepath.Clean(root), "assets"), 0o700); err != nil {
		return err
	}
	return writeDurableJSON(filepath.Join(filepath.Clean(root), "assets", "manifest.json"), storagePointer{Format: format, ID: id})
}

// ReadStoragePointerID reads the current active store ID from storage.json without mutating disk state.
func ReadStoragePointerID(root string) (string, error) {
	var ptr storagePointer
	if err := readSmallJSON(filepath.Join(filepath.Clean(root), "storage.json"), &ptr); err != nil {
		return "", err
	}
	if ptr.Format != storageFormat || !validStoreID(ptr.ID) {
		return "", errors.New("活动存储身份无效")
	}
	return ptr.ID, nil
}

// WriteStoragePointer atomically updates storage.json to point to storeID.
func WriteStoragePointer(root, storeID string) error {
	if !validStoreID(storeID) {
		return errors.New("活动指针存储身份无效")
	}
	return writeDurableJSON(filepath.Join(filepath.Clean(root), "storage.json"), storagePointer{Format: storageFormat, ID: storeID})
}

// RestoreHandoverSourceAdmission reverts ONLY the pre-handover audit admission
// identity (authority_header ActiveComposition / ActiveKernelGeneration and
// store_compat contract metadata) under caller-held L3 when a compatible
// zero-migration handover fails BEFORE business admission. It refuses to revert
// if any business write landed after baselineBizSeq.
func RestoreHandoverSourceAdmission(ctx context.Context, root, storeID, sourceComp, sourceKernel string, sourceHasCompat bool, sourceStoreCompat map[string]string, hasBaseline bool, baselineBizSeq uint64, budget *resourcebudget.Budget) error {
	if !validStoreID(storeID) {
		return errors.New("恢复原准入身份缺少有效存储身份")
	}
	if strings.TrimSpace(sourceComp) == "" || strings.TrimSpace(sourceKernel) == "" {
		return errors.New("恢复原准入身份缺少原组合或内核快照")
	}
	dbPath := filepath.Join(filepath.Clean(root), "stores", storeID, "ownward.sqlite")
	s, err := Open(ctx, dbPath, Options{
		Budget:                budget,
		AllowFormatUpgrade:    false,
		PauseMaintenance:      true,
		DeferForgetCompletion: true,
		lease:                 borrowedLock{},
	})
	if err != nil {
		return err
	}
	writeErr := s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		if hasBaseline {
			var curBiz int64
			if err := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='business_write_seq'").Scan(&curBiz); err == nil {
				if curBiz >= 0 && uint64(curBiz) > baselineBizSeq {
					return errors.New("目标版本已产生业务写入，拒绝回写旧组合准入身份")
				}
			}
		}
		var raw []byte
		if err := tx.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&raw); err != nil {
			return err
		}
		var h contract.ControlState
		if err := json.Unmarshal(raw, &h); err != nil {
			return err
		}
		if err := validateControlHeader(h); err != nil {
			return err
		}
		if strings.TrimSpace(sourceComp) != "" {
			h.ActiveComposition = sourceComp
		}
		if strings.TrimSpace(sourceKernel) != "" {
			h.ActiveKernelGeneration = sourceKernel
		}
		updated, err := json.Marshal(h)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE authority_header SET data=? WHERE singleton=1", updated); err != nil {
			return err
		}
		contractKeys := []string{
			"storage_format", "sqlite_format", "asset_schema", "owner_work_schema",
			"control_schema", "control_schemas", "derived_schema", "derived_layout",
			"vector_capability", "vector_space", "vector_dimensions", "derived_state_mode",
			"last_handover_service", "last_handover_admitted",
		}
		for _, k := range contractKeys {
			if _, err := tx.ExecContext(ctx, "DELETE FROM store_compat WHERE key=?", k); err != nil {
				return err
			}
		}
		if sourceHasCompat && len(sourceStoreCompat) > 0 {
			for _, k := range contractKeys {
				if v, ok := sourceStoreCompat[k]; ok {
					if _, err := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", k, v); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if writeErr == nil && !sourceHasCompat {
		_, writeErr = s.writer.ExecContext(ctx, "DROP TABLE IF EXISTS store_compat")
	}
	if writeErr == nil {
		_, _ = s.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	}
	return errors.Join(writeErr, s.Close())
}
