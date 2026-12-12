package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"sort"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

const (
	MaxSearchResponseChars      = 48_000
	searchTailReserveChars      = 2_048
	maxMinimalLocatorChars      = 4_096
	maxDirectDeliveryRank       = 8
	maxDirectDeliveryRunes      = 512
	maxDirectDeliveryBytes      = 1_536
	searchPageHardCeilingBytes  = 256 * 1024 // 262,144 B hard whole-page serialization buffer ceiling
	searchSlabBytes             = 16 * 1024
	searchArenaMaxBytes         = 13 * searchSlabBytes // 208 KiB max arena capacity (+ <=16 KiB clar preview + <=4 KiB tail < 256 KiB)
	maxInlineClarificationBytes = 16 * 1024
	maxInlineClarificationUnits = 16_000
	searchCursorHMACDomain      = "srch-v2"
	retrievalModeBrowse         = "browse"
	retrievalModeIdentity       = "identity"
	retrievalModeLexical        = "lexical_only"
	retrievalModeHybrid         = "hybrid"
)

var (
	errSearchItemBudgetExceeded = errors.New("search item exceeded bounded buffer or character budget")
	searchPeakScratchBytes      atomic.Int64
	searchPeakLiveBytes         atomic.Int64
)

func recordSearchScratchPeak(n int) {
	v := int64(n)
	for {
		cur := searchPeakScratchBytes.Load()
		if v <= cur || searchPeakScratchBytes.CompareAndSwap(cur, v) {
			break
		}
	}
	for {
		cur := searchPeakLiveBytes.Load()
		if v <= cur || searchPeakLiveBytes.CompareAndSwap(cur, v) {
			break
		}
	}
}

type searchBufferMark struct {
	totalBytes int
	units      int
	tail       [utf8.UTFMax]byte
	tailLen    int
}

type searchItemSpan struct {
	sources *boundedstore.DeliveryCollector
	start   int
	end     int
	units   int
}

// chunkedSearchBuffer stores serialized search fragments in fixed 16 KiB slabs
// without capacity-doubling overshoot, without Finish() slice duplication, and
// without assembling a second envelope copy before streaming to the writer.
type chunkedSearchBuffer struct {
	slabs     [][]byte
	totalLen  int
	maxBytes  int
	maxUnits  int
	units     int
	tail      [utf8.UTFMax]byte
	tailLen   int
	extraLive int
}

func newChunkedSearchBuffer(maxBytes, maxUnits, extraLive int) *chunkedSearchBuffer {
	if maxBytes <= 0 || maxBytes > searchArenaMaxBytes {
		maxBytes = searchArenaMaxBytes
	}
	return &chunkedSearchBuffer{
		maxBytes:  maxBytes,
		maxUnits:  maxUnits,
		extraLive: extraLive,
	}
}

func (b *chunkedSearchBuffer) AllocatedBytes() int {
	return len(b.slabs) * searchSlabBytes
}

func (b *chunkedSearchBuffer) Mark() searchBufferMark {
	return searchBufferMark{
		totalBytes: b.totalLen,
		units:      b.units,
		tail:       b.tail,
		tailLen:    b.tailLen,
	}
}

func (b *chunkedSearchBuffer) Rollback(m searchBufferMark) {
	b.totalLen = m.totalBytes
	b.units = m.units
	b.tail = m.tail
	b.tailLen = m.tailLen
	keepSlabs := 0
	if b.totalLen > 0 {
		keepSlabs = (b.totalLen + searchSlabBytes - 1) / searchSlabBytes
	} else if len(b.slabs) > 0 {
		keepSlabs = 1
	}
	for i := keepSlabs; i < len(b.slabs); i++ {
		b.slabs[i] = nil
	}
	b.slabs = b.slabs[:keepSlabs]
}

func (b *chunkedSearchBuffer) SetWindowLimits(m searchBufferMark, addMaxBytes, addMaxUnits int) {
	limitBytes := searchArenaMaxBytes
	if addMaxBytes > 0 && m.totalBytes+addMaxBytes < limitBytes {
		limitBytes = m.totalBytes + addMaxBytes
	}
	b.maxBytes = limitBytes
	if addMaxUnits > 0 {
		b.maxUnits = m.units + addMaxUnits
	} else {
		b.maxUnits = 0
	}
}

func advanceUTF16UnitsBounded(p []byte, curUnits int, maxUnits int, curTail [utf8.UTFMax]byte, curTailLen int) (int, [utf8.UTFMax]byte, int, error) {
	if maxUnits <= 0 {
		// Still count units accurately even when un-capped so item unit totals remain exact!
	}
	for curTailLen > 0 && len(p) > 0 {
		var tmp [utf8.UTFMax * 2]byte
		copy(tmp[:curTailLen], curTail[:curTailLen])
		n := copy(tmp[curTailLen:], p[:min(len(p), utf8.UTFMax)])
		avail := curTailLen + n
		if !utf8.FullRune(tmp[:avail]) {
			copy(curTail[:avail], tmp[:avail])
			curTailLen = avail
			return curUnits, curTail, curTailLen, nil
		}
		r, sz := utf8.DecodeRune(tmp[:avail])
		if r > 0xFFFF {
			curUnits += 2
		} else {
			curUnits++
		}
		if maxUnits > 0 && curUnits > maxUnits {
			return curUnits, curTail, curTailLen, errSearchItemBudgetExceeded
		}
		if sz < curTailLen {
			copy(curTail[:], curTail[sz:curTailLen])
			curTailLen -= sz
		} else {
			p = p[sz-curTailLen:]
			curTailLen = 0
		}
	}
	for len(p) > 0 {
		if !utf8.FullRune(p) {
			curTailLen = copy(curTail[:], p)
			break
		}
		r, sz := utf8.DecodeRune(p)
		if r > 0xFFFF {
			curUnits += 2
		} else {
			curUnits++
		}
		if maxUnits > 0 && curUnits > maxUnits {
			return curUnits, curTail, curTailLen, errSearchItemBudgetExceeded
		}
		p = p[sz:]
	}
	return curUnits, curTail, curTailLen, nil
}

func (b *chunkedSearchBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.totalLen+len(p) > b.maxBytes {
		return 0, errSearchItemBudgetExceeded
	}
	nextUnits, nextTail, nextTailLen, err := advanceUTF16UnitsBounded(p, b.units, b.maxUnits, b.tail, b.tailLen)
	if err != nil {
		return 0, err
	}
	offset := b.totalLen
	for rem := p; len(rem) > 0; {
		slabIdx := offset / searchSlabBytes
		slabOff := offset % searchSlabBytes
		for slabIdx >= len(b.slabs) {
			if (len(b.slabs)+1)*searchSlabBytes > searchArenaMaxBytes {
				return 0, errSearchItemBudgetExceeded
			}
			b.slabs = append(b.slabs, make([]byte, searchSlabBytes))
			recordSearchScratchPeak(b.AllocatedBytes() + b.extraLive)
		}
		n := copy(b.slabs[slabIdx][slabOff:], rem)
		offset += n
		rem = rem[n:]
	}
	b.totalLen = offset
	b.units = nextUnits
	b.tail = nextTail
	b.tailLen = nextTailLen
	recordSearchScratchPeak(b.AllocatedBytes() + b.extraLive)
	return len(p), nil
}

func (b *chunkedSearchBuffer) FinishSince(m searchBufferMark) (int, error) {
	if b.tailLen > 0 {
		b.units += b.tailLen
		b.tailLen = 0
		if b.maxUnits > 0 && b.units > b.maxUnits {
			return 0, errSearchItemBudgetExceeded
		}
	}
	return b.units - m.units, nil
}

func (b *chunkedSearchBuffer) WriteRangeTo(w io.Writer, start, end int) error {
	if start >= end {
		return nil
	}
	for pos := start; pos < end; {
		slabIdx := pos / searchSlabBytes
		slabOff := pos % searchSlabBytes
		chunkEnd := min(searchSlabBytes, slabOff+(end-pos))
		if _, err := w.Write(b.slabs[slabIdx][slabOff:chunkEnd]); err != nil {
			return err
		}
		pos += chunkEnd - slabOff
	}
	return nil
}

type searchCursorPayload struct {
	Gen         string                     `json:"g"`
	Access      boundedstore.CursorAccess  `json:"a"`
	Scope       string                     `json:"sc"`
	NoRelations bool                       `json:"nr,omitempty"`
	RankSHA     string                     `json:"rh,omitempty"`
	After       *boundedstore.BrowseAnchor `json:"after,omitempty"`
	QuerySHA    string                     `json:"q"`
	ContextsSHA string                     `json:"c,omitempty"`
	Limit       int                        `json:"l"`
	NextOffset  int                        `json:"o"`
	Mode        string                     `json:"m"`
	Space       string                     `json:"s,omitempty"`
	QueryVecSHA string                     `json:"v,omitempty"`
}

// hostVisibleUnits counts 1 for BMP code points and 2 for supplementary non-BMP
// code points so any envelope bounded by MaxSearchResponseChars simultaneously
// satisfies Go rune count <= 48,000 AND JS/TS UTF-16 string.length <= 48,000.
func hostVisibleUnits(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func hashFloat32Vector(v []float32) string {
	if len(v) == 0 {
		return ""
	}
	h := sha256.New()
	var buf [4]byte
	for _, f := range v {
		binary.LittleEndian.PutUint32(buf[:], math.Float32bits(f))
		_, _ = h.Write(buf[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hashContentSource(ctx context.Context, src contract.ContentSource) (string, error) {
	r, err := src.Open(ctx)
	if err != nil {
		return "", err
	}
	defer r.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, r, make([]byte, streamjson.BufferBytes)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *StreamingAssets) signSearchCursor(ctx context.Context, p searchCursorPayload) (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	sig, err := s.Store.SignCursorPayload(ctx, searchCursorHMACDomain, raw)
	if err != nil {
		return "", err
	}
	combined := make([]byte, len(raw)+32)
	copy(combined, raw)
	copy(combined[len(raw):], sig[:])
	return "srch2:" + base64.RawURLEncoding.EncodeToString(combined), nil
}

func (s *StreamingAssets) verifySearchCursor(ctx context.Context, rawCursor string) (searchCursorPayload, error) {
	var out searchCursorPayload
	if !strings.HasPrefix(rawCursor, "srch2:") {
		return out, errors.New("检索续页游标无效")
	}
	body := strings.TrimPrefix(rawCursor, "srch2:")
	if len(body) == 0 || len(body) > 8192 {
		return out, errors.New("检索续页游标无效")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || len(decoded) <= 32 {
		return out, errors.New("检索续页游标无效")
	}
	payload, sig := decoded[:len(decoded)-32], decoded[len(decoded)-32:]
	valid, err := s.Store.VerifyCursorPayload(ctx, searchCursorHMACDomain, payload, sig)
	if err != nil {
		return out, err
	}
	if !valid {
		return out, errors.New("检索续页游标无效")
	}
	if err := json.Unmarshal(payload, &out); err != nil || out.NextOffset < 0 || out.Limit < 1 || out.Limit > 100 {
		return out, errors.New("检索续页游标无效")
	}
	switch out.Mode {
	case retrievalModeIdentity, retrievalModeLexical, retrievalModeHybrid, retrievalModeBrowse:
	default:
		return out, errors.New("检索续页游标无效")
	}
	return out, nil
}

func (s *StreamingAssets) compactStreaming(ctx context.Context, generation, id string, score float64, signals []string) (SearchResult, contract.AssetMeta, error) {
	out, m, _, err := s.compactSearchRoot(ctx, generation, id, score, signals, 241, false)
	return out, m, err
}

func (s *StreamingAssets) compactSearchRoot(ctx context.Context, generation, id string, score float64, signals []string, prefixRunes int, allowArchived bool) (SearchResult, contract.AssetMeta, string, error) {
	var out SearchResult
	m, e := s.Store.ReadAssetMetaScope(ctx, id, 0, allowArchived)
	if e != nil {
		return out, m, "", e
	}
	if prefixRunes < 241 {
		prefixRunes = 241
	}
	text, e := s.sourcePrefix(ctx, m, prefixRunes)
	if e != nil {
		return out, m, "", e
	}
	out = SearchResult{
		LifecycleState: m.LifecycleState,
		RetrievalTier:  m.RetrievalTier,
		ArchivedAt:     m.ArchivedAt,
		ArchiveOp:      m.ArchiveOp,
		ID:             id,
		Kind:           m.Kind,
		Revision:       m.Revision,
		UsableDirectly: false,
		Summary:        truncate(text, 240),
		Score:          score,
		Signals:        signals,
	}
	v, e := s.Store.CurrentOrganizationScope(ctx, generation, id, allowArchived)
	if e == nil {
		r, e := s.Store.RecordHeader(ctx, v)
		if e != nil {
			return out, m, "", e
		}
		if strings.TrimSpace(r.Analysis.Summary) != "" {
			out.Summary = r.Analysis.Summary
		}
		out.Contexts = semantics.ContextValues(r.Analysis.Contexts)
	} else if !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, boundedstore.ErrNotFound) {
		return out, m, "", e
	}
	return out, m, text, nil
}

type hitQualifierState struct {
	clarifications           []contract.Clarification
	hasUnshownClarifications bool
	hasExternalQualifies     bool
	directContent            string
	directBasis              string
	canDirect                bool
}

// A direct hit uses the same confirmed version, note set and interval as read.
func (s *StreamingAssets) inspectHitQualifiersAndBasis(ctx context.Context, m contract.AssetMeta, content string, pageRank, liveArenaBytes int) (hitQualifierState, error) {
	var state hitQualifierState
	if m.LifecycleState != contract.LifecycleActive {
		return state, nil
	}
	count := utf8.RuneCountInString(content)
	eligible := m.ContentBytes > 0 && int64(len(content)) == m.ContentBytes && m.ContentBytes <= maxDirectDeliveryBytes && count <= maxDirectDeliveryRunes && pageRank < maxDirectDeliveryRank
	notes, digest, hidden, err := s.inlineNotes(ctx, m, nil, maxInlineClarificationUnits)
	if err != nil {
		return state, err
	}
	state.clarifications, state.hasUnshownClarifications = notes, hidden
	for _, n := range notes {
		if n.SourceID != m.ID {
			state.hasExternalQualifies = true
		}
	}
	if eligible && !hidden && !state.hasExternalQualifies {
		state.directBasis, err = s.issuedBasis(ctx, m, digest, 0, int64(count))
		state.canDirect = state.directBasis != ""
		state.directContent = content
	}
	recordSearchScratchPeak(liveArenaBytes + len(content) + len(notes)*192)
	return state, err
}

func (s *StreamingAssets) appendSearchRecordBounded(ctx context.Context, arena *chunkedSearchBuffer, mark searchBufferMark, r SearchResult, meta *contract.AssetMeta, generation, id string, edges []boundedstore.Edge, includeContexts bool, maxUnits int) (int, bool, error) {
	if maxUnits <= 0 {
		return 0, false, nil
	}
	arena.Rollback(mark)
	arena.SetWindowLimits(mark, searchArenaMaxBytes, maxUnits)
	var err error
	if !includeContexts {
		r.Contexts = nil
		if len(r.Relations) == 0 {
			err = writeJSON(arena, r)
		} else {
			err = s.writeProjected(ctx, arena, r, map[string]func(io.Writer) error{
				"relations": func(w io.Writer) error {
					if len(r.Relations) == 0 {
						_, e := io.WriteString(w, "[]")
						return e
					}
					if _, e := io.WriteString(w, "["); e != nil {
						return e
					}
					for i, relation := range r.Relations {
						if i > 0 {
							if _, e := io.WriteString(w, ","); e != nil {
								return e
							}
						}
						if e := s.writeRelation(ctx, w, relation, edges[i]); e != nil {
							return e
						}
					}
					_, e := io.WriteString(w, "]")
					return e
				},
			})
		}
	} else {
		err = s.writeSearchRecordWithMeta(ctx, arena, r, meta, generation, id, edges)
	}
	if err != nil {
		arena.Rollback(mark)
		if errors.Is(err, errSearchItemBudgetExceeded) {
			return 0, false, nil
		}
		return 0, false, err
	}
	units, fErr := arena.FinishSince(mark)
	if fErr != nil {
		arena.Rollback(mark)
		if errors.Is(fErr, errSearchItemBudgetExceeded) {
			return 0, false, nil
		}
		return 0, false, fErr
	}
	return units, true, nil
}

func (s *StreamingAssets) appendMinimalLocatorBounded(ctx context.Context, arena *chunkedSearchBuffer, mark searchBufferMark, base SearchResult, meta *contract.AssetMeta, generation string) (int, error) {
	card := base
	card.UsableDirectly = false
	card.Content = ""
	card.Basis = ""
	card.Relations = nil
	card.Evidence = nil
	card.Summary = truncate(card.Summary, 180)

	// Step 1: Try without Relations/Evidence, keeping Contexts & Clarifications within <= 4,096 units.
	if units, fits, err := s.appendSearchRecordBounded(ctx, arena, mark, card, meta, generation, card.ID, nil, true, maxMinimalLocatorChars); err != nil {
		return 0, err
	} else if fits {
		return units, nil
	}
	// Step 2: Drop optional Contexts while keeping bounded Clarifications within <= 4,096 units.
	if units, fits, err := s.appendSearchRecordBounded(ctx, arena, mark, card, meta, generation, card.ID, nil, false, maxMinimalLocatorChars); err != nil {
		return 0, err
	} else if fits {
		return units, nil
	}
	// Step 3: Truncate inline Clarifications preview and mark has_unshown_clarifications=true.
	hadClarifications := len(card.Clarifications) > 0 || card.HasUnshownClarifications
	if len(card.Clarifications) > 0 {
		keepCount := min(2, len(card.Clarifications))
		trimmed := make([]contract.Clarification, keepCount)
		for i := 0; i < keepCount; i++ {
			trimmed[i] = contract.Clarification{
				SourceID:       card.Clarifications[i].SourceID,
				SourceRevision: card.Clarifications[i].SourceRevision,
				Covered:        card.Clarifications[i].Covered,
			}
		}
		card.Clarifications = trimmed
		card.HasUnshownClarifications = true
	}
	if units, fits, err := s.appendSearchRecordBounded(ctx, arena, mark, card, meta, generation, card.ID, nil, false, maxMinimalLocatorChars); err != nil {
		return 0, err
	} else if fits {
		return units, nil
	}
	card.Clarifications = nil
	if hadClarifications {
		card.HasUnshownClarifications = true
	}
	card.Summary = truncate(card.Summary, 80)
	arena.Rollback(mark)
	arena.SetWindowLimits(mark, 16*1024, maxMinimalLocatorChars)
	if err := writeJSON(arena, card); err != nil {
		arena.Rollback(mark)
		return 0, err
	}
	return arena.FinishSince(mark)
}

type candidateHitSpec struct {
	rankEdges     []boundedstore.Edge
	id            string
	score         float64
	signals       []string
	relationEdges []boundedstore.Edge
	relations     []contract.RelationEvidence
}

func (s *StreamingAssets) searchTool(ctx context.Context, args streamjson.Node) (*contract.StreamResult, error) {
	query, present, e := args.Field("query")
	if e != nil || !present || query.Kind != '"' {
		return nil, errors.New("缺少有效的检索文本")
	}
	scope, e := optionalString(args, "scope", 32)
	if e != nil {
		return nil, e
	}
	if scope == "" {
		scope = contract.LifecycleActive
	}
	if scope != contract.LifecycleActive && scope != contract.LifecycleArchived && scope != "all" {
		return nil, errors.New("检索范围无效")
	}
	noRelations := false
	if n, ok, err := args.Field("disable_relation_expansion"); err != nil {
		return nil, err
	} else if ok && n.Kind != 'n' {
		if err = n.DecodeSmall(&noRelations, 32); err != nil {
			return nil, err
		}
	}
	trimmed, e := query.Trimmed(ctx)
	if e != nil {
		return nil, e
	}
	_, browse := smallSource(ctx, trimmed, 0)
	hasContexts := false
	limit, e := integerField(args, "limit")
	if e != nil {
		return nil, e
	}
	if limit < 0 || limit > 100 {
		return nil, errors.New("检索数量必须介于一和一百之间")
	}
	if limit == 0 {
		limit = 10
	}
	var contextsSHA string
	if n, ok, e := args.Field("contexts"); e != nil {
		return nil, e
	} else if ok && n.Kind != 'n' {
		if n.Kind != '[' {
			return nil, errors.New("检索语境必须为数组")
		}
		hasContexts = n.Count > 0
		ctx, e = boundedstore.WithContextFilter(ctx, n)
		if e != nil {
			return nil, e
		}
		ch := sha256.New()
		if err := n.Canonical(ctx, ch); err != nil {
			return nil, err
		}
		contextsSHA = hex.EncodeToString(ch.Sum(nil))
	}
	if browse && scope != contract.LifecycleArchived && !hasContexts {
		return nil, errors.New("无查询词时需要归档范围或检索语境")
	}
	var rawCursor string
	if cNode, ok, e := args.Field("cursor"); e != nil {
		return nil, e
	} else if ok && cNode.Kind != 'n' {
		if cNode.Kind != '"' {
			return nil, errors.New("cursor 必须为字符串")
		}
		rawCursor, e = cNode.String(8192)
		if e != nil {
			return nil, errors.New("检索续页游标无效")
		}
		rawCursor = strings.TrimSpace(rawCursor)
	}

	querySHA, e := hashContentSource(ctx, query)
	if e != nil {
		return nil, e
	}
	var parsedCursor searchCursorPayload
	hasCursor := rawCursor != ""
	if hasCursor {
		parsedCursor, e = s.verifySearchCursor(ctx, rawCursor)
		if e != nil {
			return nil, e
		}
		if parsedCursor.QuerySHA != querySHA || parsedCursor.ContextsSHA != contextsSHA || parsedCursor.Limit != limit || parsedCursor.Scope != scope || parsedCursor.NoRelations != noRelations || (parsedCursor.Mode == retrievalModeBrowse) != browse {
			return nil, errors.New("检索续页参数与原查询不一致")
		}
	}

	identity, complete := smallSource(ctx, query, 256)
	if !complete {
		identity = ""
	}
	identity = strings.TrimSpace(identity)

	var vector []float32
	vectorDegraded := false
	vectorSpaceID := ""
	queryVecSHA := ""
	hasVector := false
	isExactIdentity := false
	if identity != "" {
		if m, err := s.Store.ReadAssetMetaScope(ctx, identity, 0, scope != contract.LifecycleActive); err == nil && (scope == "all" || scope == m.LifecycleState) {
			gen, _, er := s.Store.Generation(ctx)
			if er != nil && !errors.Is(er, sql.ErrNoRows) {
				return nil, er
			}
			isExactIdentity, er = s.Store.MatchesEffectiveContextsScope(ctx, gen, identity, nil, scope != contract.LifecycleActive)
			if er != nil {
				return nil, er
			}
		}
	}
	// 在进入交付快照前完成查询向量，不能把模型等待拖入事务。
	if !browse && !isExactIdentity && s.Embedder != nil {
		_, activeSpace, gErr := s.Store.Generation(ctx)
		if gErr != nil && !errors.Is(gErr, sql.ErrNoRows) {
			return nil, gErr
		}
		if gErr == nil && !embedding.CompatibleSpace(activeSpace, s.Embedder.Space().ID) {
			vectorDegraded = true
		} else {
			hasVector, e = s.Store.HasVectors(ctx)
			if e != nil {
				return nil, e
			}
			if hasVector {
				vec, err := s.embedQuerySource(ctx, query)
				if err != nil {
					vectorDegraded = true
				} else if len(vec) > 0 {
					vector = vec
					vectorSpaceID = s.Embedder.Space().ID
					queryVecSHA = hashFloat32Vector(vec)
				}
			}
		}
	}
	return s.buildRetrieval(ctx, func(pageCtx context.Context, w io.Writer) (failure error) {
		// 候选与排名指纹仅供筛选和续页。交付范围随结果卡片一起裁剪。
		ctx := boundedstore.WithDeliveryCollector(pageCtx, nil)
		cursorStamp, e := s.Store.SearchCursorStamp(ctx)
		if e != nil {
			return e
		}
		generation := cursorStamp.Generation
		candidateLimit := max(20, limit*4)
		access, e := s.Store.CursorAccess(ctx)
		if e != nil {
			return e
		}
		if hasCursor && parsedCursor.Access != access {
			return contract.ErrSearchSnapshotChanged
		}
		var lexical []boundedstore.Ranked
		if !browse {
			lexical, e = s.Store.LexicalSourceScope(ctx, query, identity, nil, scope, candidateLimit)
			if e != nil {
				return e
			}
		}
		var anchors []boundedstore.BrowseAnchor
		moreBrowse := false

		var ordered []candidateHitSpec
		actualMode := retrievalModeLexical
		actualSpace := ""
		actualVecSHA := ""

		if browse {
			anchors, e = s.Store.BrowseAssets(ctx, generation, scope, parsedCursor.After, limit+1)
			if e != nil {
				return e
			}
			moreBrowse = len(anchors) > limit
			if moreBrowse {
				anchors = anchors[:limit]
			}
			for _, a := range anchors {
				ordered = append(ordered, candidateHitSpec{id: a.ID, signals: []string{"browse"}})
			}
			actualMode = retrievalModeBrowse
		} else if len(lexical) > 0 && lexical[0].ID == identity && contains(lexical[0].Signals, "identity") {
			actualMode = retrievalModeIdentity
			ordered = []candidateHitSpec{{
				id:      lexical[0].ID,
				score:   lexical[0].Score,
				signals: lexical[0].Signals,
			}}
		} else {
			names, nErr := s.Store.NameSourceScope(ctx, generation, query, scope, candidateLimit)
			if nErr != nil {
				return nErr
			}
			if len(vector) > 0 {
				actualMode = retrievalModeHybrid
				actualSpace = vectorSpaceID
				actualVecSHA = queryVecSHA
			} else {
				actualMode = retrievalModeLexical
			}
			type fused struct {
				score   float64
				signals map[string]struct{}
			}
			items := map[string]*fused{}
			add := func(id, signal string, rank int) {
				v := items[id]
				if v == nil {
					v = &fused{signals: map[string]struct{}{}}
					items[id] = v
				}
				v.score += 1 / float64(60+rank)
				v.signals[signal] = struct{}{}
			}
			var jointFirst string
			for rank, h := range lexical {
				add(h.ID, "lexical", rank+1)

			}
			if len(vector) > 0 {
				_, space, e := s.Store.Generation(ctx)
				if e != nil {
					return e
				}
				actualSpace = space
				hits, _, e := s.Store.VectorSearchScope(ctx, generation, space, vector, nil, scope, candidateLimit)
				if e != nil {
					return e
				}
				if len(lexical) > 0 && len(hits) > 0 && lexical[0].ID == hits[0].ID {
					jointFirst = hits[0].ID
				}
				for rank, h := range hits {
					add(h.ID, "semantic", rank+1)

				}
			}
			for rank, h := range names {
				if items[h.ID] == nil {
					add(h.ID, "object", rank+1)

				}
			}
			ids := make([]string, 0, len(items))
			metaByID := map[string]contract.AssetMeta{}
			var unique string
			var checked bool
			for id, v := range items {
				m, err := s.Store.ReadAssetMetaScope(ctx, id, 0, scope != contract.LifecycleActive)
				if err != nil {
					return err
				}
				metaByID[id] = m
				if m.RetrievalTier == contract.TierQuiet && id != jointFirst {
					topic, e := s.Store.MatchesDeclaredTopic(ctx, generation, id, scope != contract.LifecycleActive)
					if e != nil {
						return e
					}
					if !topic && len(lexical) > 0 && !checked {
						unique, e = s.Store.UniqueLexicalMatch(ctx, generation, scope)
						if e != nil {
							return e
						}
						checked = true
					}
					if !topic && id != unique {
						v.score *= 0.35
					}
				}
				ids = append(ids, id)
			}
			less := func(a, b string) bool {
				if items[a].score == items[b].score {
					ap, bp := fusedSignalPriority(items[a].signals), fusedSignalPriority(items[b].signals)
					if ap != bp {
						return ap > bp
					}
					return a < b
				}
				return items[a].score > items[b].score
			}
			sort.Slice(ids, func(i, j int) bool { return less(ids[i], ids[j]) })
			direct := map[string]bool{}
			for _, id := range ids[:min(limit, len(ids))] {
				direct[id] = true
			}
			var seeds []string
			if !noRelations && scope != contract.LifecycleArchived {
				for _, id := range ids {
					if metaByID[id].LifecycleState == contract.LifecycleActive {
						seeds = append(seeds, id)
						if len(seeds) == 4 {
							break
						}
					}
				}
			}
			seedScores := map[string]float64{}
			for _, id := range seeds {
				seedScores[id] = items[id].score
			}
			related, e := s.searchNeighbors(ctx, generation, seeds, candidateLimit, hasContexts)
			if e != nil {
				return e
			}
			entrances := map[string]boundedstore.Edge{}
			signalsByEdge := map[string]boundedstore.Edge{}
			scorer, e := s.Store.SourceScorer(ctx, query, nil)
			if e != nil {
				return e
			}
			relWeights := newRelationWeightCache(ctx, s, generation, scorer)
			for _, edge := range related {
				if edge.Grounded != nil && direct[edge.SourceID] && direct[edge.TargetID] {
					continue
				}
				for _, pair := range [][2]string{{edge.SourceID, edge.TargetID}, {edge.TargetID, edge.SourceID}} {
					score, ok := seedScores[pair[0]]
					if !ok {
						continue
					}
					contribution := score * .3 * edge.Confidence
					if edge.Grounded != nil {
						weight, e := relWeights.weight(edge, pair[0])
						if e != nil {
							relWeights.close()
							return e
						}
						contribution = score * weight
					}
					neighbor := pair[1]
					m, known := metaByID[neighbor]
					if !known {
						var err error
						m, err = s.Store.ReadAssetMeta(ctx, neighbor, 0)
						if err != nil {
							return err
						}
						metaByID[neighbor] = m
					}
					if m.RetrievalTier == contract.TierQuiet {
						contribution *= 0.35
					}
					v := items[neighbor]
					if v != nil {
						if edge.Grounded != nil {
							if contribution > v.score {
								v.score = contribution
								v.signals["relation"] = struct{}{}
								entrances[neighbor] = edge
							}
							continue
						}
						if _, ok := v.signals["relation"]; ok && len(v.signals) == 1 {
							if contribution > v.score {
								v.score = contribution
								entrances[neighbor] = edge
							}
						}
						continue
					}
					items[neighbor] = &fused{contribution, map[string]struct{}{"relation": {}}}
					entrances[neighbor] = edge
					if edge.Grounded == nil && len(seeds) > 0 && pair[0] == seeds[0] {
						if _, exists := signalsByEdge[pair[0]]; !exists {
							signalsByEdge[pair[0]] = edge
						}
						items[pair[0]].signals["relation"] = struct{}{}
					}
				}
			}
			relWeights.close()
			ids = ids[:0]
			for id := range items {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return less(ids[i], ids[j]) })
			if len(ids) >= 2 {
				if edge, ok := directRelation(ids[0], ids[1], related); ok {
					for _, id := range ids[:2] {
						items[id].signals["relation"] = struct{}{}
						signalsByEdge[id] = edge
					}
				}
			}
			ids = ids[:min(limit, len(ids))]
			selected := map[string]bool{}
			for _, id := range ids {
				if edge, ok := entrances[id]; ok && edge.Grounded != nil {
					selected[edge.Grounded.ID] = true
				}
			}
			ordered = make([]candidateHitSpec, 0, len(ids))
			for _, id := range ids {
				v := items[id]
				signals := make([]string, 0, len(v.signals))
				for signal := range v.signals {
					signals = append(signals, signal)
				}
				sort.Strings(signals)
				var relationEdges []boundedstore.Edge
				var rankEdges []boundedstore.Edge
				if edge, ok := entrances[id]; ok {
					rankEdges = append(rankEdges, edge)
				}
				if edge, ok := signalsByEdge[id]; ok {
					rankEdges = append(rankEdges, edge)
				}
				var relations []contract.RelationEvidence
				for _, edge := range related {
					if edge.Grounded == nil || edge.SourceID == edge.TargetID || (edge.SourceID != id && edge.TargetID != id) || direct[edge.SourceID] && direct[edge.TargetID] || !selected[edge.Grounded.ID] {
						continue
					}
					relation, e := s.streamingRelationEvidence(ctx, generation, edge)
					if e != nil {
						return e
					}
					relations = append(relations, *relation)
					relationEdges = append(relationEdges, edge)
					if !contains(signals, "relation") {
						signals = append(signals, "relation")
						sort.Strings(signals)
					}
					if len(relations) == 2 {
						break
					}
				}
				ordered = append(ordered, candidateHitSpec{
					id:            id,
					score:         v.score,
					signals:       signals,
					relationEdges: relationEdges,
					rankEdges:     rankEdges,
					relations:     relations,
				})
			}
		}

		startOffset := 0
		var rankSHA string
		if hasCursor && !browse {
			rankSHA, e = s.searchRankDigest(ctx, generation, scope, ordered)
			if e != nil {
				return e
			}
			if parsedCursor.Gen != cursorStamp.Generation || parsedCursor.RankSHA != rankSHA ||
				parsedCursor.Mode != actualMode ||
				parsedCursor.Space != actualSpace ||
				parsedCursor.QueryVecSHA != actualVecSHA {
				return contract.ErrSearchSnapshotChanged
			}
			if parsedCursor.NextOffset >= len(ordered) {
				return errors.New("检索续页偏移超出结果范围")
			}
			startOffset = parsedCursor.NextOffset
		}

		// Single whole-page chunked arena holds all retained
		// result items in place (<=208 KiB total across 16 KiB slabs), then streams
		// directly to `w` with zero intermediate envelope duplication.
		pageArena := newChunkedSearchBuffer(searchArenaMaxBytes, 0, 0)
		softResultsCap := MaxSearchResponseChars - searchTailReserveChars
		if softResultsCap < maxMinimalLocatorChars+256 {
			softResultsCap = maxMinimalLocatorChars + 256
		}

		spans := make([]searchItemSpan, 0, min(limit, 16))
		var spanPrevMarks []searchBufferMark
		var firstCompactFallback SearchResult
		var firstCompactMeta contract.AssetMeta
		var firstCompactEdges []boundedstore.Edge
		hasFirstFallback := false
		usedResultUnits := 0
		incomplete := false
		nextOffset := len(ordered)

		for idx := startOffset; idx < len(ordered); idx++ {
			spec := ordered[idx]
			ctx, trial := boundedstore.DeliveryItem(pageCtx)
			defer func() { failure = errors.Join(failure, trial.Close()) }()
			baseRes, m, prefix514, err := s.compactSearchRoot(ctx, generation, spec.id, spec.score, spec.signals, 514, scope != contract.LifecycleActive)
			if err != nil {
				if errors.Is(err, boundedstore.ErrNotFound) {
					continue
				}
				return err
			}
			if m.LifecycleState == contract.LifecycleActive && !browse && actualMode != retrievalModeIdentity {
				if err := s.completeSearchEvidenceWithPrefix(ctx, generation, m, prefix514, query, &baseRes); err != nil {
					return err
				}
			}
			baseRes.Relations = spec.relations
			for _, edges := range [][]boundedstore.Edge{spec.rankEdges, spec.relationEdges} {
				for _, edge := range edges {
					peer := edge.TargetID
					if peer == m.ID {
						peer = edge.SourceID
					}
					if peer != m.ID {
						if _, err := s.Store.ReadAssetMeta(ctx, peer, 0); err != nil {
							return err
						}
						if hasContexts {
							if ok, err := s.Store.MatchesEffectiveContexts(ctx, generation, peer, nil); err != nil {
								return err
							} else if !ok {
								return boundedstore.ErrSnapshotInterrupted
							}
						}
						if edge.OwnerID == peer && generation != "" {
							if _, err := s.Store.CurrentOrganization(ctx, generation, peer); err != nil && !errors.Is(err, boundedstore.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
								return err
							}
						}
					}
				}
			}

			pageRank := len(spans)
			qState, err := s.inspectHitQualifiersAndBasis(ctx, m, prefix514, pageRank, pageArena.AllocatedBytes())
			if err != nil {
				return err
			}
			if len(qState.clarifications) > 0 {
				baseRes.Clarifications = qState.clarifications
			}
			if qState.hasUnshownClarifications {
				baseRes.HasUnshownClarifications = true
			}

			compactRes := baseRes
			compactRes.UsableDirectly = false
			compactRes.Content = ""
			compactRes.Basis = ""

			pageArena.extraLive = len(qState.clarifications) * 160
			commaUnits := 0
			if len(spans) > 0 {
				commaUnits = 1
			}
			remainingUnits := softResultsCap - usedResultUnits - commaUnits
			itemMark := pageArena.Mark()

			// 1. Attempt single-round direct delivery in place if 4-gate check passed (per-page top 8).
			if qState.canDirect && remainingUnits > 0 {
				directRes := baseRes
				directRes.UsableDirectly = true
				directRes.Content = qState.directContent
				directRes.Clarifications = append([]contract.Clarification(nil), baseRes.Clarifications...)
				for i, c := range directRes.Clarifications {
					directRes.Clarifications[i].Covered = c.SourceID == m.ID && c.Evidence != nil && c.Evidence.StartRune >= 0 && c.Evidence.EndRune <= utf8.RuneCountInString(directRes.Content)
				}
				directRes.Basis = qState.directBasis
				dUnits, fits, sErr := s.appendSearchRecordBounded(ctx, pageArena, itemMark, directRes, &m, generation, spec.id, spec.relationEdges, true, remainingUnits)
				if sErr != nil {
					return sErr
				}
				if fits {
					if len(spans) == 0 {
						firstCompactFallback = compactRes
						firstCompactMeta = m
						firstCompactEdges = spec.relationEdges
						hasFirstFallback = true
					}
					spans = append(spans, searchItemSpan{sources: trial, start: itemMark.totalBytes, end: pageArena.totalLen, units: dUnits})
					spanPrevMarks = append(spanPrevMarks, itemMark)
					usedResultUnits += commaUnits + dUnits
					pageArena.extraLive = 0
					continue
				}
			}

			// 2. Attempt full compact locator in place (usable_directly: false, no content, no basis).
			if remainingUnits > 0 {
				cUnits, fits, sErr := s.appendSearchRecordBounded(ctx, pageArena, itemMark, compactRes, &m, generation, spec.id, spec.relationEdges, true, remainingUnits)
				if sErr != nil {
					return sErr
				}
				if fits {
					if len(spans) == 0 {
						firstCompactFallback = compactRes
						firstCompactMeta = m
						firstCompactEdges = spec.relationEdges
						hasFirstFallback = true
					}
					spans = append(spans, searchItemSpan{sources: trial, start: itemMark.totalBytes, end: pageArena.totalLen, units: cUnits})
					spanPrevMarks = append(spanPrevMarks, itemMark)
					usedResultUnits += commaUnits + cUnits
					pageArena.extraLive = 0
					continue
				}
			}

			// 3. Budget exhausted: if first item on page, emit bounded <=4,096 minimal locator card in place and advance cursor!
			if len(spans) == 0 {
				mUnits, mErr := s.appendMinimalLocatorBounded(ctx, pageArena, itemMark, compactRes, &m, generation)
				if mErr != nil {
					return mErr
				}
				firstCompactFallback = compactRes
				firstCompactMeta = m
				firstCompactEdges = spec.relationEdges
				hasFirstFallback = true
				spans = append(spans, searchItemSpan{sources: trial, start: itemMark.totalBytes, end: pageArena.totalLen, units: mUnits})
				spanPrevMarks = append(spanPrevMarks, itemMark)
				usedResultUnits += mUnits
				pageArena.extraLive = 0
				if idx+1 < len(ordered) {
					incomplete = true
					nextOffset = idx + 1
				}
				break
			}

			pageArena.Rollback(itemMark)
			pageArena.extraLive = 0
			incomplete = true
			nextOffset = idx
			break
		}

		buildTail := func(itemCount int, isIncomplete bool, cursorNext int) ([]byte, error) {
			var tail bytes.Buffer
			tail.Grow(512)
			tail.WriteString(`],"vector_degraded":`)
			if vectorDegraded {
				tail.WriteString("true")
			} else {
				tail.WriteString("false")
			}
			tail.WriteString(`,"returned_count":`)
			_ = writeJSON(&tail, itemCount)
			if isIncomplete {
				var after *boundedstore.BrowseAnchor
				if browse {
					if cursorNext < 1 || cursorNext > len(anchors) {
						return nil, errors.New("无效的浏览进度")
					}
					after = &anchors[cursorNext-1]
				} else if rankSHA == "" {
					var err error
					rankSHA, err = s.searchRankDigest(ctx, generation, scope, ordered)
					if err != nil {
						return nil, err
					}
				}
				tok, cErr := s.signSearchCursor(ctx, searchCursorPayload{
					Gen: cursorStamp.Generation, RankSHA: rankSHA, After: after, Scope: scope, NoRelations: noRelations, Access: access,
					QuerySHA:    querySHA,
					ContextsSHA: contextsSHA,
					Limit:       limit,
					NextOffset:  cursorNext,
					Mode:        actualMode,
					Space:       actualSpace,
					QueryVecSHA: actualVecSHA,
				})
				if cErr != nil {
					return nil, cErr
				}
				tail.WriteString(`,"incomplete":true,"next_cursor":`)
				_ = writeJSON(&tail, tok)
			}
			return tail.Bytes(), nil
		}

		if browse && moreBrowse && !incomplete {
			incomplete = true
			nextOffset = len(ordered)
		}
		tailBytes, err := buildTail(len(spans), incomplete, nextOffset)
		if err != nil {
			return err
		}
		const envelopePrefix = `{"results":[`
		for len(spans) > 1 {
			totalEnvelopeUnits := len(envelopePrefix) + usedResultUnits + hostVisibleUnits(string(tailBytes)) + 1
			if totalEnvelopeUnits <= MaxSearchResponseChars && pageArena.AllocatedBytes()+cap(tailBytes) <= searchPageHardCeilingBytes {
				break
			}
			lastIdx := len(spans) - 1
			usedResultUnits -= (1 + spans[lastIdx].units)
			pageArena.Rollback(spanPrevMarks[lastIdx])
			spans = spans[:lastIdx]
			spanPrevMarks = spanPrevMarks[:lastIdx]
			incomplete = true
			nextOffset = startOffset + len(spans)
			tailBytes, err = buildTail(len(spans), incomplete, nextOffset)
			if err != nil {
				return err
			}
		}
		// Final exact whole-envelope check for single-item pages (`len(spans) == 1`) too!
		if len(spans) == 1 && hasFirstFallback {
			totalEnvelopeUnits := len(envelopePrefix) + usedResultUnits + hostVisibleUnits(string(tailBytes)) + 1
			if totalEnvelopeUnits > MaxSearchResponseChars || pageArena.AllocatedBytes()+cap(tailBytes) > searchPageHardCeilingBytes {
				exactItemCap := MaxSearchResponseChars - len(envelopePrefix) - hostVisibleUnits(string(tailBytes)) - 1
				firstMark := spanPrevMarks[0]
				cUnits, fits, sErr := s.appendSearchRecordBounded(ctx, pageArena, firstMark, firstCompactFallback, &firstCompactMeta, generation, firstCompactFallback.ID, firstCompactEdges, true, exactItemCap)
				if sErr != nil {
					return sErr
				}
				if fits && pageArena.AllocatedBytes()+cap(tailBytes) <= searchPageHardCeilingBytes {
					spans[0] = searchItemSpan{sources: spans[0].sources, start: firstMark.totalBytes, end: pageArena.totalLen, units: cUnits}
					usedResultUnits = cUnits
				} else {
					mUnits, mErr := s.appendMinimalLocatorBounded(ctx, pageArena, firstMark, firstCompactFallback, &firstCompactMeta, generation)
					if mErr != nil {
						return mErr
					}
					spans[0] = searchItemSpan{sources: spans[0].sources, start: firstMark.totalBytes, end: pageArena.totalLen, units: mUnits}
					usedResultUnits = mUnits
				}
			}
		}
		recordSearchScratchPeak(pageArena.AllocatedBytes() + cap(tailBytes))

		if _, err := io.WriteString(w, envelopePrefix); err != nil {
			return err
		}
		for i, sp := range spans {
			if err := sp.sources.Accept(); err != nil {
				return err
			}
			if i > 0 {
				if _, err := w.Write([]byte{','}); err != nil {
					return err
				}
			}
			if err := pageArena.WriteRangeTo(w, sp.start, sp.end); err != nil {
				return err
			}
		}
		if _, err := w.Write(tailBytes); err != nil {
			return err
		}
		_, err = io.WriteString(w, "}")
		return err
	})
}

func (s *StreamingAssets) currentBudget(ctx context.Context) *resourcebudget.Budget {
	return resourcebudget.FromContext(ctx, s.Budget)
}

func (s *StreamingAssets) navigateTool(ctx context.Context, args streamjson.Node) (*contract.StreamResult, error) {
	var input struct {
		Start []string `json:"start_ids"`
		Types []string `json:"relation_types"`
		Depth int      `json:"depth"`
		Limit int      `json:"limit"`
	}
	if e := args.DecodeSmall(&input, 64*1024); e != nil {
		return nil, e
	}
	if len(input.Start) == 0 {
		return nil, errors.New("关系导航至少需要一个起点")
	}
	return s.buildRetrieval(ctx, func(ctx context.Context, w io.Writer) error {
		generation, _, e := s.Store.Generation(ctx)
		if errors.Is(e, sql.ErrNoRows) {
			generation = ""
		} else if e != nil {
			return e
		}
		page, e := s.Store.NavigatePage(ctx, generation, input.Start, input.Types, input.Depth, input.Limit)
		if e != nil {
			return e
		}
		result := contract.NavigationResult{Continuation: page.Continuation, Incomplete: page.Incomplete, Nodes: []NavigationNode{}, Edges: []contract.NavigationEdge{}}
		ids := map[string]bool{}
		for _, id := range input.Start {
			if strings.HasPrefix(id, "nav3:") {
				continue
			}
			ids[id] = true
		}
		for _, edge := range page.Edges {
			relation, e := s.streamingRelationEvidence(ctx, generation, edge)
			if e != nil {
				return e
			}
			result.Edges = append(result.Edges, contract.NavigationEdge{Grounded: relation, SourceID: edge.SourceID, TargetID: edge.TargetID, Type: edge.Type, Confidence: edge.Confidence, Evidence: edge.Evidence, Depth: edge.Depth})
			ids[edge.SourceID] = true
			ids[edge.TargetID] = true
		}
		for id := range ids {
			r, m, e := s.compactStreaming(ctx, generation, id, 0, nil)
			if errors.Is(e, boundedstore.ErrNotFound) {
				continue
			}
			if e != nil {
				return e
			}
			n := NavigationNode{ID: id, Kind: m.Kind, Summary: r.Summary, Contexts: r.Contexts, UpdatedAt: m.UpdatedAt}
			if generation != "" {
				if v, e := s.Store.CurrentOrganization(ctx, generation, id); e == nil {
					record, e := s.Store.RecordHeader(ctx, v)
					if e != nil {
						return e
					}
					n.Cues = record.Analysis.Cues
				}
			}
			result.Nodes = append(result.Nodes, n)
		}
		sort.Slice(result.Nodes, func(i, j int) bool { return result.Nodes[i].ID < result.Nodes[j].ID })
		return s.writeNavigationResult(ctx, w, generation, result, page.Edges)
	})
}
