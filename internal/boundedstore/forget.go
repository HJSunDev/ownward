package boundedstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
)

type ForgetTarget struct {
	ID       string
	Revision uint64
}

type ForgetProposalDetail struct {
	Receipt     contract.ForgetReceipt
	ConfirmCode string
}

func management(ctx context.Context, q querier) error {
	if e := checkAccess(ctx, q); e != nil {
		return e
	}
	if lease, ok := ctx.Value(accessKey{}).(accessLease); ok && lease.permission&4 == 0 {
		return errors.New("需要管理权限")
	}
	return nil
}

func canonicalForgetTargets(targets []contract.AssetVersion) ([]contract.AssetVersion, error) {
	if len(targets) == 0 || len(targets) > 64 {
		return nil, errors.New("遗忘目标数量必须在 1 至 64 之间")
	}
	out := make([]contract.AssetVersion, len(targets))
	seen := make(map[string]bool, len(targets))
	for i, t := range targets {
		id := strings.TrimSpace(t.ID)
		if id == "" || t.Revision == 0 {
			return nil, errors.New("遗忘目标身份或版本无效")
		}
		if seen[id] {
			return nil, errors.New("同一遗忘提议包含重复目标")
		}
		seen[id] = true
		out[i] = contract.AssetVersion{ID: id, Revision: t.Revision}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func computeForgetDigest(systemID string, sorted []contract.AssetVersion) string {
	h := sha256.New()
	h.Write([]byte("forget-digest-v2\x00"))
	h.Write([]byte(systemID))
	for _, t := range sorted {
		h.Write([]byte{0})
		h.Write([]byte(t.ID))
		h.Write([]byte{'@'})
		h.Write([]byte(strconv.FormatUint(t.Revision, 10)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

type targetContentDigest struct {
	id            string
	revision      uint64
	contentSHA256 string
}

func computeForgetTargetHash(systemID, instanceID string, deletionEpoch uint64, items []targetContentDigest) string {
	h := sha256.New()
	h.Write([]byte("forget-target-v2\x00"))
	h.Write([]byte(systemID))
	h.Write([]byte{0})
	h.Write([]byte(instanceID))
	h.Write([]byte{0})
	h.Write([]byte(strconv.FormatUint(deletionEpoch, 10)))
	for _, it := range items {
		h.Write([]byte{0})
		h.Write([]byte(it.id))
		h.Write([]byte{'@'})
		h.Write([]byte(strconv.FormatUint(it.revision, 10)))
		h.Write([]byte{'#'})
		h.Write([]byte(it.contentSHA256))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func computeForgetConfirmCode(confirmSecret, opID, targetHash string) string {
	mac := hmac.New(sha256.New, []byte(confirmSecret))
	mac.Write([]byte("forget-confirm-v2\x00"))
	mac.Write([]byte(opID))
	mac.Write([]byte{0})
	mac.Write([]byte(targetHash))
	sum := mac.Sum(nil)
	return strings.ToUpper(hex.EncodeToString(sum[:4]))
}

func readSystemAndConfirmSecret(ctx context.Context, q queryer) (string, string, uint64, error) {
	var data []byte
	if err := q.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&data); err != nil {
		return "", "", 0, err
	}
	cs, err := decodePersistedControlHeader(data)
	if err != nil {
		return "", "", 0, err
	}
	if cs.InformationControl == nil || strings.TrimSpace(cs.InformationControl.SystemID) == "" || len(cs.ConfirmSecret) != 64 {
		return "", "", 0, errors.New("权威控制状态缺失体系身份或确认密钥")
	}
	var delEpoch uint64
	if err := q.QueryRowContext(ctx, "SELECT deletion_epoch FROM access_header WHERE singleton=1").Scan(&delEpoch); err != nil {
		return "", "", 0, err
	}
	return cs.InformationControl.SystemID, cs.ConfirmSecret, delEpoch, nil
}

func loadTargetPreviews(ctx context.Context, q queryer, sorted []contract.AssetVersion) ([]contract.ForgetTargetPreview, []targetContentDigest, int64, error) {
	previews := make([]contract.ForgetTargetPreview, 0, len(sorted))
	digests := make([]targetContentDigest, 0, len(sorted))
	var totalTerms int64
	for _, t := range sorted {
		var rev uint64
		var created, updated, kindStr, payload, contentHash string
		var contentBytes int64
		var docTerms int64
		var hasOrig bool
		err := q.QueryRowContext(ctx, `SELECT a.revision,a.created,a.updated,a.kind,a.payload,p.content_bytes,p.digest,
 coalesce((SELECT d.length FROM lexical_documents d WHERE d.payload=a.payload),0),
 EXISTS(SELECT 1 FROM asset_originals o WHERE o.asset=a.id)
 FROM live_assets a JOIN payloads p ON p.id=a.payload WHERE a.id=? AND a.deleted=0`, t.ID).Scan(
			&rev, &created, &updated, &kindStr, &payload, &contentBytes, &contentHash, &docTerms, &hasOrig)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, 0, ErrNotFound
		}
		if err != nil {
			return nil, nil, 0, err
		}
		if rev != t.Revision {
			return nil, nil, 0, errors.New("遗忘目标版本已变化，请重新确认当前内容")
		}
		var firstChunk []byte
		_ = q.QueryRowContext(ctx, "SELECT bytes FROM content_chunks WHERE payload=? AND part=0 AND ordinal=0", payload).Scan(&firstChunk)
		prefix := truncateValidUTF8Runes(firstChunk, 240)
		var detChunk []byte
		var src domain.Source
		if dErr := q.QueryRowContext(ctx, "SELECT bytes FROM content_chunks WHERE payload=? AND part=1 AND ordinal=0", payload).Scan(&detChunk); dErr == nil && len(detChunk) > 0 {
			var det struct {
				Source domain.Source `json:"source"`
			}
			if json.Unmarshal(detChunk, &det) == nil {
				src = det.Source
			}
		}
		previews = append(previews, contract.ForgetTargetPreview{
			ID:            t.ID,
			Revision:      rev,
			Kind:          domain.InformationKind(kindStr),
			CreatedAt:     created,
			UpdatedAt:     updated,
			ContentBytes:  contentBytes,
			ContentSHA256: contentHash,
			ContentPrefix: prefix,
			HasOriginal:   hasOrig,
			Source:        src,
		})
		digests = append(digests, targetContentDigest{id: t.ID, revision: rev, contentSHA256: contentHash})
		totalTerms += max(0, docTerms)
	}
	return previews, digests, totalTerms, nil
}

func truncateValidUTF8Runes(b []byte, maxRunes int) string {
	var out strings.Builder
	count := 0
	for len(b) > 0 && count < maxRunes {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size == 1 {
			break
		}
		out.WriteRune(r)
		b = b[size:]
		count++
	}
	return out.String()
}

func storedForgetReceipt(id, state, status, errMsg string, reqJSON []byte) contract.ForgetReceipt {
	var targets []contract.AssetVersion
	if len(reqJSON) > 0 {
		var saved struct {
			Targets []contract.AssetVersion `json:"targets"`
			Request *struct {
				Targets []contract.AssetVersion `json:"targets"`
			} `json:"request"`
		}
		if json.Unmarshal(reqJSON, &saved) == nil {
			if len(saved.Targets) > 0 {
				targets = saved.Targets
			} else if saved.Request != nil && len(saved.Request.Targets) > 0 {
				targets = saved.Request.Targets
			}
		}
		if len(targets) == 0 {
			_ = json.Unmarshal(reqJSON, &targets)
		}
		if len(targets) > 0 {
			if canon, cErr := canonicalForgetTargets(targets); cErr == nil {
				targets = canon
			}
		}
	}
	pubStatus := status
	if pubStatus == "" {
		switch state {
		case "proposed":
			pubStatus = "awaiting_owner_confirmation"
		case "declined":
			pubStatus = "declined"
		case "cleaning":
			pubStatus = "cleaning"
		case "complete":
			pubStatus = "completed"
		default:
			pubStatus = state
		}
	}
	return contract.ForgetReceipt{
		ID:      id,
		Status:  pubStatus,
		Targets: targets,
		Error:   errMsg,
	}
}

func loadStoredForgetReceipt(ctx context.Context, q queryer, id, state, status, errMsg string, reqJSON []byte) (contract.ForgetReceipt, error) {
	rec := storedForgetReceipt(id, state, status, errMsg, reqJSON)
	if len(rec.Targets) > 0 {
		return rec, nil
	}
	rows, err := q.QueryContext(ctx, "SELECT asset,revision FROM forget_targets WHERE operation=? ORDER BY asset", id)
	if err != nil {
		return rec, err
	}
	defer rows.Close()
	for rows.Next() {
		var tv contract.AssetVersion
		if sErr := rows.Scan(&tv.ID, &tv.Revision); sErr != nil {
			return rec, sErr
		}
		rec.Targets = append(rec.Targets, tv)
	}
	if err := rows.Err(); err != nil {
		return rec, err
	}
	if len(rec.Targets) > 0 {
		if canon, cErr := canonicalForgetTargets(rec.Targets); cErr == nil {
			rec.Targets = canon
		}
	}
	return rec, nil
}

func forgetInstruction(opID string) string {
	return fmt.Sprintf("请在真实交互式终端运行 `ownward forget --approve %s` 核对原文预览并输入终端显示的 8 位核验码批准删除，或运行 `ownward forget --decline %s` 取消。", opID, opID)
}

func (s *Store) expireProposedForgetsExcept(ctx context.Context, tx *sql.Tx, keepID string) (bool, error) {
	cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
	var staleID string
	err := tx.QueryRowContext(ctx, `SELECT id FROM forget_operations
 WHERE state='proposed' AND id<>? AND (
  (proposed_at>0 AND proposed_at<?) OR
  id IN (SELECT id FROM forget_operations WHERE state='proposed' AND id<>? ORDER BY proposed_at DESC, id DESC LIMIT -1 OFFSET 63)
 ) ORDER BY proposed_at, id LIMIT 1`, keepID, cutoff, keepID).Scan(&staleID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM forget_targets WHERE operation=?", staleID); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM forget_operations WHERE id=? AND state='proposed'", staleID)
	return true, err
}

func (s *Store) expireProposedForgets(ctx context.Context, tx *sql.Tx) (bool, error) {
	return s.expireProposedForgetsExcept(ctx, tx, "")
}

// ProposeForget registers or replays a pure non-deleting forget proposal.
// Existing declined/cleaning/complete operations idempotently return their real
// persisted receipt without re-querying live_assets; same-ID target/revision
// mismatches fail closed with ErrForgetConflict.
func (s *Store) ProposeForget(ctx context.Context, req contract.ForgetRequest) (contract.ForgetReceipt, error) {
	opID := strings.TrimSpace(req.ID)
	if opID == "" || len(opID) > 256 {
		return contract.ForgetReceipt{}, errors.New("遗忘操作身份无效")
	}
	sorted, err := canonicalForgetTargets(req.Targets)
	if err != nil {
		return contract.ForgetReceipt{}, err
	}
	ctx = workContext(ctx, controlWork)
	var out contract.ForgetReceipt
	err = s.write(withAuditSeq(ctx), func(tx *sql.Tx) error {
		if e := checkAccess(ctx, tx); e != nil {
			return e
		}
		systemID, _, delEpoch, e := readSystemAndConfirmSecret(ctx, tx)
		if e != nil {
			return e
		}
		instID, e := readInstanceIDQueryer(ctx, tx)
		if e != nil {
			return e
		}
		digest := computeForgetDigest(systemID, sorted)

		var storedDigest, state, status, errStr string
		var reqJSON []byte
		qErr := tx.QueryRowContext(ctx, "SELECT digest,state,status,request_json,error FROM forget_operations WHERE id=?", opID).Scan(&storedDigest, &state, &status, &reqJSON, &errStr)
		if qErr == nil {
			loadedRec, lErr := loadStoredForgetReceipt(ctx, tx, opID, state, status, errStr, reqJSON)
			if lErr != nil {
				return lErr
			}
			if storedDigest == "" && len(loadedRec.Targets) > 0 {
				storedDigest = computeForgetDigest(systemID, loadedRec.Targets)
			}
			if storedDigest != digest {
				return fmt.Errorf("%w: 同一遗忘操作不能更换目标或版本", contract.ErrForgetConflict)
			}
			if state != "proposed" {
				out = loadedRec
				return nil
			}
		} else if !errors.Is(qErr, sql.ErrNoRows) {
			return qErr
		}

		for {
			more, expErr := s.expireProposedForgetsExcept(ctx, tx, opID)
			if expErr != nil {
				return expErr
			}
			if !more {
				break
			}
		}

		previews, contentDigests, totalTerms, e := loadTargetPreviews(ctx, tx, sorted)
		if e != nil {
			return e
		}
		targetHash := computeForgetTargetHash(systemID, instID, delEpoch, contentDigests)
		reqPayload, _ := json.Marshal(struct {
			Targets []contract.AssetVersion `json:"targets"`
		}{Targets: sorted})
		nowMS := time.Now().UnixMilli()

		if _, e = tx.ExecContext(ctx, `INSERT INTO forget_operations(
 id,principal,instance_id,deletion_epoch,digest,target_hash,state,status,targets,terms,proposed_at,request_json,error
) VALUES(?,?,?,?,?,?,'proposed','awaiting_owner_confirmation',?,?,?,?, '')
 ON CONFLICT(id) DO UPDATE SET
  instance_id=excluded.instance_id,
  deletion_epoch=excluded.deletion_epoch,
  target_hash=excluded.target_hash,
  targets=excluded.targets,
  terms=excluded.terms,
  request_json=excluded.request_json`,
			opID, contract.LocalPrincipalV2, instID, delEpoch, digest, targetHash, len(sorted), totalTerms, nowMS, reqPayload); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "DELETE FROM forget_targets WHERE operation=?", opID); e != nil {
			return e
		}
		for _, t := range sorted {
			if _, e = tx.ExecContext(ctx, "INSERT INTO forget_targets(operation,asset,revision) VALUES(?,?,?)", opID, t.ID, t.Revision); e != nil {
				return e
			}
		}
		out = contract.ForgetReceipt{
			ID:          opID,
			Status:      "awaiting_owner_confirmation",
			Targets:     sorted,
			Preview:     previews,
			Instruction: forgetInstruction(opID),
		}
		return nil
	})
	return out, err
}

// InspectForgetProposal loads the authoritative live preview and deterministic
// 8-char human confirm_code for interactive TTY approval. Never exposed to
// ordinary MCP tool callers.
func (s *Store) InspectForgetProposal(ctx context.Context, opID string, expected []contract.AssetVersion) (ForgetProposalDetail, error) {
	opID = strings.TrimSpace(opID)
	if opID == "" || len(opID) > 256 {
		return ForgetProposalDetail{}, errors.New("遗忘操作身份无效")
	}
	var expectedSorted []contract.AssetVersion
	if len(expected) > 0 {
		var err error
		expectedSorted, err = canonicalForgetTargets(expected)
		if err != nil {
			return ForgetProposalDetail{}, err
		}
	}
	ctx = workContext(ctx, controlWork)
	var detail ForgetProposalDetail
	err := s.view(ctx, func(q queryer) error {
		if e := checkAccess(ctx, q); e != nil {
			return e
		}
		systemID, confirmSecret, curDelEpoch, e := readSystemAndConfirmSecret(ctx, q)
		if e != nil {
			return e
		}
		curInstID, e := readInstanceIDQueryer(ctx, q)
		if e != nil {
			return e
		}
		var storedInstID, storedDigest, storedTargetHash, state, status, errStr string
		var storedDelEpoch uint64
		var reqJSON []byte
		e = q.QueryRowContext(ctx, "SELECT instance_id,deletion_epoch,digest,target_hash,state,status,request_json,error FROM forget_operations WHERE id=?", opID).Scan(
			&storedInstID, &storedDelEpoch, &storedDigest, &storedTargetHash, &state, &status, &reqJSON, &errStr)
		if errors.Is(e, sql.ErrNoRows) {
			return errors.New("未找到该遗忘提议记录（或属于其他恢复实例）")
		}
		if e != nil {
			return e
		}
		rec, rErr := loadStoredForgetReceipt(ctx, q, opID, state, status, errStr, reqJSON)
		if rErr != nil {
			return rErr
		}
		if storedDigest == "" && len(rec.Targets) > 0 {
			storedDigest = computeForgetDigest(systemID, rec.Targets)
		}
		if len(expectedSorted) > 0 && computeForgetDigest(systemID, expectedSorted) != storedDigest {
			return fmt.Errorf("%w: 指定的目标或版本与已登记提议不一致", contract.ErrForgetConflict)
		}
		if state != "proposed" {
			detail = ForgetProposalDetail{Receipt: rec}
			return nil
		}
		if storedInstID == "" || storedInstID != curInstID {
			return errors.New("遗忘提议不属于当前存储实例，请重新发起提议")
		}
		sorted := rec.Targets
		previews, contentDigests, _, e := loadTargetPreviews(ctx, q, sorted)
		if e != nil {
			return e
		}
		liveHash := computeForgetTargetHash(systemID, curInstID, curDelEpoch, contentDigests)
		if storedDelEpoch != curDelEpoch || liveHash != storedTargetHash {
			return errors.New("遗忘目标或库删除纪元已变化，请重新发起提议")
		}
		rec.Preview = previews
		detail = ForgetProposalDetail{
			Receipt:     rec,
			ConfirmCode: computeForgetConfirmCode(confirmSecret, opID, storedTargetHash),
		}
		return nil
	})
	return detail, err
}

// DecideForget executes an irreversible owner decision (--approve or --decline).
// Once declined, --approve fails closed; once cleaning/complete, --decline fails closed.
func (s *Store) DecideForget(ctx context.Context, opID string, approve bool, confirmCode string, expected []contract.AssetVersion) (contract.ForgetReceipt, error) {
	opID = strings.TrimSpace(opID)
	if opID == "" || len(opID) > 256 {
		return contract.ForgetReceipt{}, errors.New("遗忘操作身份无效")
	}
	var expectedSorted []contract.AssetVersion
	if len(expected) > 0 {
		var err error
		expectedSorted, err = canonicalForgetTargets(expected)
		if err != nil {
			return contract.ForgetReceipt{}, err
		}
	}
	ctx = workContext(ctx, controlWork)
	var out contract.ForgetReceipt
	var newRunEpoch uint64
	var committed bool

	err := contract.Commit(ctx, func() error {
		return s.write(ctx, func(tx *sql.Tx) error {
			if e := management(ctx, tx); e != nil {
				return e
			}
			systemID, confirmSecret, curDelEpoch, e := readSystemAndConfirmSecret(ctx, tx)
			if e != nil {
				return e
			}
			curInstID, e := readInstanceIDQueryer(ctx, tx)
			if e != nil {
				return e
			}
			var storedInstID, storedDigest, storedTargetHash, state, status, errStr string
			var storedDelEpoch uint64
			var reqJSON []byte
			e = tx.QueryRowContext(ctx, "SELECT instance_id,deletion_epoch,digest,target_hash,state,status,request_json,error FROM forget_operations WHERE id=?", opID).Scan(
				&storedInstID, &storedDelEpoch, &storedDigest, &storedTargetHash, &state, &status, &reqJSON, &errStr)
			if errors.Is(e, sql.ErrNoRows) {
				return errors.New("未找到该遗忘提议记录（或属于其他恢复实例）")
			}
			if e != nil {
				return e
			}
			rec, rErr := loadStoredForgetReceipt(ctx, tx, opID, state, status, errStr, reqJSON)
			if rErr != nil {
				return rErr
			}
			if storedDigest == "" && len(rec.Targets) > 0 {
				storedDigest = computeForgetDigest(systemID, rec.Targets)
			}
			if len(expectedSorted) > 0 && computeForgetDigest(systemID, expectedSorted) != storedDigest {
				return fmt.Errorf("%w: 指定的目标或版本与已登记提议不一致", contract.ErrForgetConflict)
			}

			switch state {
			case "declined":
				if approve {
					return fmt.Errorf("%w: 该遗忘提议已被拒绝，不能再次批准", contract.ErrForgetConflict)
				}
				out = rec
				return nil
			case "cleaning", "complete":
				if !approve {
					return fmt.Errorf("%w: 该遗忘操作已生效，不能撤回或拒绝", contract.ErrForgetConflict)
				}
				out = rec
				return nil
			case "proposed":
				if storedInstID == "" || storedInstID != curInstID {
					return errors.New("遗忘提议不属于当前存储实例，请重新发起提议")
				}
				if !approve {
					if _, e = tx.ExecContext(ctx, "UPDATE forget_operations SET state='declined',status='declined' WHERE id=?", opID); e != nil {
						return e
					}
					rec.Status = "declined"
					out = rec
					return nil
				}

				sorted := rec.Targets
				if len(sorted) == 0 {
					rows, rErr := tx.QueryContext(ctx, "SELECT asset,revision FROM forget_targets WHERE operation=? ORDER BY asset", opID)
					if rErr != nil {
						return rErr
					}
					for rows.Next() {
						var tv contract.AssetVersion
						if sErr := rows.Scan(&tv.ID, &tv.Revision); sErr != nil {
							rows.Close()
							return sErr
						}
						sorted = append(sorted, tv)
					}
					rows.Close()
				}
				if len(sorted) == 0 {
					return errors.New("遗忘目标为空")
				}
				_, contentDigests, liveTerms, e := loadTargetPreviews(ctx, tx, sorted)
				if e != nil {
					return e
				}
				liveHash := computeForgetTargetHash(systemID, curInstID, curDelEpoch, contentDigests)
				if storedDelEpoch != curDelEpoch || liveHash != storedTargetHash {
					return errors.New("遗忘目标版本或库删除纪元已变化，请重新发起提议确认")
				}
				wantCode := computeForgetConfirmCode(confirmSecret, opID, storedTargetHash)
				gotCode := strings.ToUpper(strings.TrimSpace(confirmCode))
				if len(gotCode) != len(wantCode) || subtle.ConstantTimeCompare([]byte(gotCode), []byte(wantCode)) != 1 {
					return errors.New("核验码不匹配，未执行遗忘")
				}

				auditBytes, _ := json.Marshal(struct {
					Targets    []contract.AssetVersion `json:"targets"`
					ApprovedAt string                  `json:"approved_at"`
				}{Targets: sorted, ApprovedAt: time.Now().UTC().Format(time.RFC3339Nano)})

				if err := commitForgetTx(ctx, tx, opID, len(sorted), liveTerms, auditBytes, &newRunEpoch); err != nil {
					return err
				}
				s.bumpVectorDepletion()
				committed = true
				out = contract.ForgetReceipt{
					ID:      opID,
					Status:  "stopping",
					Targets: sorted,
				}
				return nil
			default:
				return fmt.Errorf("未知遗忘状态 %q", state)
			}
		})
	})
	if err == nil && committed {
		s.evictLexicalSessionsBeforeEpoch(ctx, newRunEpoch)
		_ = s.write(workContext(ctx, controlWork), func(tx *sql.Tx) error {
			_, uErr := tx.ExecContext(ctx, "UPDATE forget_operations SET status='cleaning' WHERE id=? AND state='cleaning' AND status='stopping'", opID)
			return uErr
		})
		s.wakeMaintenance()
	}
	return out, err
}

func commitForgetTx(ctx context.Context, tx *sql.Tx, opID string, targetCount int, totalTerms int64, auditBytes []byte, newRunEpoch *uint64) error {
	if _, e := tx.ExecContext(ctx, "UPDATE lexical_stats SET documents=max(0,documents-?),terms=max(0,terms-?) WHERE singleton=1", targetCount, totalTerms); e != nil {
		return e
	}
	if len(auditBytes) > 0 {
		if _, e := tx.ExecContext(ctx, "UPDATE forget_operations SET state='cleaning',status='stopping',targets=?,terms=?,request_json=?,error='' WHERE id=?", targetCount, totalTerms, auditBytes, opID); e != nil {
			return e
		}
	} else {
		if _, e := tx.ExecContext(ctx, "UPDATE forget_operations SET state='cleaning',status='stopping',error='' WHERE id=?", opID); e != nil {
			return e
		}
	}
	if _, e := tx.ExecContext(ctx, "UPDATE access_header SET deletion_epoch=deletion_epoch+1,revision=revision+1 WHERE singleton=1"); e != nil {
		return e
	}
	var rawHeader []byte
	if e := tx.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&rawHeader); e == nil {
		if cs, dErr := decodePersistedControlHeader(rawHeader); dErr == nil && cs.InformationControl != nil {
			var newDel, newRev uint64
			if tx.QueryRowContext(ctx, "SELECT deletion_epoch,revision FROM access_header WHERE singleton=1").Scan(&newDel, &newRev) == nil {
				cs.InformationControl.DeletionRevision = newDel
				cs.Revision = newRev
				if updated, mErr := encodePersistedControlHeader(cs); mErr == nil {
					_, _ = tx.ExecContext(ctx, "UPDATE authority_header SET data=? WHERE singleton=1", updated)
				}
			}
		}
	}
	if _, e := tx.ExecContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key IN ('asset_epoch','run_epoch','operation_generation')"); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, "UPDATE derived_state SET epoch=epoch+1 WHERE singleton=1"); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) SELECT DISTINCT 'vector_pack',space,'forget' FROM vector_blocks WHERE state='active'"); e != nil {
		return e
	}
	// D3: Immediately advance source_epochs(B) and enqueue invalidation_jobs(B) for
	// all outgoing qualifies=1 targets B of forgotten assets C inside the same barrier tx!
	rows, e := tx.QueryContext(ctx, `SELECT DISTINCT l.target
 FROM forget_targets t
 JOIN assets a ON a.id=t.asset
 JOIN explicit_links l ON l.payload=a.payload
 WHERE t.operation=? AND l.qualifies=1 AND l.target<>t.asset`, opID)
	if e != nil {
		return e
	}
	var qualifiedTargets []string
	for rows.Next() {
		var tgt string
		if sErr := rows.Scan(&tgt); sErr != nil {
			rows.Close()
			return sErr
		}
		qualifiedTargets = append(qualifiedTargets, tgt)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return rErr
	}
	rows.Close()
	for _, tgt := range qualifiedTargets {
		if _, e := tx.ExecContext(ctx, "INSERT INTO source_epochs(id,revision) VALUES(?,1) ON CONFLICT(id) DO UPDATE SET revision=revision+1", tgt); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,0,'',0,0)", tgt); e != nil {
			return e
		}
	}
	return tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='run_epoch'").Scan(newRunEpoch)
}

func (s *Store) ForgetStatus(ctx context.Context, opID string) (contract.ForgetReceipt, error) {
	ctx = workContext(ctx, controlWork)
	opID = strings.TrimSpace(opID)
	if opID == "" || len(opID) > 256 {
		return contract.ForgetReceipt{}, errors.New("遗忘操作身份无效")
	}
	var out contract.ForgetReceipt
	err := s.view(ctx, func(q queryer) error {
		if e := checkAccess(ctx, q); e != nil {
			return e
		}
		var state, status, errStr string
		var reqJSON []byte
		e := q.QueryRowContext(ctx, "SELECT state,status,request_json,error FROM forget_operations WHERE id=?", opID).Scan(&state, &status, &reqJSON, &errStr)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrNotFound
		}
		if e != nil {
			return e
		}
		out, e = loadStoredForgetReceipt(ctx, q, opID, state, status, errStr, reqJSON)
		if e != nil {
			return e
		}
		if state == "proposed" {
			out.Instruction = forgetInstruction(opID)
			if previews, _, _, pErr := loadTargetPreviews(ctx, q, out.Targets); pErr == nil {
				out.Preview = previews
			}
		}
		return nil
	})
	return out, err
}

// StageForget & CommitForget are retained low-level ports for direct boundedstore tests.
func (s *Store) StageForget(ctx context.Context, op string, targets []ForgetTarget) error {
	if op == "" || len(op) > 256 || len(targets) == 0 || len(targets) > 64 {
		return errors.New("遗忘身份或批次无效")
	}
	ctx = workContext(ctx, controlWork)
	return s.write(ctx, func(tx *sql.Tx) error {
		if e := management(ctx, tx); e != nil {
			return e
		}
		principal := contract.LocalPrincipalV2
		if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO forget_operations(id,principal,digest,state,status) VALUES(?,?,'','proposed','awaiting_owner_confirmation')", op, principal); e != nil {
			return e
		}
		var state string
		if e := tx.QueryRowContext(ctx, "SELECT state FROM forget_operations WHERE id=?", op).Scan(&state); e != nil {
			return e
		}
		if state != "proposed" && state != "staging" {
			return errors.New("遗忘操作已发布或已结束")
		}
		for _, v := range targets {
			var revision uint64
			if e := tx.QueryRowContext(ctx, "SELECT revision FROM live_assets WHERE id=?", v.ID).Scan(&revision); e != nil {
				return e
			}
			if revision != v.Revision || v.Revision == 0 {
				return errors.New("遗忘目标版本已变化")
			}
			var previous uint64
			e := tx.QueryRowContext(ctx, "SELECT revision FROM forget_targets WHERE operation=? AND asset=?", op, v.ID).Scan(&previous)
			if e == nil && previous != v.Revision {
				return errors.New("同一遗忘操作不能更换目标版本")
			}
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			result, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO forget_targets VALUES(?,?,?)", op, v.ID, v.Revision)
			if e != nil {
				return e
			}
			added, e := result.RowsAffected()
			if e != nil {
				return e
			}
			if added > 0 {
				if _, e = tx.ExecContext(ctx, "UPDATE forget_operations SET targets=targets+1,terms=terms+coalesce((SELECT d.length FROM assets a JOIN lexical_documents d ON d.payload=a.payload WHERE a.id=?),0) WHERE id=?", v.ID, op); e != nil {
					return e
				}
			}
		}
		return nil
	})
}

func (s *Store) CommitForget(ctx context.Context, op string) error {
	ctx = workContext(ctx, controlWork)
	var newRunEpoch uint64
	var committed bool
	err := contract.Commit(ctx, func() error {
		return s.write(ctx, func(tx *sql.Tx) error {
			if e := management(ctx, tx); e != nil {
				return e
			}
			var state string
			var count int
			var terms int64
			if e := tx.QueryRowContext(ctx, "SELECT state,targets,terms FROM forget_operations WHERE id=?", op).Scan(&state, &count, &terms); e != nil {
				return e
			}
			if state != "staging" && state != "proposed" {
				return nil
			}
			if count == 0 {
				return errors.New("遗忘目标为空")
			}
			var changed bool
			if e := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM forget_targets t LEFT JOIN live_assets a ON a.id=t.asset WHERE t.operation=? AND (a.id IS NULL OR a.revision<>t.revision))", op).Scan(&changed); e != nil {
				return e
			}
			if changed {
				return errors.New("遗忘目标版本已变化，请重新确认")
			}
			if err := commitForgetTx(ctx, tx, op, count, terms, nil, &newRunEpoch); err != nil {
				return err
			}
			s.bumpVectorDepletion()
			committed = true
			return nil
		})
	})
	if err == nil && committed {
		s.evictLexicalSessionsBeforeEpoch(ctx, newRunEpoch)
		s.wakeMaintenance()
	}
	return err
}

func (s *Store) ForgetState(ctx context.Context, op string) (string, error) {
	ctx = workContext(ctx, controlWork)
	var state string
	e := s.view(ctx, func(q queryer) error {
		if e := management(ctx, q); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, "SELECT state FROM forget_operations WHERE id=?", op).Scan(&state)
	})
	return state, e
}

func (s *Store) forgetBatch(ctx context.Context, tx *sql.Tx) (bool, error) {
	var asset, payload string
	e := tx.QueryRowContext(ctx, `SELECT a.id,a.payload FROM forget_operations f JOIN forget_targets t ON t.operation=f.id JOIN assets a ON a.id=t.asset WHERE f.state='cleaning' LIMIT 1`).Scan(&asset, &payload)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{"INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget) VALUES(?,0,'',1)", []any{asset}},
		{"DELETE FROM semantic_jobs WHERE asset=?", []any{asset}},
		{"DELETE FROM assets WHERE id=?", []any{asset}},
		{"INSERT OR IGNORE INTO reclaim_jobs VALUES(?,'forgotten')", []any{payload}},
		{"INSERT INTO source_epochs VALUES(?,1) ON CONFLICT(id) DO UPDATE SET revision=revision+1", []any{asset}},
	} {
		if _, e = tx.ExecContext(ctx, stmt.q, stmt.args...); e != nil {
			return false, e
		}
	}
	s.bumpVectorDepletion()
	return true, nil
}

func (s *Store) hasPendingMigrationCopies() (bool, error) {
	if s.root == "" {
		return false, nil
	}
	if _, err := os.Lstat(filepath.Join(s.root, "migrate.json")); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if _, err := os.Lstat(filepath.Join(s.root, migrationScratchLedgerFile)); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	entries, err := os.ReadDir(filepath.Join(s.root, "stores"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() != s.storeID {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) finishForget(ctx context.Context) (bool, error) {
	if s.deferForget.Load() {
		return false, nil
	}
	var op string
	e := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT id FROM forget_operations WHERE state='cleaning' LIMIT 1").Scan(&op)
	})
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	pendingForgetWork := func(q queryer) (bool, error) {
		var pending bool
		err := q.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM forget_targets t JOIN assets a ON a.id=t.asset WHERE t.operation=?) OR
			EXISTS(SELECT 1 FROM forget_targets t JOIN asset_originals o ON o.asset=t.asset WHERE t.operation=?) OR
			EXISTS(SELECT 1 FROM invalidation_jobs WHERE forget=1) OR
			EXISTS(SELECT 1 FROM reclaim_jobs) OR
			EXISTS(SELECT 1 FROM derived_reclaim WHERE kind IN ('organization','generation','vector_block','vector_filter'))`, op, op).Scan(&pending)
		return pending, err
	}
	var stillPending bool
	if e = s.view(ctx, func(q queryer) error {
		var err error
		stillPending, err = pendingForgetWork(q)
		return err
	}); e != nil {
		return false, e
	}
	if stillPending {
		return true, nil
	}
	if err := s.runRelatedCleanup(); err != nil {
		return false, err
	}
	if hasMigCopies, mErr := s.hasPendingMigrationCopies(); mErr != nil || hasMigCopies {
		return false, mErr
	}
	if more, e := s.cleanCopies(ctx, true); e != nil || more {
		return more, e
	}
	if blocked, e := s.hasBlockingLexicalWorkspaces(ctx); e != nil || blocked {
		return false, e
	}
	var copies bool
	if e = s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM controlled_copies) OR EXISTS(SELECT 1 FROM staging_owners WHERE kind='lexical_workspace' AND epoch<(SELECT value FROM store_meta WHERE key='run_epoch')) OR EXISTS(SELECT 1 FROM derived_reclaim WHERE kind='lexical_workspace')").Scan(&copies)
	}); e != nil || copies {
		return false, e
	}
	s.cancelReaders()
	s.mu.RLock()
	if e = s.writeMu.acquire(ctx, controlWork); e != nil {
		s.mu.RUnlock()
		return false, e
	}
	s.readerMu.Lock()
	beforeSeq := s.readerReleaseSeq
	s.readerMu.Unlock()
	ok, e := s.checkpointLocked(ctx, "TRUNCATE")
	if e == nil && ok {
		s.walNeedsPassive = false
		s.readerMu.Lock()
		s.walRetryPending = false
		s.forgetTruncatePending = false
		s.readerMu.Unlock()
	} else {
		s.readerMu.Lock()
		s.forgetTruncatePending = true
		released := s.readerReleaseSeq != beforeSeq
		s.readerMu.Unlock()
		if released {
			s.wakeMaintenance()
		}
	}
	s.writeMu.Unlock()
	s.mu.RUnlock()
	if e != nil {
		return false, e
	}
	if !ok {
		return false, nil
	}
	retMore := true
	e = s.write(workContext(ctx, controlWork), func(tx *sql.Tx) error {
		pending, err := pendingForgetWork(tx)
		if err != nil {
			return err
		}
		if pending {
			return nil
		}
		var curRunEpoch uint64
		if err := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='run_epoch'").Scan(&curRunEpoch); err != nil {
			return err
		}
		var hasCopies bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM controlled_copies) OR EXISTS(SELECT 1 FROM staging_owners WHERE kind='lexical_workspace' AND epoch<?) OR EXISTS(SELECT 1 FROM derived_reclaim WHERE kind='lexical_workspace')", curRunEpoch).Scan(&hasCopies); err != nil {
			return err
		}
		migCopies, mErr := s.hasPendingMigrationCopies()
		if mErr != nil {
			return mErr
		}
		if hasCopies || migCopies || s.hasBlockingDiskLexicalWorkspace(curRunEpoch) {
			retMore = false
			return nil
		}
		// Atomically update BOTH storage state='complete' and public status='completed' in ONE SQLite tx!
		_, e := tx.ExecContext(ctx, "UPDATE forget_operations SET state='complete',status='completed',error='' WHERE id=? AND state='cleaning'", op)
		return e
	})
	return retMore, e
}
