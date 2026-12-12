package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func decodeRecordFromStreamDoc(root streamjson.Node) (derived.Record, bool, string, string, streamjson.Node, error) {
	var out derived.Record
	var orgNode streamjson.Node
	for _, f := range []struct {
		key   string
		value any
	}{
		{"schema", &out.Schema}, {"asset_id", &out.AssetID}, {"asset_revision", &out.AssetRevision}, {"source_epoch", &out.SourceEpoch},
		{"generated_at", &out.GeneratedAt}, {"provider", &out.Provider}, {"status", &out.Status},
		{"error", &out.Error}, {"inputs_known", &out.InputsKnown}, {"input_assets", &out.InputAssets},
		{"embedding_space", &out.EmbeddingSpace}, {"semantic_work_reference", &out.SemanticWorkReference},
		{"body_vector", &out.BodyVector}, {"semantic_receipt", &out.SemanticReceipt},
	} {
		if err := nodeDecode(root, f.key, f.value); err != nil {
			return out, false, "", "", orgNode, err
		}
	}
	analysis, ok, err := root.Field("analysis")
	if err != nil || !ok {
		return out, false, "", "", orgNode, err
	}
	for _, f := range []struct {
		key   string
		value any
	}{
		{"summary", &out.Analysis.Summary}, {"cues", &out.Analysis.Cues}, {"topics", &out.Analysis.Topics},
		{"inferred_contexts", &out.Analysis.Contexts}, {"relations", &out.Analysis.Relations},
	} {
		if err := nodeDecode(analysis, f.key, f.value); err != nil {
			return out, false, "", "", orgNode, err
		}
	}
	orgN, hasOrg, err := analysis.Field("organization")
	if err != nil {
		return out, false, "", "", orgNode, err
	}
	hasOrg = hasOrg && orgN.Kind != 'n'
	orgSchema := ""
	orgSnapshot := ""
	if hasOrg {
		if orgN.Kind != '{' {
			return out, false, "", "", orgNode, errors.New("活动组织字段必须为 JSON 对象")
		}
		orgNode = orgN
		if err := nodeDecode(orgN, "schema", &orgSchema); err != nil {
			return out, false, "", "", orgNode, err
		}
		if err := nodeDecode(orgN, "snapshot", &orgSnapshot); err != nil {
			return out, false, "", "", orgNode, err
		}
	}
	return out, hasOrg, orgSchema, orgSnapshot, orgNode, nil
}

type OrganizationVersion struct {
	ID, Generation, Asset, Snapshot, Status, WorkID, Expected string
	Revision                                                  uint64
}

func assignGenerationPubSeqTx(ctx context.Context, tx *sql.Tx, genSeq int64) error {
	var baseSeq int64
	if err := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='pub_seq'").Scan(&baseSeq); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `WITH ordered AS (
 SELECT id, row_number() OVER (ORDER BY asset) AS rn
 FROM organizations
 WHERE gen_id=? AND state='active'
)
UPDATE organizations
SET pub_seq=?+ordered.rn
FROM ordered
WHERE organizations.id=ordered.id`, genSeq, baseSeq); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE store_meta SET value=max(value,coalesce((SELECT max(pub_seq) FROM organizations WHERE gen_id=? AND state='active'),value)) WHERE key='pub_seq'`, genSeq)
	return err
}

func (s *Store) CreateGeneration(ctx context.Context, id, space string) error {
	if id == "" || space == "" {
		return errors.New("派生世代及向量空间不能为空")
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		if err := checkAccess(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO generations(id,space,state) VALUES(?,?,'building')", id, space)
		return err
	})
}

func (s *Store) ActivateGeneration(ctx context.Context, id, expected string) error {
	return contract.Commit(ctx, func() error {
		return s.writeVectorInputs(ctx, func(tx *sql.Tx) error {
			if err := checkAccess(ctx, tx); err != nil {
				return err
			}
			var old, state string
			var genSeq int64
			err := tx.QueryRowContext(ctx, "SELECT generation FROM derived_state WHERE singleton=1").Scan(&old)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if old != expected {
				return errors.New("派生世代已变化")
			}
			if err = tx.QueryRowContext(ctx, "SELECT seq,state FROM generations WHERE id=?", id).Scan(&genSeq, &state); err != nil {
				return err
			}
			if state != "building" {
				return errors.New("派生世代不可发布")
			}
			var missing int
			if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM searchable_assets a WHERE NOT EXISTS(SELECT 1 FROM organizations o WHERE o.gen_id=? AND o.asset=a.id AND o.state='active' AND o.revision=a.revision)`, genSeq).Scan(&missing); err != nil {
				return err
			}
			if missing > 0 {
				return errors.New("派生世代尚未覆盖当前资产")
			}
			rows, e := tx.QueryContext(ctx, "SELECT id FROM organizations WHERE gen_id=? AND state='active'", genSeq)
			if e != nil {
				return e
			}
			var orgIDs []int64
			for rows.Next() {
				var orgID int64
				if e = rows.Scan(&orgID); e != nil {
					rows.Close()
					return e
				}
				orgIDs = append(orgIDs, orgID)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return e
			}
			for _, orgID := range orgIDs {
				valid, e := organizationInputsCurrentScope(ctx, tx, orgID, true)
				if e != nil {
					return e
				}
				if !valid {
					return errors.New("派生世代包含失效输入")
				}
			}
			if old != "" {
				if _, err = tx.ExecContext(ctx, "UPDATE generations SET state='retired' WHERE id=?", old); err != nil {
					return err
				}
				s.bumpVectorDepletion()
				if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('generation',?,'replaced')", old); err != nil {
					return err
				}
			}
			// A rebuilt index starts in asset order, then live replacements append.
			if err = assignGenerationPubSeqTx(ctx, tx, genSeq); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE generations SET state='active' WHERE seq=?", genSeq); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO derived_state VALUES(1,?,1) ON CONFLICT(singleton) DO UPDATE SET generation=excluded.generation,epoch=epoch+1", id)
			return err
		})
	})
}

func (s *Store) Generation(ctx context.Context) (string, string, error) {
	var generation, space string
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT g.id,g.space FROM derived_state d JOIN generations g ON g.id=d.generation WHERE d.singleton=1").Scan(&generation, &space)
	})
	return generation, space, err
}

func nodeString(n streamjson.Node, key string) (string, error) {
	v, ok, err := n.Field(key)
	if err != nil || !ok {
		return "", err
	}
	return v.String(64 * 1024)
}

func nodeDecode(n streamjson.Node, key string, out any) error {
	v, ok, err := n.Field(key)
	if err != nil || !ok {
		return err
	}
	return v.DecodeSmall(out, 2*1024*1024)
}

// StageOrganization accepts the kernel's normalized record, not an AI response.
// Bounded header metadata is stored compactly in organization_headers while the
// semantic organization subtree (when non-null) is stored once in 64 KiB chunks.
func (s *Store) StageOrganization(ctx context.Context, generation string, source contract.ContentSource) (OrganizationVersion, error) {
	return s.stageOrganization(ctx, generation, source, nil, "")
}

func (s *Store) stageOrganization(ctx context.Context, generation string, source contract.ContentSource, rawVector []byte, rawVectorSpace string) (v OrganizationVersion, failure error) {
	defer func() {
		if failure != nil && v.ID != "" {
			failure = errors.Join(failure, s.AbandonStagedOrganization(ctx, v))
		}
	}()
	v.Generation = generation
	r, err := source.Open(ctx)
	if err != nil {
		return v, err
	}
	doc, err := streamjson.Parse(ctx, s.directory, r, resourcebudget.FromContext(ctx, s.budget), 256*resourcebudget.MiB)
	if doc != nil {
		defer resourcebudget.CloseInto(&failure, doc.Close)
	}
	if err = errors.Join(err, r.Close()); err != nil {
		return v, err
	}
	root := doc.Root()
	v.Asset, err = nodeString(root, "asset_id")
	if err != nil {
		return v, err
	}
	if err = nodeDecode(root, "asset_revision", &v.Revision); err != nil {
		return v, err
	}
	v.Status, err = nodeString(root, "status")
	if err != nil {
		return v, err
	}
	if v.Asset == "" || v.Revision == 0 {
		return v, errors.New("派生资产身份无效")
	}
	analysis, ok, err := root.Field("analysis")
	if err != nil || !ok {
		return v, errors.New("派生分析缺失")
	}
	org, hasOrg, err := analysis.Field("organization")
	if err != nil {
		return v, err
	}
	hasOrg = hasOrg && org.Kind != 'n'
	if hasOrg {
		v.Snapshot, err = nodeString(org, "snapshot")
		if err != nil {
			return v, err
		}
	}
	work, hasWork, err := root.Field("semantic_work_reference")
	if err != nil {
		return v, err
	}
	var explicitSourceEpoch uint64
	if err = nodeDecode(root, "source_epoch", &explicitSourceEpoch); err != nil {
		return v, err
	}
	hasWork = hasWork && work.Kind != 'n'
	if hasWork {
		v.WorkID, err = nodeString(work, "id")
		if err != nil {
			return v, err
		}
		if explicitSourceEpoch == 0 {
			if err = nodeDecode(work, "source_epoch", &explicitSourceEpoch); err != nil {
				return v, err
			}
		}
	}

	var genSeq, expectedID int64
	var genSpace string
	var assetSourceEpoch uint64
	err = s.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT seq,space FROM generations WHERE id=?", generation).Scan(&genSeq, &genSpace); e != nil {
			return e
		}
		if explicitSourceEpoch != 0 {
			assetSourceEpoch = explicitSourceEpoch
		} else {
			if e := q.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?), 0)", v.Asset).Scan(&assetSourceEpoch); e != nil {
				return e
			}
		}
		return q.QueryRowContext(ctx, `SELECT coalesce(
 (SELECT organization FROM organization_heads WHERE gen_id=? AND asset=?),
 (SELECT id FROM organizations WHERE gen_id=? AND asset=? AND state='active'),
 0)`, genSeq, v.Asset, genSeq, v.Asset).Scan(&expectedID)
	})
	if err != nil {
		return v, err
	}
	v.Expected = formatIntID(expectedID)
	stageCtx := withSuppressMaintainWake(ctx)

	var orgID int64
	err = s.write(stageCtx, func(tx *sql.Tx) error {
		res, e := tx.ExecContext(stageCtx, `INSERT INTO organizations(gen_id,asset,revision,source_epoch,snapshot,state,status,work_id,expected,pub_seq)
 VALUES(?,?,?,?,?,'staging',?,?,?,0)`, genSeq, v.Asset, v.Revision, assetSourceEpoch, v.Snapshot, v.Status, v.WorkID, expectedID)
		if e != nil {
			return e
		}
		orgID, e = res.LastInsertId()
		return e
	})
	if err != nil {
		return v, err
	}
	v.ID = formatIntID(orgID)

	var orgDoc *streamjson.Document
	var indexedOrg streamjson.Node
	if hasOrg {
		orgDoc, err = streamjson.Build(ctx, s.directory, resourcebudget.FromContext(ctx, s.budget), 256*resourcebudget.MiB, func(w io.Writer) error {
			return org.Copy(w)
		})
		if err != nil {
			return v, err
		}
		defer resourcebudget.CloseInto(&failure, orgDoc.Close)
		indexedOrg = orgDoc.Root()
		rc, e := (streamjson.RawSource{Node: indexedOrg}).Open(ctx)
		if e != nil {
			return v, e
		}
		buffer := make([]byte, ChunkBytes)
		ordinal := 0
		for {
			n, rErr := io.ReadFull(rc, buffer)
			if rErr != nil && rErr != io.EOF && rErr != io.ErrUnexpectedEOF {
				rc.Close()
				return v, rErr
			}
			if n == 0 {
				break
			}
			if err = s.write(stageCtx, func(tx *sql.Tx) error {
				_, e := tx.ExecContext(stageCtx, "INSERT INTO organization_chunks(organization,ordinal,bytes) VALUES(?,?,?)", orgID, ordinal, buffer[:n])
				return e
			}); err != nil {
				rc.Close()
				return v, err
			}
			ordinal++
			if rErr != nil {
				break
			}
		}
		rc.Close()
	}

	var raw []byte
	var space string
	if len(rawVector) > 0 {
		if len(rawVector) != vectorDimensions*4 {
			return v, errors.New("向量维度与固定空间不一致")
		}
		for i := 0; i < len(rawVector); i += 4 {
			x := math.Float32frombits(binary.LittleEndian.Uint32(rawVector[i : i+4]))
			if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
				return v, errors.New("向量包含非有限值")
			}
		}
		raw = rawVector
		space = rawVectorSpace
	} else {
		var vector []float32
		if err = nodeDecode(root, "embedding", &vector); err != nil {
			return v, err
		}
		if len(vector) > 0 {
			if len(vector) != vectorDimensions {
				return v, errors.New("向量维度与固定空间不一致")
			}
			space, err = nodeString(root, "embedding_space")
			if err != nil {
				return v, err
			}
			raw = make([]byte, len(vector)*4)
			for i, x := range vector {
				if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
					return v, errors.New("向量包含非有限值")
				}
				binary.LittleEndian.PutUint32(raw[i*4:], math.Float32bits(x))
			}
		}
	}
	if len(raw) > 0 {
		digest := sha256.Sum256(raw)
		encoded := encodeVectorBytes(raw)
		if err = s.write(stageCtx, func(tx *sql.Tx) error {
			var expected string
			if e := tx.QueryRowContext(stageCtx, "SELECT space FROM generations WHERE seq=?", genSeq).Scan(&expected); e != nil {
				return e
			}
			if space != expected {
				return errors.New("向量空间不匹配")
			}
			_, e := tx.ExecContext(stageCtx, "INSERT INTO vectors(organization,data,digest) VALUES(?,?,?)", orgID, encoded, digest[:])
			return e
		}); err != nil {
			return v, err
		}
	}

	dependency := func(n streamjson.Node) error {
		var ref semantics.CandidateReference
		if err := n.DecodeSmall(&ref, 64*1024); err != nil {
			return err
		}
		if ref.ID == "" || ref.ID == v.Asset {
			return nil
		}
		return s.write(stageCtx, func(tx *sql.Tx) error {
			depEpoch := ref.SourceEpoch
			if depEpoch == 0 {
				if e := tx.QueryRowContext(stageCtx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?), 0)", ref.ID).Scan(&depEpoch); e != nil {
					return e
				}
			}
			_, e := tx.ExecContext(stageCtx, "INSERT INTO dependencies(organization,asset,revision,source_epoch,snapshot) VALUES(?,?,?,?,?) ON CONFLICT(organization,asset,revision,snapshot) DO UPDATE SET source_epoch=CASE WHEN dependencies.source_epoch=0 THEN excluded.source_epoch ELSE dependencies.source_epoch END", orgID, ref.ID, ref.Revision, depEpoch, ref.OrganizationSnapshot)
			return e
		})
	}
	for _, pair := range []struct {
		n   streamjson.Node
		key string
	}{{root, "input_assets"}, {work, "candidates"}} {
		if pair.n.Kind == 0 {
			continue
		}
		if err = visitArray(pair.n, pair.key, dependency); err != nil {
			return v, err
		}
	}
	if err = visitArray(analysis, "inferred_contexts", func(n streamjson.Node) error {
		var c semantics.InferredContext
		if e := n.DecodeSmall(&c, 64*1024); e != nil {
			return e
		}
		kd, _ := streamjson.FoldedDigest(strings.NewReader(c.Key))
		vd, _ := streamjson.FoldedDigest(strings.NewReader(c.Value))
		return s.write(stageCtx, func(tx *sql.Tx) error {

			_, e := tx.ExecContext(stageCtx, "INSERT INTO organization_contexts(organization,ordinal,key,value) SELECT ?,coalesce(max(ordinal)+1,0),?,? FROM organization_contexts WHERE organization=?", orgID, kd[:], vd[:], orgID)
			return e
		})
	}); err != nil {
		return v, err
	}

	rec, _, orgSchema, _, _, err := decodeRecordFromStreamDoc(root)
	if err != nil {
		return v, err
	}
	hdrBlob, err := encodeCompactHeader(rec, genSpace, hasOrg, orgSchema)
	if err != nil {
		return v, err
	}
	if err = s.stageGraph(stageCtx, v, orgID, analysis, indexedOrg, hasOrg); err != nil {
		return v, err
	}
	err = s.write(stageCtx, func(tx *sql.Tx) error {
		if _, e := tx.ExecContext(stageCtx, "INSERT INTO organization_headers(organization,data) VALUES(?,?)", orgID, hdrBlob); e != nil {
			return e
		}
		_, e := tx.ExecContext(stageCtx, "UPDATE organizations SET state='ready' WHERE id=?", orgID)
		return e
	})
	return v, err
}

func visitArray(root streamjson.Node, key string, fn func(streamjson.Node) error) error {
	n, ok, err := root.Field(key)
	if err != nil {
		return err
	}
	if !ok || n.Kind == 'n' {
		return nil
	}
	if n.Kind != '[' {
		return errors.New("派生数组格式无效")
	}
	c := n.Children()
	for {
		x, e := c.Next()
		if e == io.EOF {
			return nil
		}
		if e != nil {
			return e
		}
		if e = fn(x); e != nil {
			return e
		}
	}
}

func (s *Store) PublishOrganization(ctx context.Context, v OrganizationVersion) error {
	orgID, err := parseIntID(v.ID)
	if err != nil {
		return sql.ErrNoRows
	}
	if err := s.awaitReclaim(ctx); err != nil {
		return err
	}
	s.organizationMu.Lock()
	defer s.organizationMu.Unlock()
	header, err := s.RecordHeader(ctx, v)
	if err != nil {
		return err
	}
	if err := s.boundDelta(ctx); err != nil {
		return err
	}
	var rejected error
	var pubSpace string
	err = contract.Commit(ctx, func() error {
		return s.writeVectorInputs(ctx, func(tx *sql.Tx) error {
			if err := checkAccess(ctx, tx); err != nil {
				return err
			}
			var genSeq, expectedID int64
			var generation, gstate, genSpace, asset, state string
			var revision uint64
			if err := tx.QueryRowContext(ctx, `SELECT o.gen_id,g.id,g.state,g.space,o.asset,o.revision,o.state,o.expected
 FROM organizations o JOIN generations g ON g.seq=o.gen_id WHERE o.id=?`, orgID).Scan(&genSeq, &generation, &gstate, &genSpace, &asset, &revision, &state, &expectedID); err != nil {
				return err
			}
			pubSpace = genSpace
			if err := checkOrganizationExecution(ctx, tx, asset); err != nil {
				return err
			}
			if err := checkOrganizationCoverage(ctx, tx, asset, revision, generation); err != nil {
				return err
			}
			if generation != v.Generation || asset != v.Asset || revision != v.Revision {
				return errors.New("派生发布身份不一致")
			}
			var currentID int64
			err := tx.QueryRowContext(ctx, "SELECT id FROM organizations WHERE gen_id=? AND asset=? AND state='active'", genSeq, asset).Scan(&currentID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if currentID == orgID {
				return nil
			}
			var headID int64
			if err = tx.QueryRowContext(ctx, "SELECT coalesce((SELECT organization FROM organization_heads WHERE gen_id=? AND asset=?), ?)", genSeq, asset, currentID).Scan(&headID); err != nil {
				return err
			}
			if state != "ready" {
				return errors.New("派生结果已被替换")
			}
			// 永久失效与回收登记同一事务提交；临时错误或取消仍保留可重试候选。
			reject := func(reason error) error {
				rejected = reason
				return s.retireOrganization(ctx, tx, orgID)
			}
			if headID != expectedID {
				return reject(errors.New("派生结果已被替换"))
			}
			var actual uint64
			var lifecycleInt int
			if err = tx.QueryRowContext(ctx, "SELECT revision,lifecycle_state FROM searchable_assets WHERE id=?", asset).Scan(&actual, &lifecycleInt); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return reject(ErrNotFound)
				}
				return err
			}
			if actual != revision {
				return reject(errors.New("语义来源已变化"))
			}
			if gstate == "retired" {
				return reject(errors.New("派生世代已退出使用"))
			}
			valid, err := organizationInputsCurrentScope(ctx, tx, orgID, true)
			if err != nil {
				return err
			}
			if !valid {
				return reject(errors.New("语义判断的实际输入已变化"))
			}
			// Retire previous active organization BEFORE activating orgID so organizations_active stays unique.
			if currentID != 0 {
				if _, err = tx.ExecContext(ctx, "UPDATE organizations SET state='retired' WHERE id=?", currentID); err != nil {
					return err
				}
				s.bumpVectorDepletion()
				if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('organization',?,'replaced')", formatIntID(currentID)); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "DELETE FROM vector_delta WHERE organization=?", currentID); err != nil {
					return err
				}
			}
			var pubSeq int64
			if err = tx.QueryRowContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key='pub_seq' RETURNING value").Scan(&pubSeq); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "UPDATE organizations SET state='active',pub_seq=? WHERE id=?", pubSeq, orgID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM organization_heads WHERE gen_id=? AND asset=?", genSeq, asset); err != nil {
				return err
			}
			resVec, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO vector_delta(organization,space) SELECT ?,? WHERE EXISTS(SELECT 1 FROM vectors WHERE organization=?)", orgID, genSpace, orgID)
			if err != nil {
				return err
			}
			addedDelta, _ := resVec.RowsAffected()
			if currentID != 0 || !s.isSpaceDepletionCleanAt(genSpace, s.vecDepleteSeq.Load()) {
				if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) VALUES('vector_pack',?,'published')", genSpace); err != nil {
					return err
				}
			} else if addedDelta > 0 {
				if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) SELECT 'vector_pack',?,'published' WHERE (SELECT count(*) FROM vector_delta WHERE space=?)>=256", genSpace, genSpace); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, "UPDATE derived_state SET epoch=epoch+1 WHERE singleton=1"); err != nil {
				return err
			}
			complete := header.HasSemanticResult()
			if complete && header.SemanticReceipt.Status == semantics.SubmissionUncertain {
				if _, err = tx.ExecContext(ctx, `INSERT INTO organization_execution(asset,revision,generation,uncertain_state,last_block_reason)
 VALUES(?,?,?,1,'') ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,generation=excluded.generation,uncertain_state=1,last_block_reason=''`, asset, revision, generation); err != nil {
					return err
				}
			}
			if complete || lifecycleInt != 0 {
				if _, err = tx.ExecContext(ctx, "DELETE FROM semantic_jobs WHERE asset=? AND revision=?", asset, revision); err != nil {
					return err
				}
				// 完成发布同时结束占用；保留身份仅用于已接受结果的只读重放。
				if _, err = tx.ExecContext(ctx, "UPDATE organization_execution SET expires=0 WHERE asset=?", asset); err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,0,?,0,0)", asset, v.Snapshot)
			return err
		})
	})
	if err != nil {
		return err
	}
	if rejected != nil {
		return rejected
	}
	_ = pubSpace
	return nil
}

// Dependencies are checked recursively at read/publication time. UNION uses a
// disk-backed visited set, so cycles and high fan-out do not grow a Go map.
func organizationInputsCurrent(ctx context.Context, q queryer, id int64) (bool, error) {
	return organizationInputsCurrentScope(ctx, q, id, false)
}

func organizationInputsCurrentScope(ctx context.Context, q queryer, id int64, allowArchivedRoot bool) (bool, error) {
	cacheKey := id * 2
	if allowArchivedRoot {
		cacheKey++
	}
	var snapCache *orgValidityCache
	if snap, ok := ctx.Value(snapshotKey{}).(snapshot); ok && snap.tx == q {
		snapCache = snap.validOrgs
		if cached, hit := snapCache.get(cacheKey); hit {
			if cached {
				if allowArchivedRoot {
					recordDeliveryAllowArchived(ctx)
				}
				recordDeliveryOrg(ctx, id)
			}
			return cached, nil
		}
	}
	rootView := "live_assets"
	if allowArchivedRoot {
		rootView = "searchable_assets"
	}
	var invalid int
	err := q.QueryRowContext(ctx, `WITH RECURSIVE closure(id, is_root) AS (
 SELECT ?, 1
 UNION
 SELECT target.id, 0 FROM closure x
  JOIN dependencies d ON d.organization=x.id
  JOIN organizations o ON o.id=x.id
  JOIN organizations target ON target.gen_id=o.gen_id AND target.asset=d.asset AND target.state='active'
 WHERE d.snapshot<>''
) SELECT EXISTS(
 SELECT 1 FROM closure x
  JOIN organizations o ON o.id=x.id
  LEFT JOIN `+rootView+` root_owner ON x.is_root=1 AND root_owner.id=o.asset
  LEFT JOIN live_assets dep_owner ON x.is_root=0 AND dep_owner.id=o.asset
 WHERE (x.is_root=1 AND (root_owner.id IS NULL OR root_owner.revision<>o.revision))
    OR (x.is_root=0 AND (dep_owner.id IS NULL OR dep_owner.revision<>o.revision))
    OR coalesce((SELECT revision FROM source_epochs WHERE id=o.asset),0)<>o.source_epoch
 UNION ALL
 SELECT 1 FROM closure x
  JOIN dependencies d ON d.organization=x.id
  JOIN organizations owner ON owner.id=x.id
  LEFT JOIN live_assets a ON a.id=d.asset
  LEFT JOIN organizations target ON target.gen_id=owner.gen_id AND target.asset=d.asset AND target.state='active'
 WHERE a.id IS NULL OR (d.revision<>0 AND a.revision<>d.revision) OR coalesce((SELECT revision FROM source_epochs WHERE id=d.asset),0)<>d.source_epoch OR (d.snapshot<>'' AND (target.snapshot IS NULL OR target.snapshot<>d.snapshot OR target.revision<>a.revision)))`, id).Scan(&invalid)
	valid := invalid == 0 && err == nil
	if err == nil && snapCache != nil {
		snapCache.put(cacheKey, valid)
	}
	if valid {
		if allowArchivedRoot {
			recordDeliveryAllowArchived(ctx)
		}
		recordDeliveryOrg(ctx, id)
	}
	return invalid == 0, err
}

func (s *Store) AbandonStagedOrganization(ctx context.Context, v OrganizationVersion) error {
	orgID, err := parseIntID(v.ID)
	if err != nil {
		return nil
	}
	// 事务不可用时保留持久暂存归属，重开后由 recoverStage 接管。
	// 当前实例仍能写时，短暂重试后交给同一维护队列。
	clean, cancel := context.WithTimeout(withBookkeepingSeq(context.WithoutCancel(ctx)), 2*time.Second)
	defer cancel()
	var first error
	for attempt := 0; attempt < 3; attempt++ {
		entered := false
		err = s.write(clean, func(tx *sql.Tx) error {
			entered = true
			var state string
			e := tx.QueryRowContext(clean, "SELECT state FROM organizations WHERE id=?", orgID).Scan(&state)
			if errors.Is(e, sql.ErrNoRows) || e == nil && state != "staging" && state != "ready" {
				return nil
			}
			if e != nil {
				return e
			}
			return s.retireOrganization(clean, tx, orgID)
		})
		if err == nil {
			s.wakeMaintenance()
			return first
		}
		if !entered || s.isShuttingDown() {
			return errors.Join(first, err)
		}
		if first == nil {
			first = err
		}
		if attempt < 2 {
			select {
			case <-clean.Done():
				return errors.Join(first, clean.Err())
			case <-time.After(time.Duration(attempt+1) * 100 * time.Millisecond):
			}
		}
	}
	handoff := s.write(clean, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(clean, "DELETE FROM staging_owners WHERE kind='organization' AND id=?", v.ID)
		return e
	})
	if handoff == nil {
		s.wakeMaintenance()
	}
	return errors.Join(first, handoff)
}

func (s *Store) CurrentOrganization(ctx context.Context, generation, asset string) (OrganizationVersion, error) {
	return s.CurrentOrganizationScope(ctx, generation, asset, false)
}

func (s *Store) CurrentOrganizationScope(ctx context.Context, generation, asset string, includeArchived bool) (OrganizationVersion, error) {
	viewName := "live_assets"
	if includeArchived {
		viewName = "searchable_assets"
	}
	var v OrganizationVersion
	err := s.view(ctx, func(q queryer) error {
		var orgID, expectedID int64
		var lifecycleInt int
		err := q.QueryRowContext(ctx, `SELECT o.id,g.id,o.asset,o.revision,o.snapshot,o.status,o.work_id,o.expected,a.lifecycle_state
 FROM generations g
 CROSS JOIN organizations o ON o.gen_id=g.seq AND o.asset=? AND o.state='active'
 CROSS JOIN `+viewName+` a ON a.id=o.asset AND a.revision=o.revision
 WHERE g.id=?`, asset, generation).Scan(&orgID, &v.Generation, &v.Asset, &v.Revision, &v.Snapshot, &v.Status, &v.WorkID, &expectedID, &lifecycleInt)
		if err != nil {
			return err
		}
		valid, err := organizationInputsCurrentScope(ctx, q, orgID, includeArchived && lifecycleInt == 1)
		if err != nil {
			return err
		}
		if !valid {
			return ErrNotFound
		}
		v.ID = formatIntID(orgID)
		v.Expected = formatIntID(expectedID)
		return nil
	})
	return v, err
}
