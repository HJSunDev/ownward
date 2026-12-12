package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

var _ contract.BoundedAssets = (*Store)(nil)
var ErrNotFound = errors.New("信息不存在或版本已失效")

const ErrPurgedReplayMessage = "该操作目标已被彻底擦除，不再重放"

type AssetWrite struct {
	Submitted         []RuneInterval
	KeepOriginal      bool // Trusted owner edit: preserve source evidence in this transaction.
	DeferOrganization bool
	Meta              contract.AssetMeta
	Payload           Staged
	ExpectedRevision  uint64
}

func decodeLifecycleState(v int) string {
	if v == 1 {
		return "archived"
	}
	return "active"
}

func decodeRetrievalTier(v int) string {
	if v == 1 {
		return "quiet"
	}
	return "normal"
}

// Publish 将可见版本、后续组织工作、回收任务和回执一同提交。
// 权限层通过既有 CommitGuard 在短事务外保持授权与撤销的顺序。
func (s *Store) Publish(ctx context.Context, receipt contract.MutationReceipt, values []AssetWrite) error {
	return s.publish(ctx, receipt, values, nil, nil)
}

func (s *Store) publish(ctx context.Context, receipt contract.MutationReceipt, values []AssetWrite, before, after func(*sql.Tx) error) error {
	if s.isShuttingDown() {
		return ErrStoreShuttingDown
	}
	if len(values) > 20 || len(receipt.Results) == 0 || len(receipt.Results) > 20 {
		return errors.New("批量变更数量无效")
	}
	if err := validOperation(receipt.Operation); err != nil {
		return err
	}
	if err := s.awaitReclaim(ctx); err != nil {
		return err
	}
	for _, v := range values {
		if err := s.prepareLexical(ctx, v.Payload, v.Meta.ID); err != nil {
			return err
		}
	}
	return contract.Commit(ctx, func() error {
		return s.writeVectorInputs(ctx, func(tx *sql.Tx) error {
			if s.isShuttingDown() {
				return ErrStoreShuttingDown
			}
			if err := checkAccess(ctx, tx); err != nil {
				return err
			}
			_, found, err := lookupReceipt(ctx, tx, receipt.Operation)
			if err != nil || found {
				return err
			}
			if before != nil {
				if err = before(tx); err != nil {
					return err
				}
			}
			var curDelEpoch uint64
			if err = tx.QueryRowContext(ctx, "SELECT "+currentDeletionEpochSQL).Scan(&curDelEpoch); err != nil {
				return err
			}
			seen := map[string]bool{}
			next := 0
			results := make([]productOutcome, len(receipt.Results))
			for i, result := range receipt.Results {
				results[i].MutationOutcome = result
			}
			for index, outcome := range results {
				if outcome.Error != "" {
					continue
				}
				if next >= len(values) {
					return errors.New("回执与提交资产不一致")
				}
				v := values[next]
				results[index].Submitted = v.Submitted
				next++
				m := v.Meta
				if m.ID != outcome.Asset.ID || m.Revision != outcome.Asset.Revision {
					return errors.New("回执与提交资产不一致")
				}
				if m.ID == "" || seen[m.ID] || m.Revision == 0 || m.CreatedAt.IsZero() || m.UpdatedAt.Before(m.CreatedAt) {
					return errors.New("资产身份或时间无效")
				}
				if _, err = domain.ParseKind(string(m.Kind)); err != nil {
					return err
				}
				seen[m.ID] = true
				var purged bool
				if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM purge_targets t JOIN purge_operations o ON o.id=t.operation WHERE t.asset=? AND o.scope='asset' AND o.state IN ('cleaning','completed'))", m.ID).Scan(&purged); err != nil {
					return err
				}
				if purged {
					return ErrNotFound
				}

				var state, operation, stagedAsset string
				var bytes int64
				var stagedEpoch uint64
				var hash string
				var scrubbing bool
				if err = tx.QueryRowContext(ctx, "SELECT state,operation,asset_id,source_epoch,content_bytes,digest,EXISTS(SELECT 1 FROM scrub_payloads WHERE payload=payloads.id) FROM payloads WHERE id=?", v.Payload.ID).Scan(&state, &operation, &stagedAsset, &stagedEpoch, &bytes, &hash, &scrubbing); err != nil {
					return err
				}
				if state != "ready" || scrubbing || operation != v.Payload.Operation || operation != operationKey(receipt.Operation) || (stagedAsset != "" && stagedAsset != m.ID) {
					return errors.New("暂存不属于当前操作或尚未完成")
				}
				if v.ExpectedRevision > 0 && stagedEpoch > 0 {
					var curSourceEpoch uint64
					if err = tx.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?),0)", m.ID).Scan(&curSourceEpoch); err != nil {
						return err
					}
					if curSourceEpoch != stagedEpoch {
						return errors.New("信息来源纪元在预暂存期间已变化，请刷新后重试")
					}
				}

				var rev uint64
				var created, oldPayload string
				var lifecycleInt int
				err = tx.QueryRowContext(ctx, "SELECT revision,created,payload,lifecycle_state FROM searchable_assets WHERE id=?", m.ID).Scan(&rev, &created, &oldPayload, &lifecycleInt)
				if _, lsErr := tx.ExecContext(ctx, "INSERT OR IGNORE INTO lexical_stats VALUES(1,0,0)"); lsErr != nil {
					return lsErr
				}
				if v.ExpectedRevision == 0 {
					if !errors.Is(err, sql.ErrNoRows) || m.Revision != 1 {
						return errors.New("新建资产已存在或版本无效")
					}
					oldPayload = ""
					var invalid int
					if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM explicit_links l LEFT JOIN live_assets a ON a.id=l.target WHERE l.payload=? AND l.target<>? AND a.id IS NULL", v.Payload.ID, m.ID).Scan(&invalid); err != nil {
						return err
					}
					if invalid > 0 {
						if receipt.Operation.Kind == "ownward_create_batch" {
							results[index] = productOutcome{MutationOutcome: contract.MutationOutcome{Error: "明确关系的目标已不可用"}}
							if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO reclaim_jobs(payload,reason,asset_id,created_del_epoch) VALUES(?,'rejected',?,?)`, v.Payload.ID, m.ID, curDelEpoch); err != nil {
								return err
							}
							continue
						}
						return errors.New("明确关系的目标已不可用")
					}
					if _, err = tx.ExecContext(ctx, "UPDATE lexical_stats SET documents=documents+1 WHERE singleton=1"); err != nil {
						return err
					}
				} else {
					if errors.Is(err, sql.ErrNoRows) || lifecycleInt != 0 {
						return ErrNotFound
					}
					if err != nil {
						return err
					}
					if rev != v.ExpectedRevision || m.Revision != rev+1 || created != stamp(m.CreatedAt) {
						return errors.New("信息版本已变化，不能覆盖")
					}
					// Carried-forward explicit_relations targets already present on oldPayload are
					// exempted even if the remote target is now archived or purged (§4.2.3 #1).
					var invalid int
					if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM explicit_links l
 LEFT JOIN live_assets a ON a.id=l.target
 WHERE l.payload=? AND l.target<>? AND a.id IS NULL
   AND NOT EXISTS(SELECT 1 FROM explicit_links old_l WHERE old_l.payload=? AND old_l.target=l.target)`, v.Payload.ID, m.ID, oldPayload).Scan(&invalid); err != nil {
						return err
					}
					if invalid > 0 {
						return errors.New("明确关系的目标已不可用")
					}
					if v.KeepOriginal {
						if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO asset_originals VALUES(?,?,?)", m.ID, rev, oldPayload); err != nil {
							return err
						}
					}
					if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO reclaim_jobs(payload,reason,asset_id,created_del_epoch) SELECT ?,'superseded',?,? WHERE NOT EXISTS(SELECT 1 FROM asset_originals WHERE payload=?)", oldPayload, m.ID, curDelEpoch, oldPayload); err != nil {
						return err
					}
					if _, err = tx.ExecContext(ctx, "UPDATE lexical_stats SET terms=max(0,terms-coalesce((SELECT max(length,0) FROM lexical_documents WHERE payload=?),0)) WHERE singleton=1", oldPayload); err != nil {
						return err
					}
					s.bumpVectorDepletion()
				}
				if _, err = tx.ExecContext(ctx, "UPDATE lexical_stats SET terms=terms+coalesce((SELECT max(length,0) FROM lexical_documents WHERE payload=?),0) WHERE singleton=1", v.Payload.ID); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "INSERT INTO source_epochs(id,revision) SELECT id,1 FROM (SELECT ? AS id UNION SELECT target FROM explicit_links WHERE payload IN (?,?) AND qualifies=1) WHERE true ON CONFLICT(id) DO UPDATE SET revision=source_epochs.revision+1", m.ID, oldPayload, v.Payload.ID); err != nil {
					return err
				}
				var newAssetSourceEpoch uint64
				if err = tx.QueryRowContext(ctx, "SELECT revision FROM source_epochs WHERE id=?", m.ID).Scan(&newAssetSourceEpoch); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "INSERT INTO assets(id,revision,created,updated,kind,payload) VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET revision=excluded.revision,updated=excluded.updated,kind=excluded.kind,payload=excluded.payload", m.ID, m.Revision, stamp(m.CreatedAt), stamp(m.UpdatedAt), m.Kind, v.Payload.ID); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "UPDATE payloads SET state='published',asset_id=?,source_epoch=? WHERE id=?", m.ID, newAssetSourceEpoch, v.Payload.ID); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "INSERT INTO semantic_jobs VALUES(?,?,'asset_changed') ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,reason=excluded.reason", m.ID, m.Revision); err != nil {
					return err
				}
				if oldPayload != "" {
					if err = s.carryBodyVectorTx(ctx, tx, m.ID, m.Revision, newAssetSourceEpoch, oldPayload, v.Payload.ID); err != nil {
						return err
					}
				}
				if v.DeferOrganization {
					_, err = tx.ExecContext(ctx, "INSERT INTO organization_execution(asset) VALUES(?) ON CONFLICT(asset) DO UPDATE SET request_id='',token='',expires=0,attempts=0,max_attempts=0,tokens_used=0,max_tokens=0,uncertain_state=0,last_block_reason='',covered_end_rune=0", m.ID)
				} else {
					_, err = tx.ExecContext(ctx, "DELETE FROM organization_execution WHERE asset=?", m.ID)
				}
				if err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget) VALUES(?,?,'',0)`, m.ID, m.Revision); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor)
 SELECT DISTINCT target,0,'',0,0 FROM explicit_links WHERE payload IN (?,?) AND qualifies=1 AND target<>?`, oldPayload, v.Payload.ID, m.ID); err != nil {
					return err
				}
				// Re-enqueue live external targets affected by outgoing qualifies changes and reset their budget counters (§4.1.2 #1).
				if _, err = tx.ExecContext(ctx, `INSERT INTO semantic_jobs(asset,revision,reason)
 SELECT DISTINCT b.id,b.revision,'qualifier_changed'
 FROM explicit_links l JOIN live_assets b ON b.id=l.target
 WHERE l.payload IN (?,?) AND l.qualifies=1 AND l.target<>?
 ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,reason=excluded.reason`, oldPayload, v.Payload.ID, m.ID); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, `UPDATE organization_execution
 SET request_id='',token='',expires=0,attempts=0,max_attempts=0,tokens_used=0,max_tokens=0,uncertain_state=0,last_block_reason='',covered_end_rune=0
 WHERE asset IN (SELECT DISTINCT target FROM explicit_links WHERE payload IN (?,?) AND qualifies=1 AND target<>?)`, oldPayload, v.Payload.ID, m.ID); err != nil {
					return err
				}
			}
			if next != len(values) {
				return errors.New("回执缺失成功结果")
			}
			if after != nil {
				if err = after(tx); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key='asset_epoch'"); err != nil {
				return err
			}
			encoded, err := json.Marshal(results)
			if err != nil {
				return err
			}
			return writeRawReceipt(ctx, tx, receipt.Operation, encoded)
		})
	})
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func validOperation(op contract.OperationIdentity) error {
	if op.ID == "" || strings.IndexByte(op.ID, 0) >= 0 || op.System == "" || op.Principal == "" || op.Kind == "" || op.Digest == "" || op.Generation == 0 {
		return errors.New("操作身份不完整")
	}
	return nil
}

func operationKey(op contract.OperationIdentity) string {
	b, _ := json.Marshal([]string{op.System, op.Principal, op.ID})
	return string(b)
}

func OperationKey(op contract.OperationIdentity) (string, error) {
	if err := validOperation(op); err != nil {
		return "", err
	}
	return operationKey(op), nil
}

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func lookupRawReceipt(ctx context.Context, q querier, op contract.OperationIdentity) (uint64, []byte, bool, error) {
	var savedGen uint64
	var savedKind, savedDigest string
	var data []byte
	err := q.QueryRowContext(ctx, "SELECT generation,kind,digest,results FROM operation_receipts WHERE system=? AND principal=? AND id=?", op.System, op.Principal, op.ID).Scan(&savedGen, &savedKind, &savedDigest, &data)
	if err == nil {
		if savedKind != op.Kind || savedDigest != op.Digest {
			return 0, nil, false, errors.New("同一操作不能更换内容")
		}
		return savedGen, data, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, nil, false, err
	}
	var generation uint64
	if err = q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='operation_generation'").Scan(&generation); err != nil {
		return 0, nil, false, err
	}
	if op.Generation != 0 && generation != op.Generation {
		return 0, nil, false, contract.ErrOperationExpired
	}
	return 0, nil, false, nil
}

func writeRawReceipt(ctx context.Context, tx *sql.Tx, op contract.OperationIdentity, encoded []byte) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO operation_receipts VALUES(?,?,?,?,?,?,?)", op.System, op.Principal, op.ID, op.Generation, op.Kind, op.Digest, encoded)
	return err
}

func lookupReceipt(ctx context.Context, q querier, op contract.OperationIdentity) (contract.MutationReceipt, bool, error) {
	r := contract.MutationReceipt{Operation: op}
	savedGen, data, found, err := lookupRawReceipt(ctx, q, op)
	if err != nil || !found {
		return r, false, err
	}
	r.Operation.Generation = savedGen
	if err = json.Unmarshal(data, &r.Results); err != nil {
		return r, false, err
	}
	for i := range r.Results {
		if r.Results[i].Purged && r.Results[i].Error == "" {
			r.Results[i].Error = ErrPurgedReplayMessage
		}
	}
	return r, true, nil
}

func (s *Store) MutationReceipt(ctx context.Context, op contract.OperationIdentity) (contract.MutationReceipt, bool, error) {
	if err := validOperation(op); err != nil {
		return contract.MutationReceipt{}, false, err
	}
	c, release, err := s.reader(ctx)
	if err != nil {
		return contract.MutationReceipt{}, false, err
	}
	defer release()
	return lookupReceipt(ctx, c, op)
}

const assetColumns = "a.id,a.revision,a.created,a.updated,a.kind,a.lifecycle_state,a.retrieval_tier,a.archived_at,a.archive_op,p.content_bytes,p.digest"

type scanner interface{ Scan(...any) error }

func scanMeta(row scanner, extra ...any) (contract.AssetMeta, error) {
	var m contract.AssetMeta
	var created, updated string
	var lifecycleInt, tierInt int
	fields := []any{&m.ID, &m.Revision, &created, &updated, &m.Kind, &lifecycleInt, &tierInt, &m.ArchivedAt, &m.ArchiveOp, &m.ContentBytes, &m.ContentSHA256}
	err := row.Scan(append(fields, extra...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	m.LifecycleState = decodeLifecycleState(lifecycleInt)
	m.RetrievalTier = decodeRetrievalTier(tierInt)
	m.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return m, err
	}
	m.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	return m, err
}

func (s *Store) ReadAssetMeta(ctx context.Context, id string, revision uint64) (contract.AssetMeta, error) {
	return s.ReadAssetMetaScope(ctx, id, revision, false)
}

func (s *Store) ReadAssetMetaScope(ctx context.Context, id string, revision uint64, includeArchived bool) (out contract.AssetMeta, err error) {
	viewName := "live_assets"
	if includeArchived {
		viewName = "searchable_assets"
	}
	err = s.view(ctx, func(q queryer) error {
		var e error
		out, e = scanMeta(q.QueryRowContext(ctx, "SELECT "+assetColumns+" FROM "+viewName+" a JOIN payloads p ON p.id=a.payload WHERE a.id=? AND (?=0 OR a.revision=?)", id, revision, revision))
		if e == nil {
			if includeArchived && out.LifecycleState == "archived" {
				recordDeliveryAllowArchived(ctx)
			}
			e = recordDeliveryAssetQueryer(ctx, q, out.ID)
		}
		return e
	})
	if err != nil {
		return contract.AssetMeta{}, err
	}
	return out, nil
}

func (s *Store) ScanAssets(ctx context.Context, after string, pageBudget int) (contract.AssetPage, error) {
	return s.scanAssetsFromView(ctx, after, pageBudget, false)
}

func (s *Store) ScanRebuildAssets(ctx context.Context, after string, pageBudget int) (contract.AssetPage, error) {
	return s.scanAssetsFromView(ctx, after, pageBudget, true)
}

func (s *Store) scanAssetsFromView(ctx context.Context, after string, pageBudget int, includeArchived bool) (contract.AssetPage, error) {
	var out contract.AssetPage
	if pageBudget < 1024 || pageBudget > 1024*1024 {
		return out, errors.New("页面预算必须在1KiB至1MiB之间")
	}
	done, err := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, int64(pageBudget), false)
	if err != nil {
		return out, err
	}
	defer done()
	c, release, err := s.reader(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	tx, err := c.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	// Rebuild has its own catch-up phase. Its durable key is the last asset ID.
	cursor := assetCursor{Last: after}
	if !includeArchived {
		var epoch uint64
		if err = tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='asset_epoch'").Scan(&epoch); err != nil {
			return out, err
		}
		cursor = assetCursor{Epoch: epoch, Principal: contract.AuthenticationDigest(ctx)}
		if after != "" {
			if len(after) > 1400 {
				return out, errors.New("列表游标无效")
			}
			encoded, e := base64.RawURLEncoding.DecodeString(after)
			if e != nil || len(encoded) > 1024 || json.Unmarshal(encoded, &cursor) != nil || cursor.Epoch != epoch || cursor.Principal != contract.AuthenticationDigest(ctx) {
				return out, errors.New("列表游标已失效，请重新读取")
			}
		}
	}
	viewName := "live_assets"
	if includeArchived {
		viewName = "searchable_assets"
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+assetColumns+" FROM "+viewName+" a JOIN payloads p ON p.id=a.payload WHERE a.id>? ORDER BY a.id", cursor.Last)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	used := 0
	for rows.Next() {
		m, e := scanMeta(rows)
		if e != nil {
			return out, e
		}
		size := len(m.ID) + len(m.ContentSHA256) + len(m.Kind) + 192
		if used+size > pageBudget {
			if len(out.Items) == 0 {
				return out, errors.New("单项元数据超过页面预算")
			}
			cursor.Last = out.Items[len(out.Items)-1].ID
			out.Next = cursor.Last
			if !includeArchived {
				encoded, _ := json.Marshal(cursor)
				out.Next = base64.RawURLEncoding.EncodeToString(encoded)
			}
			break
		}
		out.Items = append(out.Items, m)
		used += size
	}
	return out, rows.Err()
}

type assetCursor struct {
	Last      string
	Epoch     uint64
	Principal string
}

type chunkReader struct {
	ctx             context.Context
	rows            *sql.Rows
	current         []byte
	release         func()
	closed          bool
	verifyIntegrity bool
	nextOrd         int
	seenBytes       int64
	expectedBytes   int64
	expectedDigest  string
	hasher          hash.Hash
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.closed {
		return 0, io.EOF
	}
	if err := r.ctx.Err(); err != nil {
		r.Close()
		return 0, err
	}
	for len(r.current) == 0 {
		if !r.rows.Next() {
			err := r.rows.Err()
			r.Close()
			if err != nil {
				return 0, err
			}
			if r.verifyIntegrity {
				if r.seenBytes != r.expectedBytes {
					return 0, fmt.Errorf("%w: 原文分块长度不一致（已读 %dB，预期 %dB）", io.ErrUnexpectedEOF, r.seenBytes, r.expectedBytes)
				}
				if r.hasher != nil && len(r.expectedDigest) == 64 && !strings.EqualFold(hex.EncodeToString(r.hasher.Sum(nil)), r.expectedDigest) {
					return 0, fmt.Errorf("%w: 原文分块摘要与已提交权威记录不一致", io.ErrUnexpectedEOF)
				}
			}
			return 0, io.EOF
		}
		if r.verifyIntegrity {
			var ord int
			if err := r.rows.Scan(&ord, &r.current); err != nil {
				r.Close()
				return 0, err
			}
			if ord != r.nextOrd {
				r.Close()
				return 0, fmt.Errorf("%w: 原文分块序号缺失（预期 %d，实际 %d）", io.ErrUnexpectedEOF, r.nextOrd, ord)
			}
			r.nextOrd++
			r.seenBytes += int64(len(r.current))
			if r.verifyIntegrity && r.seenBytes > r.expectedBytes {
				r.Close()
				return 0, fmt.Errorf("%w: 原文分块超出声明长度（已读 %dB，预期 %dB）", io.ErrUnexpectedEOF, r.seenBytes, r.expectedBytes)
			}
			if r.hasher != nil {
				_, _ = r.hasher.Write(r.current)
			}
		} else {
			if err := r.rows.Scan(&r.current); err != nil {
				r.Close()
				return 0, err
			}
		}
	}
	n := copy(p, r.current)
	r.current = r.current[n:]
	return n, nil
}

func (r *chunkReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.current = nil
	err := r.rows.Close()
	r.release()
	return err
}

func (s *Store) openPart(ctx context.Context, id string, revision uint64, part int, includeArchived bool) (io.ReadCloser, error) {
	budgetDone, err := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, 2*ChunkBytes, false)
	if err != nil {
		return nil, err
	}
	tx, release, err := s.snapshotReader(ctx)
	if err != nil {
		budgetDone()
		return nil, err
	}
	finish := func() { release(); budgetDone() }
	viewName := "live_assets"
	if includeArchived {
		viewName = "searchable_assets"
	}
	var payload, digest string
	var expectedBytes int64
	var lifecycleInt int
	err = tx.QueryRowContext(ctx, `SELECT a.payload, a.lifecycle_state,
 CASE WHEN ?=0 THEN p.content_bytes ELSE p.details_bytes END,
 CASE WHEN ?=0 THEN p.digest ELSE '' END
 FROM `+viewName+` a JOIN payloads p ON p.id=a.payload
 WHERE a.id=? AND (?=0 OR a.revision=?)`, part, part, id, revision, revision).Scan(&payload, &lifecycleInt, &expectedBytes, &digest)
	if err != nil {
		finish()
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrNotFound
		}
		return nil, err
	}
	if includeArchived && lifecycleInt == 1 {
		recordDeliveryAllowArchived(ctx)
	}
	rows, err := tx.QueryContext(ctx, "SELECT ordinal, bytes FROM content_chunks WHERE payload=? AND part=? ORDER BY ordinal", payload, part)
	if err != nil {
		finish()
		return nil, err
	}
	digest = strings.TrimSpace(digest)
	var h hash.Hash
	if part == 0 && len(digest) == 64 {
		h = sha256.New()
	}
	return &chunkReader{
		ctx:             ctx,
		rows:            rows,
		release:         finish,
		verifyIntegrity: true,
		expectedBytes:   expectedBytes,
		expectedDigest:  digest,
		hasher:          h,
	}, nil
}

// OpenContentForUpdate verifies the immutable payload on each short read. Writers
// can stage its replacement without holding a read transaction across WAL checkpoints.
func (s *Store) OpenContentForUpdate(ctx context.Context, id string, revision uint64, includeArchived bool) (io.ReadCloser, error) {
	return s.openSelectedPart(ctx, id, revision, "", 0, includeArchived)
}

func (s *Store) openSelectedPart(ctx context.Context, id string, revision uint64, pinned string, part int, includeArchived bool) (io.ReadCloser, error) {
	view := "live_assets"
	if includeArchived {
		view = "searchable_assets"
	}
	var digest string
	var size int64
	resolve := func(q queryer) (string, error) {
		var payload string
		err := q.QueryRowContext(ctx, "SELECT a.payload,CASE WHEN ?=0 THEN p.content_bytes ELSE p.details_bytes END,CASE WHEN ?=0 THEN p.digest ELSE '' END FROM "+view+" a JOIN payloads p ON a.payload=p.id WHERE a.id=? AND a.revision=?", part, part, id, revision).Scan(&payload, &size, &digest)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && pinned != "" && pinned != payload) {
			return "", ErrNotFound
		}
		return payload, err
	}
	if err := s.view(ctx, func(q queryer) error { var e error; pinned, e = resolve(q); return e }); err != nil {
		return nil, err
	}
	return s.openOriginalPart(ctx, part, size, digest, resolve)
}

func (s *Store) OpenContent(ctx context.Context, id string, revision uint64) (io.ReadCloser, error) {
	return s.openPart(ctx, id, revision, 0, false)
}

func (s *Store) OpenContentScope(ctx context.Context, id string, revision uint64, includeArchived bool) (io.ReadCloser, error) {
	return s.openPart(ctx, id, revision, 0, includeArchived)
}

func (s *Store) OpenDetails(ctx context.Context, id string, revision uint64) (io.ReadCloser, error) {
	return s.openPart(ctx, id, revision, 1, false)
}

func (s *Store) OpenDetailsScope(ctx context.Context, id string, revision uint64, includeArchived bool) (io.ReadCloser, error) {
	return s.openPart(ctx, id, revision, 1, includeArchived)
}

func (s *Store) ReadRanges(ctx context.Context, id string, revision uint64, ranges []contract.ContentRange, w io.Writer) error {
	return s.ReadRangesScope(ctx, id, revision, ranges, w, false)
}

func (s *Store) ReadRangesScope(ctx context.Context, id string, revision uint64, ranges []contract.ContentRange, w io.Writer, includeArchived bool) error {
	budgetDone, err := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, 2*ChunkBytes, false)
	if err != nil {
		return err
	}
	defer budgetDone()
	tx, release, err := s.snapshotReader(ctx)
	if err != nil {
		return err
	}
	defer release()
	viewName := "live_assets"
	if includeArchived {
		viewName = "searchable_assets"
	}
	var payload string
	var length int64
	var lifecycleInt int
	if err = tx.QueryRowContext(ctx, "SELECT a.payload,p.content_bytes,a.lifecycle_state FROM "+viewName+" a JOIN payloads p ON p.id=a.payload WHERE a.id=? AND (?=0 OR a.revision=?)", id, revision, revision).Scan(&payload, &length, &lifecycleInt); err != nil {
		return err
	}
	if includeArchived && lifecycleInt == 1 {
		recordDeliveryAllowArchived(ctx)
	}
	var end int64
	for _, span := range ranges {
		if span.Offset < end || span.Length < 0 || span.Offset > length || span.Length > length-span.Offset {
			return errors.New("原文区间无效或顺序错误")
		}
		end = span.Offset + span.Length
	}
	for _, span := range ranges {
		for offset, remaining := span.Offset, span.Length; remaining > 0; {
			n := min(remaining, int64(ChunkBytes)-offset%int64(ChunkBytes))
			var block []byte
			if err = tx.QueryRowContext(ctx, "SELECT substr(bytes,?,?) FROM content_chunks WHERE payload=? AND part=0 AND ordinal=?", offset%int64(ChunkBytes)+1, n, payload, offset/int64(ChunkBytes)).Scan(&block); err != nil {
				return err
			}
			if int64(len(block)) != n {
				return io.ErrUnexpectedEOF
			}
			written, e := w.Write(block)
			if e != nil {
				return e
			}
			if written != len(block) {
				return io.ErrShortWrite
			}
			offset += n
			remaining -= n
		}
	}
	return nil
}
