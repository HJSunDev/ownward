package boundedstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

var validRedactReplacementRE = regexp.MustCompile(`^\[[A-Za-z0-9_\-\x{4e00}-\x{9fff}: ]{1,30}\]$`)

func validateRedactReplacement(repl string) error {
	if repl == "" {
		return nil
	}
	if !validRedactReplacementRE.MatchString(repl) {
		return errors.New("局部脱敏替换占位符仅允许空串或形如 [REDACTED] 的短标签")
	}
	return nil
}

type byteSplice struct {
	startByte   int64
	endByte     int64
	startRune   int64
	endRune     int64
	replacement []byte
	replRunes   int64
	exactStr    string
	anchorPref  string
	anchorSuff  string
}

type splicedContentSource struct {
	base    contract.ContentSource
	splices []byteSplice
}

func (sc splicedContentSource) Open(ctx context.Context) (io.ReadCloser, error) {
	r, err := sc.base.Open(ctx)
	if err != nil {
		return nil, err
	}
	return &splicedReader{
		ctx:     ctx,
		r:       r,
		splices: sc.splices,
		rawBuf:  make([]byte, ChunkBytes),
	}, nil
}

type splicedReader struct {
	ctx     context.Context
	r       io.ReadCloser
	splices []byteSplice
	spIdx   int
	rawPos  int64
	rawBuf  []byte
	rawRem  []byte
	outBuf  bytes.Buffer
	eof     bool
	closed  bool
}

func (sr *splicedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if sr.closed {
		return 0, io.EOF
	}
	for sr.outBuf.Len() == 0 {
		if err := sr.ctx.Err(); err != nil {
			_ = sr.Close()
			return 0, err
		}
		for sr.spIdx < len(sr.splices) && sr.splices[sr.spIdx].startByte == sr.rawPos && sr.splices[sr.spIdx].endByte == sr.rawPos {
			sr.outBuf.Write(sr.splices[sr.spIdx].replacement)
			sr.spIdx++
		}
		if sr.outBuf.Len() > 0 {
			break
		}
		if len(sr.rawRem) == 0 {
			if sr.eof {
				_ = sr.Close()
				return 0, io.EOF
			}
			n, err := sr.r.Read(sr.rawBuf)
			if n > 0 {
				sr.rawRem = sr.rawBuf[:n]
			}
			if err == io.EOF {
				sr.eof = true
			} else if err != nil {
				_ = sr.Close()
				return 0, err
			}
			if len(sr.rawRem) == 0 && sr.eof {
				for sr.spIdx < len(sr.splices) && sr.splices[sr.spIdx].startByte == sr.rawPos {
					sr.outBuf.Write(sr.splices[sr.spIdx].replacement)
					sr.spIdx++
				}
				if sr.outBuf.Len() > 0 {
					break
				}
				_ = sr.Close()
				return 0, io.EOF
			}
		}
		if sr.spIdx >= len(sr.splices) {
			sr.outBuf.Write(sr.rawRem)
			sr.rawPos += int64(len(sr.rawRem))
			sr.rawRem = nil
			continue
		}
		sp := sr.splices[sr.spIdx]
		if sr.rawPos < sp.startByte {
			take := min(int64(len(sr.rawRem)), sp.startByte-sr.rawPos)
			sr.outBuf.Write(sr.rawRem[:take])
			sr.rawRem = sr.rawRem[take:]
			sr.rawPos += take
			continue
		}
		if sr.rawPos == sp.startByte {
			sr.outBuf.Write(sp.replacement)
		}
		if sr.rawPos < sp.endByte {
			skip := min(int64(len(sr.rawRem)), sp.endByte-sr.rawPos)
			sr.rawRem = sr.rawRem[skip:]
			sr.rawPos += skip
		}
		if sr.rawPos >= sp.endByte {
			sr.spIdx++
		}
	}
	return sr.outBuf.Read(p)
}

func (sr *splicedReader) Close() error {
	if sr.closed {
		return nil
	}
	sr.closed = true
	sr.rawBuf = nil
	sr.rawRem = nil
	return sr.r.Close()
}

type storePartSource struct {
	store           *Store
	id              string
	revision        uint64
	includeArchived bool
	original        bool
}

func (src storePartSource) Open(ctx context.Context) (io.ReadCloser, error) {
	if src.original {
		_, rc, err := src.store.OpenOriginalScope(ctx, src.id, false, src.includeArchived)
		return rc, err
	}
	return src.store.OpenContentScope(ctx, src.id, src.revision, src.includeArchived)
}

type patternMatch struct {
	count     int
	startByte int64
	endByte   int64
	startRune int64
	endRune   int64
}

func streamMatchPattern(ctx context.Context, src contract.ContentSource, prefix, exact, suffix string) (patternMatch, error) {
	var res patternMatch
	if exact == "" {
		return res, errors.New("定位原文不能为空")
	}
	pat := prefix + exact + suffix
	patBytes := []byte(pat)
	if len(patBytes) > 256*1024 {
		return res, errors.New("定位片段超出单窗上限")
	}
	prefLen := len(prefix)
	exactLen := len(exact)
	exactRunes := int64(utf8.RuneCountInString(exact))

	r, err := src.Open(ctx)
	if err != nil {
		return res, err
	}
	defer r.Close()

	readBuf := make([]byte, ChunkBytes)
	var window []byte
	var windowStartByte int64
	var windowStartRune int64
	var searchFrom int

	advanceWindow := func(keepFrom int) {
		if keepFrom <= 0 {
			return
		}
		windowStartRune += int64(utf8.RuneCount(window[:keepFrom]))
		windowStartByte += int64(keepFrom)
		window = append(window[:0], window[keepFrom:]...)
		searchFrom -= keepFrom
		if searchFrom < 0 {
			searchFrom = 0
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		n, rErr := r.Read(readBuf)
		if n > 0 {
			window = append(window, readBuf[:n]...)
			for {
				idx := bytes.Index(window[searchFrom:], patBytes)
				if idx < 0 {
					break
				}
				pos := searchFrom + idx
				res.count++
				if res.count == 1 {
					exactOff := pos + prefLen
					res.startByte = windowStartByte + int64(exactOff)
					res.endByte = res.startByte + int64(exactLen)
					res.startRune = windowStartRune + int64(utf8.RuneCount(window[:exactOff]))
					res.endRune = res.startRune + exactRunes
				}
				searchFrom = pos + 1
				if res.count >= 2 {
					return res, nil
				}
			}
			overlap := len(patBytes) - 1
			maxCut := len(window)
			if rErr == nil && maxCut > 0 {
				// Preserve any trailing incomplete multi-byte UTF-8 rune across chunk reads.
				lastStart := maxCut - 1
				for i := 0; i < utf8.UTFMax-1 && lastStart > 0 && !utf8.RuneStart(window[lastStart]); i++ {
					lastStart--
				}
				if !utf8.FullRune(window[lastStart:maxCut]) {
					maxCut = lastStart
				}
			}
			if len(window) > overlap {
				cut := min(len(window)-overlap, maxCut)
				if cut > 0 && cut < len(window) {
					// Keep UTF-8 rune boundaries aligned so windowStartRune stays exact.
					for cut > 0 && !utf8.RuneStart(window[cut]) {
						cut--
					}
				}
				advanceWindow(cut)
			}
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return res, rErr
		}
	}
	return res, nil
}

type resolvedRuneSpan struct {
	startByte int64
	endByte   int64
	exact     string
	prefix    string
	suffix    string
}

func streamResolveRuneSpan(ctx context.Context, src contract.ContentSource, startRune, endRune int64, contextRunes int) (resolvedRuneSpan, error) {
	var out resolvedRuneSpan
	if startRune < 0 || endRune <= startRune {
		return out, errors.New("字符区间无效")
	}
	r, err := src.Open(ctx)
	if err != nil {
		return out, err
	}
	defer r.Close()

	buf := make([]byte, ChunkBytes)
	var carry []byte
	var curByte int64
	var curRune int64
	foundStart := false
	foundEnd := false

	ringCap := max(contextRunes, 1)
	prefRing := make([]rune, 0, ringCap)
	var exactBuf strings.Builder
	var suffRunes []rune

	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		n, rErr := r.Read(buf)
		if n > 0 {
			carry = append(carry, buf[:n]...)
			pos := 0
			for pos < len(carry) {
				if !utf8.FullRune(carry[pos:]) && rErr == nil {
					break
				}
				rn, sz := utf8.DecodeRune(carry[pos:])
				if curRune == startRune {
					out.startByte = curByte
					foundStart = true
				}
				if curRune < startRune {
					if contextRunes > 0 {
						if len(prefRing) == contextRunes {
							copy(prefRing, prefRing[1:])
							prefRing[contextRunes-1] = rn
						} else {
							prefRing = append(prefRing, rn)
						}
					}
				} else if curRune < endRune {
					if exactBuf.Len()+sz > 256*1024 {
						return out, errors.New("单段局部脱敏区间超出 256 KiB 上限，请改用整项擦除")
					}
					exactBuf.WriteRune(rn)
				} else if len(suffRunes) < contextRunes {
					suffRunes = append(suffRunes, rn)
				}
				curByte += int64(sz)
				curRune++
				if curRune == endRune {
					out.endByte = curByte
					foundEnd = true
				}
				pos += sz
				if foundEnd && len(suffRunes) >= contextRunes {
					out.exact = exactBuf.String()
					out.prefix = string(prefRing)
					out.suffix = string(suffRunes)
					return out, nil
				}
			}
			carry = append(carry[:0], carry[pos:]...)
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return out, rErr
		}
	}
	if !foundStart || !foundEnd {
		return out, errors.New("字符区间越界")
	}
	out.exact = exactBuf.String()
	out.prefix = string(prefRing)
	out.suffix = string(suffRunes)
	return out, nil
}

// ExtractMinimalSelector extracts a minimal unambiguous {exact, prefix, suffix}
// selector for [startRune, endRune) from src using bounded streaming passes.
func ExtractMinimalSelector(ctx context.Context, src contract.ContentSource, startRune, endRune int64) (domain.TextSelector, error) {
	resolved, err := streamResolveRuneSpan(ctx, src, startRune, endRune, 64)
	if err != nil {
		return domain.TextSelector{}, err
	}
	prefRunes := []rune(resolved.prefix)
	suffRunes := []rune(resolved.suffix)
	for _, k := range []int{0, 4, 12, 32, 64} {
		var p, s string
		if k > 0 && len(prefRunes) > 0 {
			p = string(prefRunes[max(0, len(prefRunes)-k):])
		}
		if k > 0 && len(suffRunes) > 0 {
			s = string(suffRunes[:min(len(suffRunes), k)])
		}
		m, err := streamMatchPattern(ctx, src, p, resolved.exact, s)
		if err != nil {
			return domain.TextSelector{}, err
		}
		if m.count == 1 && m.startRune == startRune && m.endRune == endRune {
			return domain.TextSelector{
				Exact:  resolved.exact,
				Prefix: p,
				Suffix: s,
			}, nil
		}
	}
	resolvedWide, err := streamResolveRuneSpan(ctx, src, startRune, endRune, 256)
	if err != nil {
		return domain.TextSelector{}, err
	}
	m, err := streamMatchPattern(ctx, src, resolvedWide.prefix, resolvedWide.exact, resolvedWide.suffix)
	if err != nil {
		return domain.TextSelector{}, err
	}
	if m.count == 1 && m.startRune == startRune && m.endRune == endRune {
		return domain.TextSelector{
			Exact:  resolvedWide.exact,
			Prefix: resolvedWide.prefix,
			Suffix: resolvedWide.suffix,
		}, nil
	}
	return domain.TextSelector{}, errors.New("重提说明定位仍存在重复段落歧义")
}

type parsedAssetDetails struct {
	Contexts          []domain.Context          `json:"contexts,omitempty"`
	ExplicitRelations []domain.ExplicitRelation `json:"explicit_relations,omitempty"`
	Source            domain.Source             `json:"source"`
}

// RewriteDetailsForSplices updates part=1 explicit_relations when [startRune, endRune)
// edits are applied to part=0:
//   - dropOnOverlap=true (span_redact): relations whose selector overlaps any edit are dropped;
//   - dropOnOverlap=false (update.patches): overlapping selector returns an explicit error;
//   - surviving relations with selectors shift by cumulative deltaRune and re-extract a
//     minimal unambiguous {exact, prefix, suffix} from newContent.
func RewriteDetailsForSplices(
	ctx context.Context,
	selfID string,
	oldContent contract.ContentSource,
	newContent contract.ContentSource,
	oldDetailsJSON []byte,
	splices []byteSplice,
	dropOnOverlap bool,
) ([]byte, []ExplicitLink, error) {
	var det parsedAssetDetails
	if len(bytes.TrimSpace(oldDetailsJSON)) > 0 {
		if err := json.Unmarshal(oldDetailsJSON, &det); err != nil {
			return nil, nil, err
		}
	}
	surviving := make([]domain.ExplicitRelation, 0, len(det.ExplicitRelations))
	links := make([]ExplicitLink, 0, len(det.ExplicitRelations))
	var ord int64
	for _, rel := range det.ExplicitRelations {
		target := strings.TrimSpace(rel.TargetID)
		if target == "$self" {
			target = selfID
		}
		rel.TargetID = target
		qualifies := rel.Type == "qualifies"
		if rel.Selector == nil || rel.Selector.Exact == "" {
			surviving = append(surviving, rel)
			links = append(links, ExplicitLink{
				Ordinal:   ord,
				Target:    target,
				Type:      rel.Type,
				Qualifies: qualifies,
			})
			ord++
			continue
		}
		m, err := streamMatchPattern(ctx, oldContent, rel.Selector.Prefix, rel.Selector.Exact, rel.Selector.Suffix)
		if err != nil {
			return nil, nil, err
		}
		if m.count != 1 {
			if dropOnOverlap {
				// Stale/corrupt selector cannot be safely anchored; drop rather than retain old exact text.
				continue
			}
			return nil, nil, errors.New("既有明确关系定位与原正文失配，请显式传入更新后的明确关系")
		}
		overlapped := false
		var deltaRune int64
		for _, sp := range splices {
			if m.startRune < sp.endRune && sp.startRune < m.endRune {
				overlapped = true
				break
			}
			if sp.endRune <= m.startRune {
				deltaRune += sp.replRunes - (sp.endRune - sp.startRune)
			}
		}
		if overlapped {
			if dropOnOverlap {
				continue
			}
			return nil, nil, errors.New("局部修订区间与既有明确说明定位重叠，请同步更新 explicit_relations")
		}
		newStart := m.startRune + deltaRune
		newEnd := m.endRune + deltaRune
		newSel, err := ExtractMinimalSelector(ctx, newContent, newStart, newEnd)
		if err != nil {
			return nil, nil, err
		}
		rel.Selector = &newSel
		surviving = append(surviving, rel)
		links = append(links, ExplicitLink{
			Ordinal:   ord,
			Target:    target,
			Type:      rel.Type,
			Qualifies: qualifies,
			StartRune: newStart,
			EndRune:   newEnd,
		})
		ord++
	}
	det.ExplicitRelations = surviving
	encoded, err := json.Marshal(det)
	if err != nil {
		return nil, nil, err
	}
	return encoded, links, nil
}

func resolveSpanRedactSplices(ctx context.Context, src contract.ContentSource, spans []contract.PurgeSpan) ([]byteSplice, error) {
	if len(spans) == 0 || len(spans) > 64 {
		return nil, errors.New("单条资产局部脱敏区间数量须在 1 至 64 之间")
	}
	out := make([]byteSplice, 0, len(spans))
	for _, sp := range spans {
		if err := validateRedactReplacement(sp.Replacement); err != nil {
			return nil, err
		}
		hasSel := sp.Selector != nil && sp.Selector.Exact != ""
		hasRange := sp.StartRune != nil || sp.EndRune != nil
		if hasSel == hasRange {
			return nil, errors.New("每处局部脱敏须且仅须指定 selector 或 start_rune/end_rune 之一")
		}
		replBytes := []byte(sp.Replacement)
		replRunes := int64(utf8.RuneCountInString(sp.Replacement))
		if hasSel {
			m, err := streamMatchPattern(ctx, src, sp.Selector.Prefix, sp.Selector.Exact, sp.Selector.Suffix)
			if err != nil {
				return nil, err
			}
			if m.count == 0 {
				return nil, errors.New("局部脱敏 selector 未命中现行正文")
			}
			if m.count > 1 {
				return nil, errors.New("局部脱敏 selector 命中多处，请提供 prefix/suffix 精确消歧")
			}
			out = append(out, byteSplice{
				startByte:   m.startByte,
				endByte:     m.endByte,
				startRune:   m.startRune,
				endRune:     m.endRune,
				replacement: replBytes,
				replRunes:   replRunes,
				exactStr:    sp.Selector.Exact,
				anchorPref:  sp.Selector.Prefix,
				anchorSuff:  sp.Selector.Suffix,
			})
		} else {
			if sp.StartRune == nil || sp.EndRune == nil {
				return nil, errors.New("字符区间须同时提供 start_rune 与 end_rune")
			}
			resolved, err := streamResolveRuneSpan(ctx, src, int64(*sp.StartRune), int64(*sp.EndRune), 8)
			if err != nil {
				return nil, err
			}
			if resolved.exact == "" {
				return nil, errors.New("局部脱敏目标不能为空")
			}
			out = append(out, byteSplice{
				startByte:   resolved.startByte,
				endByte:     resolved.endByte,
				startRune:   int64(*sp.StartRune),
				endRune:     int64(*sp.EndRune),
				replacement: replBytes,
				replRunes:   replRunes,
				exactStr:    resolved.exact,
				anchorPref:  resolved.prefix,
				anchorSuff:  resolved.suffix,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].startRune < out[j].startRune })
	for i := 1; i < len(out); i++ {
		if out[i].startRune < out[i-1].endRune {
			return nil, errors.New("局部脱敏区间存在重叠")
		}
	}
	return out, nil
}

func hasActiveSemanticResultTx(ctx context.Context, tx *sql.Tx, asset string, revision uint64) (bool, error) {
	var hdrBlob []byte
	err := tx.QueryRowContext(ctx, `SELECT h.data
 FROM derived_state d
 JOIN generations g ON g.id=d.generation
 JOIN organizations o ON o.gen_id=g.seq AND o.asset=? AND o.revision=? AND o.state='active'
 JOIN organization_headers h ON h.organization=o.id
 WHERE d.singleton=1`, asset, revision).Scan(&hdrBlob)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ch, err := decodeCompactHeaderBlob(hdrBlob)
	if err != nil {
		return false, nil
	}
	rec := reconstructHeaderRecord(ch, asset, revision, "", "", "")
	return rec.HasSemanticResult(), nil
}

// Curate executes atomic zero-approval lifecycle/tier changes (quiet/normal/remove/restore).
func (s *Store) Curate(ctx context.Context, req contract.CurateRequest) (contract.CurateResult, error) {
	var out contract.CurateResult
	if s.isShuttingDown() {
		return out, ErrStoreShuttingDown
	}
	action := strings.TrimSpace(req.Action)
	switch action {
	case contract.CurateActionQuiet, contract.CurateActionNormal, contract.CurateActionRemove, contract.CurateActionRestore:
	default:
		return out, fmt.Errorf("不支持的维护动作 %q", req.Action)
	}
	batchArchiveOp := strings.TrimSpace(req.ArchiveOp)
	if action != contract.CurateActionRestore && batchArchiveOp != "" {
		return out, errors.New("archive_op 仅用于 restore 批次恢复")
	}
	if len(req.Targets) == 0 && !(action == contract.CurateActionRestore && batchArchiveOp != "") {
		return out, errors.New("维护目标不能为空")
	}
	if len(req.Targets) > contract.MaxLifecycleTargets {
		return out, fmt.Errorf("单次维护目标数量不能超过 %d 条", contract.MaxLifecycleTargets)
	}
	seen := make(map[string]bool, len(req.Targets))
	for _, t := range req.Targets {
		id := strings.TrimSpace(t.ID)
		if id == "" || t.ExpectedRevision == 0 {
			return out, errors.New("维护目标必须指定有效 id 与 expected_revision")
		}
		if seen[id] {
			return out, errors.New("同一维护请求包含重复目标")
		}
		seen[id] = true
		if action == contract.CurateActionRestore && batchArchiveOp == "" && strings.TrimSpace(t.ExpectedArchiveOp) == "" {
			return out, errors.New("restore 必须通过整批 archive_op 或逐条 expected_archive_op 校验移出批次归属")
		}
	}

	op, hasOp, err := s.resolveLifecycleOperation(ctx, "ownward_curate", req.ClientOperationID, func() ([]byte, error) {
		clean := req
		clean.ClientOperationID = ""
		return json.Marshal(clean)
	})
	if err != nil {
		return out, err
	}
	if err := s.awaitReclaim(ctx); err != nil {
		return out, err
	}

	needWake := false
	err = contract.Commit(ctx, func() error {
		return s.write(ctx, func(tx *sql.Tx) error {
			if s.isShuttingDown() {
				return ErrStoreShuttingDown
			}
			if e := checkAccess(ctx, tx); e != nil {
				return e
			}
			if hasOp {
				_, data, found, e := lookupRawReceipt(ctx, tx, op)
				if e != nil {
					return e
				}
				if found {
					return json.Unmarshal(data, &out)
				}
			}

			targets := req.Targets
			if action == contract.CurateActionRestore && len(targets) == 0 && batchArchiveOp != "" {
				rows, e := tx.QueryContext(ctx, "SELECT id, revision FROM searchable_assets WHERE lifecycle_state=1 AND archive_op=? ORDER BY id LIMIT ?", batchArchiveOp, contract.MaxLifecycleTargets+1)
				if e != nil {
					return e
				}
				for rows.Next() {
					var ct contract.CurateTarget
					if sErr := rows.Scan(&ct.ID, &ct.ExpectedRevision); sErr != nil {
						rows.Close()
						return sErr
					}
					ct.ExpectedArchiveOp = batchArchiveOp
					targets = append(targets, ct)
				}
				if rErr := rows.Err(); rErr != nil {
					rows.Close()
					return rErr
				}
				rows.Close()
				if len(targets) == 0 {
					return fmt.Errorf("%w: 未找到属于批次 %s 的待恢复记录", contract.ErrPurgeScopeChanged, batchArchiveOp)
				}
				if len(targets) > contract.MaxLifecycleTargets {
					return fmt.Errorf("该移出批次超过 %d 条上限，请分批传 targets 恢复", contract.MaxLifecycleTargets)
				}
			}

			nowStr := stamp(s.now())
			var generatedArchiveOp string
			if action == contract.CurateActionRemove {
				rawID, e := newID()
				if e != nil {
					return e
				}
				generatedArchiveOp = "arc_" + rawID[:24]
				out.ArchiveOp = generatedArchiveOp
			}
			out.Results = make([]contract.CurateItemResult, 0, len(targets))

			for _, t := range targets {
				id := strings.TrimSpace(t.ID)
				var curRev uint64
				var curPayload, curArchivedAt, curArchiveOp string
				var curLifecycle, curTier int
				e := tx.QueryRowContext(ctx, "SELECT revision,payload,lifecycle_state,retrieval_tier,archived_at,archive_op FROM searchable_assets WHERE id=?", id).Scan(
					&curRev, &curPayload, &curLifecycle, &curTier, &curArchivedAt, &curArchiveOp)
				if errors.Is(e, sql.ErrNoRows) || curRev != t.ExpectedRevision {
					if e != nil && !errors.Is(e, sql.ErrNoRows) {
						return e
					}
					return contract.ErrPurgeScopeChanged
				}
				if e != nil {
					return e
				}

				switch action {
				case contract.CurateActionQuiet, contract.CurateActionNormal:
					if curLifecycle != 0 {
						return fmt.Errorf("%w: 已归档记录不可直接调整活跃检索层级", contract.ErrPurgeScopeChanged)
					}
					wantTier := 0
					if action == contract.CurateActionQuiet {
						wantTier = 1
					}
					if curTier != wantTier {
						if _, e := tx.ExecContext(ctx, "UPDATE assets SET retrieval_tier=? WHERE id=?", wantTier, id); e != nil {
							return e
						}
					}
					out.Results = append(out.Results, contract.CurateItemResult{
						ID:             id,
						Revision:       curRev,
						LifecycleState: contract.LifecycleActive,
						RetrievalTier:  decodeRetrievalTier(wantTier),
					})

				case contract.CurateActionRemove:
					if curLifecycle != 0 {
						return fmt.Errorf("%w: 目标记录已处于归档状态", contract.ErrPurgeScopeChanged)
					}
					var oldEpoch uint64
					if e := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?),0)", id).Scan(&oldEpoch); e != nil {
						return e
					}
					newEpoch := oldEpoch + 1
					if _, e := tx.ExecContext(ctx, "INSERT INTO source_epochs(id,revision) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET revision=excluded.revision", id, newEpoch); e != nil {
						return e
					}
					// Carry forward only active/unretired organizations whose source_epoch matched oldEpoch (§4.2.4 #1 ①).
					if _, e := tx.ExecContext(ctx, "UPDATE organizations SET source_epoch=? WHERE asset=? AND revision=? AND state<>'retired' AND source_epoch=?", newEpoch, id, curRev, oldEpoch); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "UPDATE assets SET lifecycle_state=1,archived_at=?,archive_op=? WHERE id=?", nowStr, generatedArchiveOp, id); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM semantic_jobs WHERE asset=?", id); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "UPDATE organization_execution SET request_id='',token='',expires=0,covered_end_rune=0 WHERE asset=?", id); e != nil {
						return e
					}
					if err := cascadeOutgoingQualifiersTx(ctx, tx, id, []string{curPayload}, false); err != nil {
						return err
					}
					if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,0,'',0,0)", id); e != nil {
						return e
					}
					needWake = true
					out.Results = append(out.Results, contract.CurateItemResult{
						ID:             id,
						Revision:       curRev,
						LifecycleState: contract.LifecycleArchived,
						RetrievalTier:  decodeRetrievalTier(curTier),
						ArchivedAt:     nowStr,
						ArchiveOp:      generatedArchiveOp,
					})

				case contract.CurateActionRestore:
					if curLifecycle != 1 {
						return fmt.Errorf("%w: 目标记录并非归档状态", contract.ErrPurgeScopeChanged)
					}
					wantArchiveOp := strings.TrimSpace(t.ExpectedArchiveOp)
					if wantArchiveOp == "" {
						wantArchiveOp = batchArchiveOp
					} else if batchArchiveOp != "" && wantArchiveOp != batchArchiveOp {
						return errors.New("目标 expected_archive_op 与整批 archive_op 不一致")
					}
					if curArchiveOp == "" || curArchiveOp != wantArchiveOp {
						return fmt.Errorf("%w: 移出批次标识 archive_op 不匹配，拒绝错批恢复", contract.ErrPurgeScopeChanged)
					}
					var oldEpoch uint64
					if e := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?),0)", id).Scan(&oldEpoch); e != nil {
						return e
					}
					newEpoch := oldEpoch + 1
					if _, e := tx.ExecContext(ctx, "INSERT INTO source_epochs(id,revision) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET revision=excluded.revision", id, newEpoch); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "UPDATE organizations SET source_epoch=? WHERE asset=? AND revision=? AND state<>'retired' AND source_epoch=?", newEpoch, id, curRev, oldEpoch); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "UPDATE assets SET lifecycle_state=0,archived_at='',archive_op='' WHERE id=?", id); e != nil {
						return e
					}
					if err := cascadeOutgoingQualifiersTx(ctx, tx, id, []string{curPayload}, false); err != nil {
						return err
					}
					hasSem, e := hasActiveSemanticResultTx(ctx, tx, id, curRev)
					if e != nil {
						return e
					}
					if !hasSem {
						if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO semantic_jobs(asset,revision,reason) VALUES(?,?,'restored')", id, curRev); e != nil {
							return e
						}
					}
					needWake = true
					out.Results = append(out.Results, contract.CurateItemResult{
						ID:             id,
						Revision:       curRev,
						LifecycleState: contract.LifecycleActive,
						RetrievalTier:  decodeRetrievalTier(curTier),
					})
				}
			}

			if _, e := tx.ExecContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key='asset_epoch'"); e != nil {
				return e
			}
			if action == contract.CurateActionRemove || action == contract.CurateActionRestore {
				if _, e := tx.ExecContext(ctx, "UPDATE derived_state SET epoch=epoch+1 WHERE singleton=1"); e != nil {
					return e
				}
			}
			if hasOp {
				encoded, e := json.Marshal(out)
				if e != nil {
					return e
				}
				if e := writeRawReceipt(ctx, tx, op, encoded); e != nil {
					return e
				}
			}
			return nil
		})
	})
	if err == nil && needWake {
		s.wakeMaintenance()
		s.signalOrganizationJobs()
	}
	return out, err
}

func cascadeOutgoingQualifiersTx(ctx context.Context, tx *sql.Tx, sourceID string, payloads []string, isPurge bool) error {
	cleanPayloads := make([]any, 0, len(payloads))
	var ph strings.Builder
	seen := map[string]bool{}
	for _, p := range payloads {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		if len(cleanPayloads) > 0 {
			ph.WriteByte(',')
		}
		ph.WriteByte('?')
		cleanPayloads = append(cleanPayloads, p)
	}
	if len(cleanPayloads) == 0 {
		return nil
	}
	args := append(cleanPayloads, sourceID)
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT target FROM explicit_links WHERE payload IN ("+ph.String()+") AND qualifies=1 AND target<>?", args...)
	if err != nil {
		return err
	}
	var targets []string
	for rows.Next() {
		var tgt string
		if sErr := rows.Scan(&tgt); sErr != nil {
			rows.Close()
			return sErr
		}
		targets = append(targets, tgt)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return rErr
	}
	rows.Close()

	forgetInt := 0
	if isPurge {
		forgetInt = 1
	}
	for _, tgt := range targets {
		if _, e := tx.ExecContext(ctx, "INSERT INTO source_epochs(id,revision) VALUES(?,1) ON CONFLICT(id) DO UPDATE SET revision=revision+1", tgt); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,0,'',?,0)", tgt, forgetInt); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO semantic_jobs(asset,revision,reason)
 SELECT id,revision,'qualifier_changed' FROM live_assets WHERE id=?
 ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,reason=excluded.reason`, tgt); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `UPDATE organization_execution
 SET request_id='',token='',expires=0,attempts=0,tokens_used=0,uncertain_state=0,last_block_reason='',covered_end_rune=0
 WHERE asset=?`, tgt); e != nil {
			return e
		}
	}
	return nil
}

type preStagedRedact struct {
	id              string
	expectedRev     uint64
	oldSourceEpoch  uint64
	stagedCurrent   Staged
	hasOriginal     bool
	expectedOrigRev uint64
	expectedOrigPay string
	replaceOriginal bool
	stagedOriginal  Staged
}

func tombstoneOperationReceiptsTx(ctx context.Context, tx *sql.Tx, scope string, targetSet map[string]bool) error {
	rows, err := tx.QueryContext(ctx, "SELECT system,principal,id,kind,results FROM operation_receipts")
	if err != nil {
		return err
	}
	type receiptUpdate struct {
		system, principal, id string
		results               []byte
	}
	var updates []receiptUpdate
	for rows.Next() {
		var sys, prin, id, kind string
		var raw []byte
		if sErr := rows.Scan(&sys, &prin, &id, &kind, &raw); sErr != nil {
			rows.Close()
			return sErr
		}
		if kind == "curate" || kind == "purge" {
			continue
		}
		var outcomes []contract.MutationOutcome
		if json.Unmarshal(raw, &outcomes) != nil {
			continue
		}
		changed := false
		for i := range outcomes {
			aid := strings.TrimSpace(outcomes[i].Asset.ID)
			if aid == "" || !targetSet[aid] {
				continue
			}
			if scope == contract.PurgeScopeAsset {
				if !outcomes[i].Purged || outcomes[i].Error != "" {
					outcomes[i].Purged = true
					outcomes[i].Error = ""
					changed = true
				}
			} else if outcomes[i].Error != "" {
				if outcomes[i].Asset.Revision == 0 {
					outcomes[i].Error = "操作失败"
				} else {
					outcomes[i].Error = ""
				}
				changed = true
			}
		}
		if changed {
			enc, mErr := json.Marshal(outcomes)
			if mErr != nil {
				rows.Close()
				return mErr
			}
			updates = append(updates, receiptUpdate{system: sys, principal: prin, id: id, results: enc})
		}
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return rErr
	}
	rows.Close()

	for _, u := range updates {
		if _, e := tx.ExecContext(ctx, "UPDATE operation_receipts SET results=? WHERE system=? AND principal=? AND id=?", u.results, u.system, u.principal, u.id); e != nil {
			return e
		}
	}
	return nil
}

func (s *Store) resolveLifecycleOperation(ctx context.Context, kind, rawClientOpID string, marshalPayload func() ([]byte, error)) (contract.OperationIdentity, bool, error) {
	op, hasOp := contract.Operation(ctx)
	if len(rawClientOpID) > 256 {
		return contract.OperationIdentity{}, false, errors.New("client_operation_id 长度无效")
	}
	clientOpID := strings.TrimSpace(rawClientOpID)
	if rawClientOpID != "" && clientOpID == "" {
		return contract.OperationIdentity{}, false, errors.New("client_operation_id 不能为空")
	}
	if hasOp {
		if clientOpID != "" && op.ID != clientOpID {
			return contract.OperationIdentity{}, false, errors.New("client_operation_id 与传输操作身份不一致")
		}
		if err := validOperation(op); err != nil {
			return contract.OperationIdentity{}, false, err
		}
		return op, true, nil
	}
	if clientOpID == "" {
		return contract.OperationIdentity{}, false, nil
	}
	raw, err := marshalPayload()
	if err != nil {
		return contract.OperationIdentity{}, false, err
	}
	h := sha256.New()
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write(raw)
	sysID := strings.TrimSpace(contract.InformationSystem(ctx))
	var gen uint64
	if err := s.view(workContext(ctx, controlWork), func(q queryer) error {
		if sysID == "" {
			_ = q.QueryRowContext(ctx, "SELECT system FROM access_header WHERE singleton=1").Scan(&sysID)
		}
		return q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='operation_generation'").Scan(&gen)
	}); err != nil {
		return contract.OperationIdentity{}, false, err
	}
	if strings.TrimSpace(sysID) == "" {
		sysID = "local"
	}
	if gen == 0 {
		gen = 1
	}
	op = contract.OperationIdentity{
		ID:         clientOpID,
		System:     strings.TrimSpace(sysID),
		Principal:  contract.LocalPrincipal,
		Generation: gen,
		Kind:       kind,
		Digest:     hex.EncodeToString(h.Sum(nil)),
	}
	if err := validOperation(op); err != nil {
		return contract.OperationIdentity{}, false, err
	}
	return op, true, nil
}

func wrapPurgeReceiptLookupError(err error) error {
	if err != nil && strings.Contains(err.Error(), "同一操作不能更换内容") {
		return fmt.Errorf("%w: %v", contract.ErrPurgeConflict, err)
	}
	return err
}

func readBoundedDetailsSlice(ctx context.Context, budget *resourcebudget.Budget, rc io.ReadCloser) ([]byte, func(), error) {
	const maxDetailsBytes = 1024 * 1024
	raw, err := io.ReadAll(io.LimitReader(rc, maxDetailsBytes+1))
	_ = rc.Close()
	if err != nil {
		return nil, func() {}, err
	}
	if len(raw) > maxDetailsBytes {
		return nil, func() {}, errors.New("资产元数据超出 1 MiB 上限")
	}
	if len(raw) > 0 && budget != nil {
		rel, bErr := budget.Acquire(ctx, int64(len(raw)), false)
		if bErr != nil {
			return nil, func() {}, bErr
		}
		return raw, rel, nil
	}
	return raw, func() {}, nil
}

func loadPurgeReceiptQueryer(ctx context.Context, q queryer, opID string) (contract.PurgeReceipt, error) {
	var out contract.PurgeReceipt
	err := q.QueryRowContext(ctx, "SELECT id,scope,state,barrier_del_epoch FROM purge_operations WHERE id=?", opID).Scan(
		&out.OperationID, &out.Scope, &out.State, &out.BarrierDeletionEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, err
	}
	rows, err := q.QueryContext(ctx, "SELECT asset,revision FROM purge_targets WHERE operation=? ORDER BY asset", opID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var ts contract.PurgeTargetStatus
		if sErr := rows.Scan(&ts.ID, &ts.Revision); sErr != nil {
			return out, sErr
		}
		ts.Status = out.State
		out.Targets = append(out.Targets, ts)
	}
	return out, rows.Err()
}

// Purge executes direct zero-approval physical erasure across asset, history, and span_redact scopes,
// or queries durable purge operation status.
func (s *Store) Purge(ctx context.Context, req contract.PurgeRequest) (contract.PurgeReceipt, error) {
	action := strings.TrimSpace(req.Action)
	if action == "" {
		if len(req.Targets) > 0 || req.Scope != "" {
			action = contract.PurgeActionExecute
		} else {
			action = contract.PurgeActionStatus
		}
	}
	switch action {
	case contract.PurgeActionStatus:
		opID := strings.TrimSpace(req.OperationID)
		if opID == "" {
			return contract.PurgeReceipt{}, errors.New("查询擦除状态必须提供 operation_id")
		}
		if strings.TrimSpace(req.Scope) != "" || len(req.Targets) > 0 || strings.TrimSpace(req.ClientOperationID) != "" {
			return contract.PurgeReceipt{}, errors.New("status 动作仅接受 operation_id")
		}
		var out contract.PurgeReceipt
		err := s.view(workContext(ctx, controlWork), func(q queryer) error {
			if e := checkAccess(ctx, q); e != nil {
				return e
			}
			var e error
			out, e = loadPurgeReceiptQueryer(ctx, q, opID)
			return e
		})
		return out, err

	case contract.PurgeActionExecute:
		if strings.TrimSpace(req.OperationID) != "" {
			return contract.PurgeReceipt{}, errors.New("execute 动作不接受查询字段 operation_id；跨次重试幂等请使用 client_operation_id")
		}
	default:
		return contract.PurgeReceipt{}, fmt.Errorf("不支持的擦除动作 %q", req.Action)
	}

	s.purgeGateMu.Lock()
	if s.shuttingDown {
		s.purgeGateMu.Unlock()
		return contract.PurgeReceipt{}, ErrStoreShuttingDown
	}
	s.activePurgeExecutes++
	s.purgeGateMu.Unlock()
	defer func() {
		s.purgeGateMu.Lock()
		s.activePurgeExecutes--
		s.purgeGateMu.Unlock()
	}()

	scope := strings.TrimSpace(req.Scope)
	switch scope {
	case contract.PurgeScopeAsset, contract.PurgeScopeHistory, contract.PurgeScopeSpanRedact:
	default:
		return contract.PurgeReceipt{}, fmt.Errorf("不支持的擦除范围 %q", req.Scope)
	}
	if len(req.Targets) == 0 || len(req.Targets) > contract.MaxLifecycleTargets {
		return contract.PurgeReceipt{}, fmt.Errorf("单次擦除目标数量须在 1 至 %d 之间", contract.MaxLifecycleTargets)
	}
	seen := make(map[string]bool, len(req.Targets))
	sortedTargets := make([]contract.PurgeTarget, len(req.Targets))
	for i, t := range req.Targets {
		id := strings.TrimSpace(t.ID)
		if id == "" || t.ExpectedRevision == 0 {
			return contract.PurgeReceipt{}, errors.New("擦除目标必须指定有效 id 与 expected_revision")
		}
		if seen[id] {
			return contract.PurgeReceipt{}, errors.New("同一擦除请求包含重复目标")
		}
		if scope == contract.PurgeScopeSpanRedact && len(t.Spans) == 0 {
			return contract.PurgeReceipt{}, errors.New("span_redact 必须指定待脱敏 spans")
		}
		if scope != contract.PurgeScopeSpanRedact && len(t.Spans) > 0 {
			return contract.PurgeReceipt{}, errors.New("仅 span_redact 允许传入 spans")
		}
		seen[id] = true
		t.ID = id
		sortedTargets[i] = t
	}
	sort.Slice(sortedTargets, func(i, j int) bool { return sortedTargets[i].ID < sortedTargets[j].ID })

	op, hasOp, err := s.resolveLifecycleOperation(ctx, "ownward_purge", req.ClientOperationID, func() ([]byte, error) {
		clean := contract.PurgeRequest{
			Action:  contract.PurgeActionExecute,
			Scope:   scope,
			Targets: sortedTargets,
		}
		return json.Marshal(clean)
	})
	if err != nil {
		return contract.PurgeReceipt{}, err
	}
	if hasOp {
		// Fast-path idempotent replay check before any pre-staging work.
		var replay contract.PurgeReceipt
		var replayFound bool
		if vErr := s.view(workContext(ctx, controlWork), func(q queryer) error {
			if e := checkAccess(ctx, q); e != nil {
				return e
			}
			_, data, found, e := lookupRawReceipt(ctx, q, op)
			if e != nil || !found {
				return wrapPurgeReceiptLookupError(e)
			}
			if e := json.Unmarshal(data, &replay); e != nil {
				return e
			}
			if live, lErr := loadPurgeReceiptQueryer(ctx, q, replay.OperationID); lErr == nil {
				replay = live
			}
			replayFound = true
			return nil
		}); vErr != nil {
			return contract.PurgeReceipt{}, vErr
		} else if replayFound {
			return replay, nil
		}
	}

	rawID, err := newID()
	if err != nil {
		return contract.PurgeReceipt{}, err
	}
	opID := "prg_" + rawID[:24]

	// Pre-stage span_redact payloads outside writeMu under bounded 4 MiB request sub-budget (§4.2.4 #3).
	var preStaged map[string]*preStagedRedact
	committed := false
	defer func() {
		if !committed && len(preStaged) > 0 {
			cleanCtx := context.WithoutCancel(ctx)
			for _, ps := range preStaged {
				if ps.stagedCurrent.ID != "" {
					_ = s.Abandon(cleanCtx, ps.stagedCurrent)
				}
				if ps.stagedOriginal.ID != "" {
					_ = s.Abandon(cleanCtx, ps.stagedOriginal)
				}
			}
		}
	}()

	if scope == contract.PurgeScopeSpanRedact {
		if resourcebudget.FromContext(ctx, nil) == nil && s.budget != nil {
			budgetRel, bErr := s.budget.Acquire(ctx, 4*resourcebudget.MiB, false)
			if bErr != nil {
				return contract.PurgeReceipt{}, bErr
			}
			defer budgetRel()
			work, wErr := resourcebudget.New(4*resourcebudget.MiB, 0)
			if wErr != nil {
				return contract.PurgeReceipt{}, wErr
			}
			ctx = resourcebudget.WithContext(ctx, work)
		}
		activeBudget := resourcebudget.FromContext(ctx, s.budget)

		stageKey := "purge:" + opID
		if hasOp {
			stageKey = operationKey(op)
		}
		preStaged = make(map[string]*preStagedRedact, len(sortedTargets))
		for _, t := range sortedTargets {
			var curRev, srcEpoch, origRev uint64
			var origPayload string
			var hasOrig bool
			if err := s.view(ctx, func(q queryer) error {
				if e := checkAccess(ctx, q); e != nil {
					return e
				}
				if e := q.QueryRowContext(ctx, "SELECT revision FROM searchable_assets WHERE id=?", t.ID).Scan(&curRev); e != nil {
					if errors.Is(e, sql.ErrNoRows) {
						return contract.ErrPurgeScopeChanged
					}
					return e
				}
				if curRev != t.ExpectedRevision {
					return contract.ErrPurgeScopeChanged
				}
				if e := q.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?),0)", t.ID).Scan(&srcEpoch); e != nil {
					return e
				}
				oErr := q.QueryRowContext(ctx, "SELECT revision,payload FROM asset_originals WHERE asset=?", t.ID).Scan(&origRev, &origPayload)
				if oErr == nil {
					hasOrig = true
				} else if !errors.Is(oErr, sql.ErrNoRows) {
					return oErr
				}
				return nil
			}); err != nil {
				return contract.PurgeReceipt{}, err
			}

			curContentSrc := storePartSource{store: s, id: t.ID, revision: t.ExpectedRevision, includeArchived: true}
			curSplices, err := resolveSpanRedactSplices(ctx, curContentSrc, t.Spans)
			if err != nil {
				return contract.PurgeReceipt{}, err
			}
			redactedCurContent := splicedContentSource{base: curContentSrc, splices: curSplices}

			detRC, err := s.OpenDetailsScope(ctx, t.ID, t.ExpectedRevision, true)
			if err != nil {
				return contract.PurgeReceipt{}, err
			}
			oldDetailsBytes, detRel, err := readBoundedDetailsSlice(ctx, activeBudget, detRC)
			if err != nil {
				return contract.PurgeReceipt{}, err
			}
			newDetailsBytes, newLinks, err := RewriteDetailsForSplices(ctx, t.ID, curContentSrc, redactedCurContent, oldDetailsBytes, curSplices, true)
			if err != nil {
				detRel()
				return contract.PurgeReceipt{}, err
			}

			ps := &preStagedRedact{
				id:              t.ID,
				expectedRev:     t.ExpectedRevision,
				oldSourceEpoch:  srcEpoch,
				hasOriginal:     hasOrig,
				expectedOrigRev: origRev,
				expectedOrigPay: origPayload,
			}
			preStaged[t.ID] = ps

			// Validate asset_originals BEFORE committing any changes:
			// Every redacted string S must either match its (prefix, S, suffix) anchor uniquely (1x)
			// in original, OR bare S must appear 0x in original; otherwise abort and guide caller
			// to run scope="history" (or scope="asset") first (§4.2.4 #3).
			if hasOrig {
				origContentSrc := storePartSource{store: s, id: t.ID, includeArchived: true, original: true}
				var origSplices []byteSplice
				for _, sp := range curSplices {
					mAnchor, mErr := streamMatchPattern(ctx, origContentSrc, sp.anchorPref, sp.exactStr, sp.anchorSuff)
					if mErr != nil {
						detRel()
						return contract.PurgeReceipt{}, mErr
					}
					if mAnchor.count == 1 {
						origSplices = append(origSplices, byteSplice{
							startByte:   mAnchor.startByte,
							endByte:     mAnchor.endByte,
							startRune:   mAnchor.startRune,
							endRune:     mAnchor.endRune,
							replacement: sp.replacement,
							replRunes:   sp.replRunes,
							exactStr:    sp.exactStr,
						})
						continue
					}
					mBare, bErr := streamMatchPattern(ctx, origContentSrc, "", sp.exactStr, "")
					if bErr != nil {
						detRel()
						return contract.PurgeReceipt{}, bErr
					}
					if mBare.count > 0 {
						detRel()
						return contract.PurgeReceipt{}, errors.New("历史留存原件仍含待抹除敏感串但邻文已变化或存在多处同串歧义，请先执行 scope=\"history\" 清零历史原件（或改用 scope=\"asset\"）后再局部脱敏")
					}
				}
				if len(origSplices) > 0 {
					sort.Slice(origSplices, func(i, j int) bool { return origSplices[i].startRune < origSplices[j].startRune })
					for i := 1; i < len(origSplices); i++ {
						if origSplices[i].startRune < origSplices[i-1].endRune {
							detRel()
							return contract.PurgeReceipt{}, errors.New("历史原件中待脱敏定位重叠，请先执行 scope=\"history\" 清零历史原件")
						}
					}
					redactedOrigContent := splicedContentSource{base: origContentSrc, splices: origSplices}
					_, origDetRC, oErr := s.OpenOriginalScope(ctx, t.ID, true, true)
					if oErr != nil {
						detRel()
						return contract.PurgeReceipt{}, oErr
					}
					oldOrigDetailsBytes, origDetRel, rErr := readBoundedDetailsSlice(ctx, activeBudget, origDetRC)
					if rErr != nil {
						detRel()
						return contract.PurgeReceipt{}, rErr
					}
					newOrigDetails, newOrigLinks, wErr := RewriteDetailsForSplices(ctx, t.ID, origContentSrc, redactedOrigContent, oldOrigDetailsBytes, origSplices, true)
					if wErr != nil {
						origDetRel()
						detRel()
						return contract.PurgeReceipt{}, wErr
					}
					stagedOrig, sErr := s.StageForAsset(ctx, stageKey, t.ID, srcEpoch, redactedOrigContent, StringSource(string(newOrigDetails)))
					origDetRel()
					if sErr != nil {
						detRel()
						return contract.PurgeReceipt{}, sErr
					}
					ps.replaceOriginal = true
					ps.stagedOriginal = stagedOrig
					for _, lnk := range newOrigLinks {
						if lErr := s.StageLink(ctx, stagedOrig, lnk); lErr != nil {
							detRel()
							return contract.PurgeReceipt{}, lErr
						}
					}
				}
			}

			stagedCur, err := s.StageForAsset(ctx, stageKey, t.ID, srcEpoch, redactedCurContent, StringSource(string(newDetailsBytes)))
			detRel()
			if err != nil {
				return contract.PurgeReceipt{}, err
			}
			ps.stagedCurrent = stagedCur
			for _, lnk := range newLinks {
				if err := s.StageLink(ctx, stagedCur, lnk); err != nil {
					return contract.PurgeReceipt{}, err
				}
			}
			if err := s.prepareLexical(ctx, stagedCur, t.ID); err != nil {
				return contract.PurgeReceipt{}, err
			}
		}
	}

	var out contract.PurgeReceipt
	var barrierDelEpoch uint64
	ctrlCtx := workContext(ctx, controlWork)

	err = contract.Commit(ctrlCtx, func() error {
		return s.write(ctrlCtx, func(tx *sql.Tx) error {
			if s.isShuttingDown() {
				return ErrStoreShuttingDown
			}
			if e := checkAccess(ctx, tx); e != nil {
				return e
			}
			if hasOp {
				_, data, found, e := lookupRawReceipt(ctx, tx, op)
				if e != nil {
					return wrapPurgeReceiptLookupError(e)
				}
				if found {
					if e := json.Unmarshal(data, &out); e != nil {
						return e
					}
					if live, lErr := loadPurgeReceiptQueryer(ctx, tx, out.OperationID); lErr == nil {
						out = live
					}
					return nil
				}
			}

			type verifiedTarget struct {
				id           string
				curRev       uint64
				curPayload   string
				curLifecycle int
				oldEpoch     uint64
				hasOrig      bool
				origRev      uint64
				origPayload  string
			}
			verified := make([]verifiedTarget, 0, len(sortedTargets))
			targetSet := make(map[string]bool, len(sortedTargets))

			for _, t := range sortedTargets {
				var vt verifiedTarget
				vt.id = t.ID
				e := tx.QueryRowContext(ctx, "SELECT revision,payload,lifecycle_state FROM searchable_assets WHERE id=?", t.ID).Scan(&vt.curRev, &vt.curPayload, &vt.curLifecycle)
				if errors.Is(e, sql.ErrNoRows) || vt.curRev != t.ExpectedRevision {
					if e != nil && !errors.Is(e, sql.ErrNoRows) {
						return e
					}
					return contract.ErrPurgeScopeChanged
				}
				if e != nil {
					return e
				}
				if e := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?),0)", t.ID).Scan(&vt.oldEpoch); e != nil {
					return e
				}
				oErr := tx.QueryRowContext(ctx, "SELECT revision,payload FROM asset_originals WHERE asset=?", t.ID).Scan(&vt.origRev, &vt.origPayload)
				if oErr == nil {
					vt.hasOrig = true
				} else if !errors.Is(oErr, sql.ErrNoRows) {
					return oErr
				}
				if scope == contract.PurgeScopeSpanRedact {
					ps := preStaged[t.ID]
					if ps == nil || vt.oldEpoch != ps.oldSourceEpoch || vt.hasOrig != ps.hasOriginal || vt.origRev != ps.expectedOrigRev || vt.origPayload != ps.expectedOrigPay {
						return contract.ErrPurgeScopeChanged
					}
				}
				verified = append(verified, vt)
				targetSet[t.ID] = true
			}

			// Advance deletion_epoch++ monotonically across both store_meta and access_header
			// (without advancing access_header.revision or operation_generation!).
			if _, e := tx.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('deletion_epoch', ("+currentDeletionEpochSQL+")+1) ON CONFLICT(key) DO UPDATE SET value=("+currentDeletionEpochSQL+")+1"); e != nil {
				return e
			}
			if e := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='deletion_epoch'").Scan(&barrierDelEpoch); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "UPDATE access_header SET deletion_epoch=? WHERE singleton=1", barrierDelEpoch); e != nil {
				return e
			}
			var rawHeader []byte
			if e := tx.QueryRowContext(ctx, "SELECT data FROM authority_header WHERE singleton=1").Scan(&rawHeader); e == nil {
				if cs, dErr := decodePersistedControlHeader(rawHeader); dErr == nil && cs.InformationControl != nil {
					cs.InformationControl.DeletionRevision = barrierDelEpoch
					if updated, mErr := encodePersistedControlHeader(cs); mErr == nil {
						_, _ = tx.ExecContext(ctx, "UPDATE authority_header SET data=? WHERE singleton=1", updated)
					}
				}
			}

			nowMilli := s.now().UnixMilli()
			nowStamp := stamp(s.now())
			if _, e := tx.ExecContext(ctx, `INSERT INTO purge_operations(id,principal,scope,state,barrier_del_epoch,started_at,completed_at,error)
 VALUES(?,?,?,'cleaning',?,?,0,'')`, opID, contract.LocalPrincipal, scope, barrierDelEpoch, nowMilli); e != nil {
				return e
			}

			out = contract.PurgeReceipt{
				OperationID:          opID,
				Scope:                scope,
				State:                "cleaning",
				BarrierDeletionEpoch: barrierDelEpoch,
				Targets:              make([]contract.PurgeTargetStatus, 0, len(verified)),
			}

			for _, vt := range verified {
				newEpoch := vt.oldEpoch + 1
				if _, e := tx.ExecContext(ctx, "INSERT INTO source_epochs(id,revision) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET revision=excluded.revision", vt.id, newEpoch); e != nil {
					return e
				}
				resultRev := vt.curRev
				if scope == contract.PurgeScopeSpanRedact {
					resultRev = vt.curRev + 1
				}
				if _, e := tx.ExecContext(ctx, "INSERT INTO purge_targets(operation,asset,revision,barrier_source_epoch) VALUES(?,?,?,?)", opID, vt.id, resultRev, newEpoch); e != nil {
					return e
				}

				switch scope {
				case contract.PurgeScopeAsset:
					var docTerms int64
					_ = tx.QueryRowContext(ctx, "SELECT coalesce((SELECT max(length,0) FROM lexical_documents WHERE payload=?),0)", vt.curPayload).Scan(&docTerms)
					if _, e := tx.ExecContext(ctx, "UPDATE lexical_stats SET documents=max(0,documents-1),terms=max(0,terms-?) WHERE singleton=1", docTerms); e != nil {
						return e
					}
					allPayloads, e := collectAssetPayloadsTx(ctx, tx, vt.id, vt.curPayload, vt.origPayload, "")
					if e != nil {
						return e
					}
					if err := cascadeOutgoingQualifiersTx(ctx, tx, vt.id, allPayloads, true); err != nil {
						return err
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM semantic_jobs WHERE asset=?", vt.id); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM organization_execution WHERE asset=?", vt.id); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM asset_originals WHERE asset=?", vt.id); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM assets WHERE id=?", vt.id); e != nil {
						return e
					}
					for _, p := range allPayloads {
						if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO scrub_payloads(operation,payload,reason) VALUES(?,?,'purge_asset')", opID, p); e != nil {
							return e
						}
					}
					if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,0,'',1,0)", vt.id); e != nil {
						return e
					}

				case contract.PurgeScopeHistory:
					// Carry forward ONLY unretired organizations and exact current_revision dependencies matching oldEpoch (§4.2.4 #1 ①).
					if _, e := tx.ExecContext(ctx, "UPDATE organizations SET source_epoch=? WHERE asset=? AND revision=? AND state<>'retired' AND source_epoch=?", newEpoch, vt.id, vt.curRev, vt.oldEpoch); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "UPDATE dependencies SET source_epoch=? WHERE asset=? AND revision=? AND source_epoch=?", newEpoch, vt.id, vt.curRev, vt.oldEpoch); e != nil {
						return e
					}
					histPayloads, e := collectAssetPayloadsTx(ctx, tx, vt.id, "", vt.origPayload, vt.curPayload)
					if e != nil {
						return e
					}
					// Cascade only historical-only outgoing qualifies -> B_old that no longer exist on vt.curPayload (§4.2.4 #1 ②).
					if err := cascadeHistoricalOnlyQualifiersTx(ctx, tx, vt.id, vt.curPayload, histPayloads); err != nil {
						return err
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM asset_originals WHERE asset=?", vt.id); e != nil {
						return e
					}
					for _, p := range histPayloads {
						if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO scrub_payloads(operation,payload,reason) VALUES(?,?,'purge_history')", opID, p); e != nil {
							return e
						}
					}
					if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,?,'before_revision',1,0)", vt.id, vt.curRev); e != nil {
						return e
					}

				case contract.PurgeScopeSpanRedact:
					ps := preStaged[vt.id]
					var oldTerms, newTerms int64
					_ = tx.QueryRowContext(ctx, "SELECT coalesce((SELECT max(length,0) FROM lexical_documents WHERE payload=?),0)", vt.curPayload).Scan(&oldTerms)
					_ = tx.QueryRowContext(ctx, "SELECT coalesce((SELECT max(length,0) FROM lexical_documents WHERE payload=?),0)", ps.stagedCurrent.ID).Scan(&newTerms)
					if _, e := tx.ExecContext(ctx, "UPDATE lexical_stats SET terms=max(0,terms-?+?) WHERE singleton=1", oldTerms, newTerms); e != nil {
						return e
					}
					keepOrigPayload := vt.origPayload
					if ps.replaceOriginal {
						keepOrigPayload = ps.stagedOriginal.ID
					}
					if _, e := tx.ExecContext(ctx, "UPDATE assets SET revision=?,updated=?,payload=? WHERE id=?", resultRev, nowStamp, ps.stagedCurrent.ID, vt.id); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "UPDATE payloads SET state='published',asset_id=?,source_epoch=? WHERE id=?", vt.id, newEpoch, ps.stagedCurrent.ID); e != nil {
						return e
					}
					if ps.replaceOriginal {
						if _, e := tx.ExecContext(ctx, "UPDATE asset_originals SET payload=? WHERE asset=?", ps.stagedOriginal.ID, vt.id); e != nil {
							return e
						}
						if _, e := tx.ExecContext(ctx, "UPDATE payloads SET state='published',asset_id=?,source_epoch=? WHERE id=?", vt.id, newEpoch, ps.stagedOriginal.ID); e != nil {
							return e
						}
					}
					scrubList, e := collectRedactScrubPayloadsTx(ctx, tx, vt.id, vt.curPayload, vt.origPayload, ps.replaceOriginal, ps.stagedCurrent.ID, keepOrigPayload)
					if e != nil {
						return e
					}
					if err := cascadeOutgoingQualifiersTx(ctx, tx, vt.id, append(scrubList, ps.stagedCurrent.ID), true); err != nil {
						return err
					}
					for _, p := range scrubList {
						if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO scrub_payloads(operation,payload,reason) VALUES(?,?,'purge_span_redact')", opID, p); e != nil {
							return e
						}
					}
					// Only enqueue semantic_jobs when the redacted asset is active (lifecycle_state == 0).
					if vt.curLifecycle == 0 {
						if _, e := tx.ExecContext(ctx, "INSERT INTO semantic_jobs(asset,revision,reason) VALUES(?,?,'updated') ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,reason=excluded.reason", vt.id, resultRev); e != nil {
							return e
						}
					} else {
						if _, e := tx.ExecContext(ctx, "DELETE FROM semantic_jobs WHERE asset=?", vt.id); e != nil {
							return e
						}
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM organization_execution WHERE asset=?", vt.id); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,0,'',1,0)", vt.id); e != nil {
						return e
					}
				}

				out.Targets = append(out.Targets, contract.PurgeTargetStatus{
					ID:       vt.id,
					Revision: resultRev,
					Status:   "cleaning",
				})
			}

			if err := tombstoneOperationReceiptsTx(ctx, tx, scope, targetSet); err != nil {
				return err
			}
			if _, e := tx.ExecContext(ctx, "UPDATE store_meta SET value=value+1 WHERE key='asset_epoch'"); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "UPDATE derived_state SET epoch=epoch+1 WHERE singleton=1"); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO derived_reclaim(kind,id,reason) SELECT DISTINCT 'vector_pack',space,'purge' FROM vector_blocks WHERE state='active'"); e != nil {
				return e
			}
			if hasOp {
				encoded, e := json.Marshal(out)
				if e != nil {
					return e
				}
				if e := writeRawReceipt(ctx, tx, op, encoded); e != nil {
					return e
				}
			}
			s.bumpVectorDepletion()
			committed = true
			return nil
		})
	})
	if err == nil && committed {
		s.evictLexicalSessionsBeforeDelEpoch(ctx, barrierDelEpoch)
		s.wakeMaintenance()
		if scope == contract.PurgeScopeSpanRedact {
			s.signalOrganizationJobs()
		}
	}
	return out, err
}

func collectAssetPayloadsTx(ctx context.Context, tx *sql.Tx, assetID, curPayload, origPayload, excludePayload string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" || p == excludePayload || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	add(curPayload)
	add(origPayload)

	for _, q := range []string{
		"SELECT id FROM payloads WHERE asset_id=? ORDER BY id",
		"SELECT payload FROM reclaim_jobs WHERE asset_id=? ORDER BY payload",
	} {
		rows, err := tx.QueryContext(ctx, q, assetID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p string
			if sErr := rows.Scan(&p); sErr != nil {
				rows.Close()
				return nil, sErr
			}
			add(p)
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return nil, rErr
		}
		rows.Close()
	}
	return out, nil
}

func collectRedactScrubPayloadsTx(ctx context.Context, tx *sql.Tx, assetID, oldCurPayload, oldOrigPayload string, replacedOrig bool, newCurPayload, keepOrigPayload string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" || p == newCurPayload || p == keepOrigPayload || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	add(oldCurPayload)
	if replacedOrig {
		add(oldOrigPayload)
	}
	for _, q := range []string{
		"SELECT id FROM payloads WHERE asset_id=? AND state='published' ORDER BY id",
		"SELECT payload FROM reclaim_jobs WHERE asset_id=? ORDER BY payload",
	} {
		rows, err := tx.QueryContext(ctx, q, assetID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p string
			if sErr := rows.Scan(&p); sErr != nil {
				rows.Close()
				return nil, sErr
			}
			add(p)
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return nil, rErr
		}
		rows.Close()
	}
	return out, nil
}

func cascadeHistoricalOnlyQualifiersTx(ctx context.Context, tx *sql.Tx, sourceID, curPayload string, histPayloads []string) error {
	if len(histPayloads) == 0 {
		return nil
	}
	args := make([]any, 0, len(histPayloads)+2)
	var ph strings.Builder
	for i, p := range histPayloads {
		if i > 0 {
			ph.WriteByte(',')
		}
		ph.WriteByte('?')
		args = append(args, p)
	}
	args = append(args, sourceID, curPayload)
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT l.target FROM explicit_links l
 WHERE l.payload IN (`+ph.String()+`) AND l.qualifies=1 AND l.target<>?
   AND NOT EXISTS(SELECT 1 FROM explicit_links cur WHERE cur.payload=? AND cur.qualifies=1 AND cur.target=l.target)`, args...)
	if err != nil {
		return err
	}
	var oldTargets []string
	for rows.Next() {
		var tgt string
		if sErr := rows.Scan(&tgt); sErr != nil {
			rows.Close()
			return sErr
		}
		oldTargets = append(oldTargets, tgt)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return rErr
	}
	rows.Close()

	for _, tgt := range oldTargets {
		if _, e := tx.ExecContext(ctx, "INSERT INTO source_epochs(id,revision) VALUES(?,1) ON CONFLICT(id) DO UPDATE SET revision=revision+1", tgt); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor) VALUES(?,0,'',1,0)", tgt); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO semantic_jobs(asset,revision,reason)
 SELECT id,revision,'qualifier_changed' FROM live_assets WHERE id=?
 ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,reason=excluded.reason`, tgt); e != nil {
			return e
		}
	}
	return nil
}

func (s *Store) scrubPayloadBatch(ctx context.Context, tx *sql.Tx) (bool, error) {
	var opID, id string
	e := tx.QueryRowContext(ctx, "SELECT operation,payload FROM scrub_payloads ORDER BY operation,payload LIMIT 1").Scan(&opID, &id)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	var used bool
	if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets WHERE payload=? UNION ALL SELECT 1 FROM asset_originals WHERE payload=?)", id, id).Scan(&used); e != nil {
		return false, e
	}
	if used {
		if _, e = tx.ExecContext(ctx, "DELETE FROM scrub_payloads WHERE operation=? AND payload=?", opID, id); e != nil {
			return false, e
		}
		return true, nil
	}
	r, e := tx.ExecContext(ctx, "DELETE FROM postings WHERE (term,payload) IN (SELECT term,payload FROM postings WHERE payload=(SELECT id FROM lexical_payload_ids WHERE payload=?) LIMIT 32)", id)
	if e != nil {
		return false, e
	}
	if n, rErr := r.RowsAffected(); rErr != nil || n > 0 {
		return n > 0, rErr
	}
	for _, v := range []struct {
		table, keys string
		n           int
	}{
		{"content_chunks", "payload,part,ordinal", 16},
		{"lexical_contexts", "payload,ordinal", 32},
		{"explicit_links", "payload,ordinal", 64},
		{"lexical_documents", "payload", 1},
	} {
		if more, e := deleteBatch(ctx, tx, v.table, "payload", id, v.keys, v.n); e != nil || more {
			return more, e
		}
	}
	for _, q := range []string{
		"DELETE FROM lexical_payload_ids WHERE payload=?",
		"DELETE FROM scrub_payloads WHERE payload=?",
		"DELETE FROM reclaim_jobs WHERE payload=?",
		"DELETE FROM staging_owners WHERE kind='payload' AND id=?",
		"DELETE FROM payloads WHERE id=?",
	} {
		if _, e = tx.ExecContext(ctx, q, id); e != nil {
			return false, e
		}
	}
	return true, nil
}

func (s *Store) finishPurge(ctx context.Context) (bool, error) {
	type cleaningOp struct {
		id              string
		barrierDelEpoch uint64
		targets         []string
	}
	var ops []cleaningOp
	e := s.view(ctx, func(q queryer) error {
		rows, err := q.QueryContext(ctx, "SELECT id,barrier_del_epoch FROM purge_operations WHERE state='cleaning' ORDER BY started_at,id")
		if err != nil {
			return err
		}
		for rows.Next() {
			var item cleaningOp
			if sErr := rows.Scan(&item.id, &item.barrierDelEpoch); sErr != nil {
				rows.Close()
				return sErr
			}
			ops = append(ops, item)
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return rErr
		}
		rows.Close()
		for i := range ops {
			tRows, tErr := q.QueryContext(ctx, "SELECT asset FROM purge_targets WHERE operation=? ORDER BY asset", ops[i].id)
			if tErr != nil {
				return tErr
			}
			for tRows.Next() {
				var aid string
				if sErr := tRows.Scan(&aid); sErr != nil {
					tRows.Close()
					return sErr
				}
				ops[i].targets = append(ops[i].targets, aid)
			}
			if rErr := tRows.Err(); rErr != nil {
				tRows.Close()
				return rErr
			}
			tRows.Close()
		}
		return nil
	})
	if e != nil {
		return false, e
	}
	if len(ops) == 0 {
		s.readerMu.Lock()
		s.purgeRetryPending = false
		s.readerMu.Unlock()
		return false, nil
	}

	pendingPurgeWorkForOp := func(q queryer, opID string, barrierDelEpoch uint64) (bool, error) {
		var pending bool
		err := q.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM scrub_payloads WHERE operation=?) OR
 EXISTS(SELECT 1 FROM reclaim_jobs WHERE created_del_epoch<=?) OR
 EXISTS(SELECT 1 FROM invalidation_jobs WHERE forget=1) OR
 EXISTS(SELECT 1 FROM derived_reclaim WHERE kind IN ('organization','generation','vector_block','vector_filter'))`,
			opID, barrierDelEpoch).Scan(&pending)
		return pending, err
	}

	var anySQLPending bool
	if e = s.view(ctx, func(q queryer) error {
		for _, item := range ops {
			p, err := pendingPurgeWorkForOp(q, item.id, item.barrierDelEpoch)
			if err != nil {
				return err
			}
			if p {
				anySQLPending = true
				return nil
			}
		}
		return nil
	}); e != nil {
		return false, e
	}
	if anySQLPending {
		return true, nil
	}

	if err := s.runRelatedCleanup(); err != nil {
		return false, err
	}
	if more, e := s.cleanCopies(ctx, true); e != nil || more {
		return more, e
	}
	var hasCopies bool
	if e = s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM controlled_copies)").Scan(&hasCopies)
	}); e != nil || hasCopies {
		if hasCopies {
			s.readerMu.Lock()
			s.purgeRetryPending = true
			s.readerMu.Unlock()
		}
		return false, e
	}

	now := s.now()
	hasReadyCandidate := false
	hasBlockedCandidate := false
	for _, item := range ops {
		blockedWS, wErr := s.hasBlockingLexicalWorkspacesForDelEpoch(ctx, item.barrierDelEpoch)
		if wErr != nil {
			return false, wErr
		}
		if blockedWS || s.hasBlockingDeliveryLease(now, item.barrierDelEpoch, item.targets) {
			hasBlockedCandidate = true
			continue
		}
		hasReadyCandidate = true
	}
	if !hasReadyCandidate {
		s.readerMu.Lock()
		s.purgeRetryPending = true
		s.readerMu.Unlock()
		return false, nil
	}

	s.cancelReaders()
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return false, errors.New("存储已关闭")
	}
	if e = s.writeMu.acquire(ctx, controlWork); e != nil {
		s.mu.RUnlock()
		return false, e
	}
	s.readerMu.Lock()
	beforeSeq := s.readerReleaseSeq
	s.readerMu.Unlock()

	// Drain freelist pages to 0 via incremental_vacuum, then truncate WAL (§4.2.4 #3).
	vacuumErr := func() error {
		for i := 0; i < 4096; i++ {
			var free int
			if qErr := s.writer.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&free); qErr != nil {
				return qErr
			}
			if free == 0 {
				return nil
			}
			rows, qErr := s.writer.QueryContext(ctx, "PRAGMA incremental_vacuum(256)")
			if qErr != nil {
				return qErr
			}
			for rows.Next() {
			}
			rErr := rows.Err()
			_ = rows.Close()
			if rErr != nil {
				return rErr
			}
			var afterFree int
			if qErr := s.writer.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&afterFree); qErr != nil {
				return qErr
			}
			if afterFree >= free {
				return nil
			}
		}
		return nil
	}()
	var ok bool
	if vacuumErr != nil {
		e = vacuumErr
	} else {
		ok, e = s.checkpointLocked(ctx, "TRUNCATE")
	}
	if e == nil && ok {
		s.walNeedsPassive = false
		s.readerMu.Lock()
		s.walRetryPending = false
		s.purgeRetryPending = hasBlockedCandidate
		s.readerMu.Unlock()
	} else {
		s.readerMu.Lock()
		s.purgeRetryPending = true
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

	completedCount := 0
	remainingBlocked := false
	e = s.write(workContext(ctx, controlWork), func(tx *sql.Tx) error {
		var curRunEpoch uint64
		if err := tx.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='run_epoch'").Scan(&curRunEpoch); err != nil {
			return err
		}
		var copiesOrWorkspaces bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM controlled_copies) OR EXISTS(SELECT 1 FROM staging_owners WHERE kind='lexical_workspace' AND epoch<?) OR EXISTS(SELECT 1 FROM derived_reclaim WHERE kind='lexical_workspace')", curRunEpoch).Scan(&copiesOrWorkspaces); err != nil {
			return err
		}
		if copiesOrWorkspaces {
			remainingBlocked = true
			return nil
		}
		commitNow := s.now()
		for _, item := range ops {
			pending, err := pendingPurgeWorkForOp(tx, item.id, item.barrierDelEpoch)
			if err != nil {
				return err
			}
			if pending {
				remainingBlocked = true
				continue
			}
			if s.hasBlockingDiskLexicalWorkspaceForDelEpoch(curRunEpoch, item.barrierDelEpoch) || s.hasBlockingDeliveryLease(commitNow, item.barrierDelEpoch, item.targets) {
				remainingBlocked = true
				continue
			}
			if _, err := tx.ExecContext(ctx, "UPDATE purge_operations SET state='completed',completed_at=?,error='' WHERE id=? AND state='cleaning'", commitNow.UnixMilli(), item.id); err != nil {
				return err
			}
			completedCount++
		}
		return nil
	})
	if remainingBlocked {
		s.readerMu.Lock()
		s.purgeRetryPending = true
		s.readerMu.Unlock()
	}
	return completedCount > 0 && !remainingBlocked, e
}
