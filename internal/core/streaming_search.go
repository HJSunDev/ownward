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
	searchCursorHMACDomain      = "srch-v1"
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
	start int
	end   int
	units int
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
	Gen          string `json:"g"`
	AssetEpoch   uint64 `json:"ae"`
	DerivedEpoch uint64 `json:"de"`
	DelEpoch     uint64 `json:"xe"`
	QuerySHA     string `json:"q"`
	ContextsSHA  string `json:"c,omitempty"`
	Limit        int    `json:"l"`
	NextOffset   int    `json:"o"`
	Mode         string `json:"m"`
	Space        string `json:"s,omitempty"`
	QueryVecSHA  string `json:"v,omitempty"`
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
	return "srch1:" + base64.RawURLEncoding.EncodeToString(combined), nil
}

func (s *StreamingAssets) verifySearchCursor(ctx context.Context, rawCursor string) (searchCursorPayload, error) {
	var out searchCursorPayload
	if !strings.HasPrefix(rawCursor, "srch1:") {
		return out, errors.New("检索续页游标无效")
	}
	body := strings.TrimPrefix(rawCursor, "srch1:")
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
	case retrievalModeIdentity, retrievalModeLexical, retrievalModeHybrid:
	default:
		return out, errors.New("检索续页游标无效")
	}
	return out, nil
}

func (s *StreamingAssets) compactStreaming(ctx context.Context, generation, id string, score float64, signals []string) (SearchResult, contract.AssetMeta, error) {
	out, m, _, err := s.compactStreamingWithPrefix(ctx, generation, id, score, signals, 241)
	return out, m, err
}

func (s *StreamingAssets) compactStreamingWithPrefix(ctx context.Context, generation, id string, score float64, signals []string, prefixRunes int) (SearchResult, contract.AssetMeta, string, error) {
	var out SearchResult
	m, e := s.Store.ReadAssetMeta(ctx, id, 0)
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
		ID:             id,
		Kind:           m.Kind,
		Revision:       m.Revision,
		UsableDirectly: false,
		Summary:        truncate(text, 240),
		Score:          score,
		Signals:        signals,
	}
	v, e := s.Store.CurrentOrganization(ctx, generation, id)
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

// inspectHitQualifiersAndBasis streams qualifiers on m without unbounded in-memory
// buffers (recording every qualifier's source_epoch via ReadAssetMeta, capping
// inline clarifications preview at <=16 KiB, and computing the exact byte-identical
// basis shared with ownward_read when pageRank < 8 and no external qualifiers exist).
func (s *StreamingAssets) inspectHitQualifiersAndBasis(ctx context.Context, m contract.AssetMeta, pageRank int, liveArenaBytes int) (hitQualifierState, error) {
	var st hitQualifierState
	infoHash := sha256.New()
	var infoRunes int64
	eligibleDirect := pageRank < maxDirectDeliveryRank && m.ContentBytes <= maxDirectDeliveryBytes
	if eligibleDirect {
		var err error
		infoRunes, err = s.writeInformation(ctx, infoHash, m)
		if err != nil {
			return st, err
		}
		if infoRunes > maxDirectDeliveryRunes {
			eligibleDirect = false
		}
	}

	var notes *streamjson.SortedStrings
	defer func() {
		if notes != nil {
			_ = notes.Close()
		}
	}()

	clarBuf := newChunkedSearchBuffer(maxInlineClarificationBytes, maxInlineClarificationUnits, liveArenaBytes)
	_, _ = clarBuf.Write([]byte("[]"))
	err := s.Store.VisitQualifiers(ctx, m.ID, func(q boundedstore.Qualifier) error {
		qMeta, qErr := s.Store.ReadAssetMeta(ctx, q.Meta.ID, q.Meta.Revision)
		if qErr != nil {
			return qErr
		}
		if st.hasUnshownClarifications {
			// Preview budget already saturated and direct delivery already ruled out;
			// ReadAssetMeta above still registered qMeta's source_epoch for delivery verification.
			st.hasExternalQualifies = true
			eligibleDirect = false
			return nil
		}
		source, sErr := s.Store.OpenDetails(ctx, qMeta.ID, qMeta.Revision)
		if sErr != nil {
			return sErr
		}
		doc, dErr := s.parseDetailsDoc(ctx, source)
		_ = source.Close()
		if dErr != nil {
			return dErr
		}
		defer doc.Close()
		relations, _, fErr := doc.Root().Field("explicit_relations")
		if fErr != nil {
			return fErr
		}
		cursor := relations.Children()
		var relation streamjson.Node
		for i := int64(0); i <= q.Link.Ordinal; i++ {
			relation, fErr = cursor.Next()
			if fErr != nil {
				return fErr
			}
		}
		selector, has, fErr := relation.Field("selector")
		if fErr != nil {
			return fErr
		}
		has = has && selector.Kind != 'n'
		covered := eligibleDirect && qMeta.ID == m.ID
		clar := contract.Clarification{SourceID: qMeta.ID, SourceRevision: qMeta.Revision, Covered: covered}
		if has {
			clar.Covered = clar.Covered && 0 <= q.Link.StartRune && infoRunes >= q.Link.EndRune
			ref, rErr := s.rangeReference(ctx, qMeta, q.Link.StartRune, q.Link.EndRune)
			if rErr != nil {
				return rErr
			}
			clar.Evidence = &ref
		}
		if qMeta.ID != m.ID || !clar.Covered {
			st.hasExternalQualifies = true
			eligibleDirect = false
		}

		if eligibleDirect {
			if notes == nil {
				var sErr error
				notes, sErr = streamjson.NewSortedStrings(resourcebudget.WithContext(ctx, s.currentBudget(ctx)), s.Scratch)
				if sErr != nil {
					return sErr
				}
			}
			qh := sha256.New()
			if _, wErr := s.writeInformation(ctx, qh, qMeta); wErr != nil {
				return wErr
			}
			noteDoc, nErr := streamjson.Build(ctx, s.Scratch, s.currentBudget(ctx), s.DiskBytes, func(out io.Writer) error {
				if _, e := io.WriteString(out, `{"ID":`); e != nil {
					return e
				}
				if e := writeJSON(out, qMeta.ID); e != nil {
					return e
				}
				if _, e := io.WriteString(out, `,"Hash":`); e != nil {
					return e
				}
				if e := writeJSON(out, hex.EncodeToString(qh.Sum(nil))); e != nil {
					return e
				}
				if _, e := io.WriteString(out, `,"Selector":`); e != nil {
					return e
				}
				if has {
					if e := writeStringFields(ctx, out, selector, "exact", "prefix", "suffix"); e != nil {
						return e
					}
				} else {
					if _, e := io.WriteString(out, "null"); e != nil {
						return e
					}
				}
				_, e := io.WriteString(out, "}")
				return e
			})
			if nErr != nil {
				return nErr
			}
			addErr := notes.Add(noteDoc.Root().Raw())
			noteDoc.Close()
			if addErr != nil {
				return addErr
			}
		}

		cMark := clarBuf.Mark()
		clarBuf.extraLive = liveArenaBytes + len(st.clarifications)*160
		clarBuf.SetWindowLimits(searchBufferMark{}, maxInlineClarificationBytes, maxInlineClarificationUnits)
		if len(st.clarifications) > 0 {
			if _, wErr := clarBuf.Write([]byte{','}); wErr != nil {
				clarBuf.Rollback(cMark)
				st.hasUnshownClarifications = true
				st.hasExternalQualifies = true
				eligibleDirect = false
				return nil
			}
		}
		if wErr := writeJSON(clarBuf, clar); wErr != nil {
			clarBuf.Rollback(cMark)
			if errors.Is(wErr, errSearchItemBudgetExceeded) {
				st.hasUnshownClarifications = true
				st.hasExternalQualifies = true
				eligibleDirect = false
				return nil
			}
			return wErr
		}
		if _, fErr := clarBuf.FinishSince(cMark); fErr != nil {
			clarBuf.Rollback(cMark)
			if errors.Is(fErr, errSearchItemBudgetExceeded) {
				st.hasUnshownClarifications = true
				st.hasExternalQualifies = true
				eligibleDirect = false
				return nil
			}
			return fErr
		}
		st.clarifications = append(st.clarifications, clar)
		return nil
	})
	if err != nil {
		return st, err
	}

	if eligibleDirect && !st.hasExternalQualifies && !st.hasUnshownClarifications {
		notesHash := sha256.New()
		if notes != nil {
			if err := notes.WriteJSON(notesHash); err != nil {
				return st, err
			}
		} else {
			_, _ = io.WriteString(notesHash, "[]")
		}
		srcEpoch, err := s.Store.SourceEpoch(ctx, m.ID)
		if err != nil {
			return st, err
		}
		rc, err := s.Store.OpenContent(ctx, m.ID, m.Revision)
		if err != nil {
			return st, err
		}
		rawBytes, rErr := io.ReadAll(io.LimitReader(rc, maxDirectDeliveryBytes+1))
		_ = rc.Close()
		if rErr != nil {
			return st, rErr
		}
		if int64(len(rawBytes)) <= maxDirectDeliveryBytes && utf8.RuneCount(rawBytes) <= maxDirectDeliveryRunes {
			basisBytes, _ := json.Marshal(informationBasis{
				contract.BasisSchema,
				contract.InformationSystem(ctx),
				m.ID,
				m.Revision,
				hex.EncodeToString(infoHash.Sum(nil)),
				hex.EncodeToString(notesHash.Sum(nil)),
				0,
				int(infoRunes),
				srcEpoch,
			})
			st.directContent = string(rawBytes)
			st.directBasis = "b1-" + base64.RawURLEncoding.EncodeToString(basisBytes)
			st.canDirect = true
		}
	}
	return st, nil
}

func (s *StreamingAssets) parseDetailsDoc(ctx context.Context, r io.Reader) (*streamjson.Document, error) {
	return streamjson.Parse(ctx, s.Scratch, r, s.currentBudget(ctx), s.DiskBytes)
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
	id            string
	score         float64
	signals       []string
	relationEdges []boundedstore.Edge
	relations     []contract.RelationEvidence
}

func (s *StreamingAssets) searchTool(ctx context.Context, args streamjson.Node) (*contract.StreamResult, error) {
	query, e := queryField(ctx, args)
	if e != nil {
		return nil, e
	}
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
	offset, e := integerField(args, "organization_offset")
	if e != nil {
		return nil, e
	}
	if offset < 0 || offset > 10000 {
		return nil, errors.New("待组织枚举偏移必须介于零和一万之间")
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
		if parsedCursor.QuerySHA != querySHA || parsedCursor.ContextsSHA != contextsSHA || parsedCursor.Limit != limit {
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
		if _, err := s.Store.ReadAssetMeta(ctx, identity, 0); err == nil {
			isExactIdentity = true
		}
	}
	var cancelledEarly atomic.Bool
	embedCtx, embedCancel := context.WithCancel(ctx)
	embedDone := make(chan struct{})
	if !isExactIdentity && s.Embedder != nil {
		_, activeSpace, gErr := s.Store.Generation(ctx)
		if gErr != nil && !errors.Is(gErr, sql.ErrNoRows) {
			embedCancel()
			close(embedDone)
			return nil, gErr
		}
		if gErr == nil && !embedding.CompatibleSpace(activeSpace, s.Embedder.Space().ID) {
			vectorDegraded = true
			close(embedDone)
		} else {
			hasVector, e = s.Store.HasVectors(ctx)
			if e != nil {
				embedCancel()
				close(embedDone)
				return nil, e
			}
			if hasVector {
				spaceID := s.Embedder.Space().ID
				go func() {
					defer close(embedDone)
					vec, embErr := s.embedQuerySource(embedCtx, query)
					if embErr != nil {
						if !cancelledEarly.Load() {
							vectorDegraded = true
						}
					} else if len(vec) > 0 {
						vector = vec
						vectorSpaceID = spaceID
						queryVecSHA = hashFloat32Vector(vec)
					}
				}()
			} else {
				close(embedDone)
			}
		}
	} else {
		close(embedDone)
	}
	defer func() {
		cancelledEarly.Store(true)
		embedCancel()
		<-embedDone
	}()

	return s.buildVerifiedRetrieval(ctx, true, func(ctx context.Context, w io.Writer) error {
		cursorStamp, e := s.Store.SearchCursorStamp(ctx)
		if e != nil {
			return e
		}
		generation := cursorStamp.Generation
		candidateLimit := max(20, limit*4)
		lexical, e := s.Store.LexicalSource(ctx, query, identity, nil, candidateLimit)
		if e != nil {
			return e
		}

		var ordered []candidateHitSpec
		actualMode := retrievalModeLexical
		actualSpace := ""
		actualVecSHA := ""

		if len(lexical) > 0 && lexical[0].ID == identity && contains(lexical[0].Signals, "identity") {
			cancelledEarly.Store(true)
			embedCancel()
			<-embedDone
			actualMode = retrievalModeIdentity
			ordered = []candidateHitSpec{{
				id:      lexical[0].ID,
				score:   lexical[0].Score,
				signals: lexical[0].Signals,
			}}
		} else if generation == "" {
			cancelledEarly.Store(true)
			embedCancel()
			<-embedDone
			actualMode = retrievalModeLexical
			topN := min(limit, len(lexical))
			ordered = make([]candidateHitSpec, 0, topN)
			for _, hit := range lexical[:topN] {
				ordered = append(ordered, candidateHitSpec{
					id:      hit.ID,
					score:   hit.Score,
					signals: hit.Signals,
				})
			}
		} else {
			names, nErr := s.Store.NameSource(ctx, generation, query, candidateLimit)
			if nErr != nil {
				return nErr
			}
			<-embedDone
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
			inRecallSet := make(map[string]bool, len(lexical)+candidateLimit)
			for rank, h := range lexical {
				add(h.ID, "lexical", rank+1)
				inRecallSet[h.ID] = true
			}
			if len(vector) > 0 {
				_, space, e := s.Store.Generation(ctx)
				if e != nil {
					return e
				}
				actualSpace = space
				hits, _, e := s.Store.VectorSearch(ctx, generation, space, vector, nil, candidateLimit)
				if e != nil {
					return e
				}
				for rank, h := range hits {
					add(h.ID, "semantic", rank+1)
					inRecallSet[h.ID] = true
				}
			}
			for rank, h := range names {
				if items[h.ID] == nil {
					add(h.ID, "object", rank+1)
					inRecallSet[h.ID] = true
				}
			}
			ids := make([]string, 0, len(items))
			for id := range items {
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
			seeds := ids[:min(4, len(ids))]
			seedScores := map[string]float64{}
			for _, id := range seeds {
				seedScores[id] = items[id].score
			}
			page, e := s.Store.NavigatePage(ctx, generation, seeds, nil, 1, candidateLimit)
			if e != nil {
				return e
			}
			entrances := map[string]boundedstore.Edge{}
			related := page.Edges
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
							v.score = max(v.score, contribution)
						}
						continue
					}
					items[neighbor] = &fused{contribution, map[string]struct{}{"relation": {}}}
					if edge.Grounded != nil {
						entrances[neighbor] = edge
					} else if len(seeds) > 0 && pair[0] == seeds[0] {
						items[pair[0]].signals["relation"] = struct{}{}
					}
				}
			}
			relWeights.close()
			ids = ids[:0]
			for id := range items {
				if contextsSHA == "" && inRecallSet[id] {
					ids = append(ids, id)
					continue
				}
				ok, e := s.Store.MatchesEffectiveContexts(ctx, generation, id, nil)
				if e != nil {
					return e
				}
				if ok {
					ids = append(ids, id)
				}
			}
			sort.Slice(ids, func(i, j int) bool { return less(ids[i], ids[j]) })
			if len(ids) >= 2 && streamingDirectlyRelated(ids[0], ids[1], related) {
				items[ids[0]].signals["relation"] = struct{}{}
				items[ids[1]].signals["relation"] = struct{}{}
			}
			ids = ids[:min(limit, len(ids))]
			selected := map[string]bool{}
			for _, id := range ids {
				if edge, ok := entrances[id]; ok {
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
					relations:     relations,
				})
			}
		}

		startOffset := 0
		if hasCursor {
			if parsedCursor.Gen != cursorStamp.Generation ||
				parsedCursor.AssetEpoch != cursorStamp.AssetEpoch ||
				parsedCursor.DerivedEpoch != cursorStamp.DerivedEpoch ||
				parsedCursor.DelEpoch != cursorStamp.DeletionEpoch ||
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

		// Single whole-page chunked arena holds pending_organization + all retained
		// result items in place (<=208 KiB total across 16 KiB slabs), then streams
		// directly to `w` with zero intermediate envelope duplication.
		pageArena := newChunkedSearchBuffer(searchArenaMaxBytes, 0, 0)
		pendingMark := pageArena.Mark()
		pageArena.SetWindowLimits(pendingMark, 32*1024, 16_000)
		if err := s.writePendingOrganization(ctx, pageArena, generation, lexical, offset); err != nil {
			return err
		}
		pendingUnits, err := pageArena.FinishSince(pendingMark)
		if err != nil {
			return err
		}
		pendingStart := pendingMark.totalBytes
		pendingEnd := pageArena.totalLen

		softResultsCap := MaxSearchResponseChars - searchTailReserveChars - pendingUnits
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
			baseRes, m, prefix514, err := s.compactStreamingWithPrefix(ctx, generation, spec.id, spec.score, spec.signals, 514)
			if err != nil {
				if errors.Is(err, boundedstore.ErrNotFound) {
					continue
				}
				return err
			}
			if generation != "" && actualMode != retrievalModeIdentity {
				if err := s.completeSearchEvidenceWithPrefix(ctx, generation, m, prefix514, query, &baseRes); err != nil {
					return err
				}
			}
			baseRes.Relations = spec.relations

			pageRank := len(spans)
			qState, err := s.inspectHitQualifiersAndBasis(ctx, m, pageRank, pageArena.AllocatedBytes())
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
					spans = append(spans, searchItemSpan{start: itemMark.totalBytes, end: pageArena.totalLen, units: dUnits})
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
					spans = append(spans, searchItemSpan{start: itemMark.totalBytes, end: pageArena.totalLen, units: cUnits})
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
				spans = append(spans, searchItemSpan{start: itemMark.totalBytes, end: pageArena.totalLen, units: mUnits})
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
			if isIncomplete {
				tok, cErr := s.signSearchCursor(ctx, searchCursorPayload{
					Gen:          cursorStamp.Generation,
					AssetEpoch:   cursorStamp.AssetEpoch,
					DerivedEpoch: cursorStamp.DerivedEpoch,
					DelEpoch:     cursorStamp.DeletionEpoch,
					QuerySHA:     querySHA,
					ContextsSHA:  contextsSHA,
					Limit:        limit,
					NextOffset:   cursorNext,
					Mode:         actualMode,
					Space:        actualSpace,
					QueryVecSHA:  actualVecSHA,
				})
				if cErr != nil {
					return nil, cErr
				}
				tail.WriteString(`,"incomplete":true,"returned_count":`)
				_ = writeJSON(&tail, itemCount)
				tail.WriteString(`,"next_cursor":`)
				_ = writeJSON(&tail, tok)
			}
			return tail.Bytes(), nil
		}

		tailBytes, err := buildTail(len(spans), incomplete, nextOffset)
		if err != nil {
			return err
		}
		const envelopePrefix = `{"results":[`
		for len(spans) > 1 {
			totalEnvelopeUnits := len(envelopePrefix) + usedResultUnits + hostVisibleUnits(string(tailBytes)) + pendingUnits + 1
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
			totalEnvelopeUnits := len(envelopePrefix) + usedResultUnits + hostVisibleUnits(string(tailBytes)) + pendingUnits + 1
			if totalEnvelopeUnits > MaxSearchResponseChars || pageArena.AllocatedBytes()+cap(tailBytes) > searchPageHardCeilingBytes {
				exactItemCap := MaxSearchResponseChars - len(envelopePrefix) - hostVisibleUnits(string(tailBytes)) - pendingUnits - 1
				firstMark := spanPrevMarks[0]
				cUnits, fits, sErr := s.appendSearchRecordBounded(ctx, pageArena, firstMark, firstCompactFallback, &firstCompactMeta, generation, firstCompactFallback.ID, firstCompactEdges, true, exactItemCap)
				if sErr != nil {
					return sErr
				}
				if fits && pageArena.AllocatedBytes()+cap(tailBytes) <= searchPageHardCeilingBytes {
					spans[0] = searchItemSpan{start: firstMark.totalBytes, end: pageArena.totalLen, units: cUnits}
					usedResultUnits = cUnits
				} else {
					mUnits, mErr := s.appendMinimalLocatorBounded(ctx, pageArena, firstMark, firstCompactFallback, &firstCompactMeta, generation)
					if mErr != nil {
						return mErr
					}
					spans[0] = searchItemSpan{start: firstMark.totalBytes, end: pageArena.totalLen, units: mUnits}
					usedResultUnits = mUnits
				}
			}
		}
		recordSearchScratchPeak(pageArena.AllocatedBytes() + cap(tailBytes))

		if _, err := io.WriteString(w, envelopePrefix); err != nil {
			return err
		}
		for i, sp := range spans {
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
		if err := pageArena.WriteRangeTo(w, pendingStart, pendingEnd); err != nil {
			return err
		}
		_, err = io.WriteString(w, "}")
		return err
	})
}

func (s *StreamingAssets) currentBudget(ctx context.Context) *resourcebudget.Budget {
	return resourcebudget.FromContext(ctx, s.Budget)
}

// 硬条件：搜索交付面暴露查询相关的待组织资产——逐资产可枚举、有界、分页、
// 当前主体范围（沿用检索授权与场景过滤）、按确定性相关性（词法评分）排序；
// 复用 pending 与 required_action 现有词汇，不另造状态词。
func (s *StreamingAssets) writePendingOrganization(ctx context.Context, w io.Writer, generation string, candidates []boundedstore.Ranked, offset int) error {
	const page = 5
	type entry struct {
		ID             string `json:"id"`
		Kind           string `json:"kind,omitempty"`
		Revision       uint64 `json:"revision"`
		Excerpt        string `json:"excerpt,omitempty"`
		Status         string `json:"status"`
		RequiredAction string `json:"required_action"`
	}
	assets := make([]entry, 0, page)
	total := 0
	if s.Embedder != nil {
		for _, hit := range candidates {
			var (
				m       contract.AssetMeta
				haveM   bool
				v       boundedstore.OrganizationVersion
				haveOrg bool
			)
			if generation != "" {
				orgVer, e := s.Store.CurrentOrganization(ctx, generation, hit.ID)
				if e == nil {
					if orgVer.Status != "pending" {
						continue
					}
					v = orgVer
					haveOrg = true
				} else if !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, boundedstore.ErrNotFound) {
					return e
				}
			}
			if !haveOrg {
				meta, e := s.Store.ReadAssetMeta(ctx, hit.ID, 0)
				if e != nil {
					continue
				}
				m = meta
				haveM = true
			}
			if total+1 <= offset || len(assets) >= page {
				total++
				continue
			}
			if !haveM {
				meta, e := s.Store.ReadAssetMeta(ctx, hit.ID, 0)
				if e != nil {
					continue
				}
				m = meta
			}
			action := ""
			if haveOrg {
				r, e := s.Store.RecordHeader(ctx, v)
				if e != nil {
					return e
				}
				state := organizationState(r)
				if state.Status != "pending" {
					continue
				}
				action = state.RequiredAction
			}
			if action == "" || action == semanticWorkRequiredAction {
				if managed, e := s.Store.DeferredOrganization(ctx, hit.ID); e != nil {
					return e
				} else if managed {
					action = "ownward_semantic_jobs"
				} else if action == "" {
					action = "ownward_semantic_work"
				}
			}
			total++
			text, e := s.sourcePrefix(ctx, m, 241)
			if e != nil {
				return e
			}
			assets = append(assets, entry{ID: hit.ID, Kind: string(m.Kind), Revision: m.Revision, Excerpt: truncate(text, 240), Status: "pending", RequiredAction: action})
		}
	}
	if _, e := io.WriteString(w, `,"pending_organization":`); e != nil {
		return e
	}
	return writeJSON(w, map[string]any{"total": total, "assets": assets})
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
	return s.buildVerifiedRetrieval(ctx, true, func(ctx context.Context, w io.Writer) error {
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
