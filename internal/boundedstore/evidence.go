package boundedstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"

	"github.com/HJSunDev/ownward/internal/semanticstream"
)

const (
	maxEvidenceRuneCheckpoints      = 1024
	minEvidenceRuneCheckpointStride = 256
)

type evidenceCheckpointWriter struct {
	dst         io.Writer
	byteOffset  int64
	runeCount   int64
	stride      int64
	untilCheck  int64
	checkpoints []int64
	tail        [utf8.UTFMax]byte
	tailLen     int
}

func (w *evidenceCheckpointWriter) recordRune(size int) {
	if w.untilCheck == 0 {
		if len(w.checkpoints) == maxEvidenceRuneCheckpoints {
			for i := 0; i < maxEvidenceRuneCheckpoints/2; i++ {
				w.checkpoints[i] = w.checkpoints[2*i]
			}
			w.checkpoints = w.checkpoints[:maxEvidenceRuneCheckpoints/2]
			w.stride *= 2
			if w.runeCount%w.stride != 0 {
				w.untilCheck = w.stride - (w.runeCount % w.stride)
			}
		}
		if w.untilCheck == 0 {
			w.checkpoints = append(w.checkpoints, w.byteOffset)
			w.untilCheck = w.stride
		}
	}
	w.untilCheck--
	w.byteOffset += int64(size)
	w.runeCount++
}

func (w *evidenceCheckpointWriter) Write(p []byte) (int, error) {
	written, err := w.dst.Write(p)
	b := p[:written]
	for w.tailLen > 0 && len(b) > 0 {
		var combined [utf8.UTFMax * 2]byte
		copy(combined[:], w.tail[:w.tailLen])
		n := copy(combined[w.tailLen:], b)
		sub := combined[:w.tailLen+n]
		if !utf8.FullRune(sub) {
			copy(w.tail[w.tailLen:], b[:n])
			w.tailLen += n
			b = b[n:]
			break
		}
		_, size := utf8.DecodeRune(sub)
		w.recordRune(size)
		if size <= w.tailLen {
			copy(w.tail[:], w.tail[size:w.tailLen])
			w.tailLen -= size
		} else {
			consume := size - w.tailLen
			w.tailLen = 0
			b = b[consume:]
		}
	}
	for len(b) > 0 {
		if b[0] < utf8.RuneSelf {
			w.recordRune(1)
			b = b[1:]
			continue
		}
		if !utf8.FullRune(b) {
			w.tailLen = copy(w.tail[:], b)
			break
		}
		_, size := utf8.DecodeRune(b)
		w.recordRune(size)
		b = b[size:]
	}
	return written, err
}

func (w *evidenceCheckpointWriter) finish() {
	for w.tailLen > 0 {
		_, size := utf8.DecodeRune(w.tail[:w.tailLen])
		w.recordRune(size)
		copy(w.tail[:], w.tail[size:w.tailLen])
		w.tailLen -= size
	}
}

type memSpool struct {
	data    []byte
	once    sync.Once
	release func()
}

type textFile struct {
	file        *resourcebudget.File
	mem         *memSpool
	size        int64
	stride      int64
	checkpoints []int64
}

func (t textFile) readerAt() io.ReaderAt {
	if t.mem != nil {
		return bytes.NewReader(t.mem.data)
	}
	return t.file
}

func (t textFile) close() error {
	if t.mem != nil {
		t.mem.once.Do(func() {
			if t.mem.release != nil {
				t.mem.release()
			}
		})
	}
	if t.file != nil {
		return t.file.Close()
	}
	return nil
}

func (t textFile) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(io.NewSectionReader(t.readerAt(), 0, t.size)), nil
}
func (s *Store) spoolContent(ctx context.Context, m contract.AssetMeta) (textFile, error) {
	return s.spoolContentScope(ctx, m, false)
}
func (s *Store) spoolContentScope(ctx context.Context, m contract.AssetMeta, includeArchived bool) (textFile, error) {
	var out textFile
	if m.ContentBytes >= 0 && m.ContentBytes <= 32768 {
		memQuota := max(int64(1), m.ContentBytes)
		release, bErr := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, memQuota, false)
		if bErr != nil {
			return out, bErr
		}
		r, e := s.OpenContentScope(ctx, m.ID, m.Revision, includeArchived)
		if e != nil {
			release()
			return out, e
		}
		var rawBuf bytes.Buffer
		rawBuf.Grow(int(m.ContentBytes))
		indexer := &evidenceCheckpointWriter{dst: &rawBuf, stride: minEvidenceRuneCheckpointStride}
		copyCap := int(min(int64(8192), max(int64(512), m.ContentBytes+1)))
		n, e := io.CopyBuffer(indexer, io.LimitReader(r, m.ContentBytes+1), make([]byte, copyCap))
		closeErr := r.Close()
		if e == nil && closeErr != nil {
			e = closeErr
		}
		if e == nil && n != m.ContentBytes {
			e = io.ErrUnexpectedEOF
		}
		if e != nil {
			release()
			return out, e
		}
		indexer.finish()
		return textFile{
			mem:         &memSpool{data: rawBuf.Bytes(), release: release},
			size:        n,
			stride:      indexer.stride,
			checkpoints: indexer.checkpoints,
		}, nil
	}
	bufCap := int(min(int64(ChunkBytes), max(int64(512), m.ContentBytes+64)))
	f, e := resourcebudget.BufferedTempFileSized(ctx, s.directory, "evidence-", bufCap, 256*resourcebudget.MiB, resourcebudget.FromContext(ctx, s.budget))
	if e != nil {
		return out, e
	}
	r, e := s.OpenContentScope(ctx, m.ID, m.Revision, includeArchived)
	if e != nil {
		f.Close()
		return out, e
	}
	indexer := &evidenceCheckpointWriter{dst: f, stride: minEvidenceRuneCheckpointStride}
	n, e := io.CopyBuffer(indexer, r, make([]byte, bufCap))
	r.Close()
	if e != nil {
		f.Close()
		return out, e
	}
	indexer.finish()
	return textFile{file: f, size: n, stride: indexer.stride, checkpoints: indexer.checkpoints}, nil
}
func (t textFile) span(m contract.AssetMeta, start, end int) (derived.EvidenceUnit, error) {
	u := derived.EvidenceUnit{Schema: derived.EvidenceUnitSchema, SourceID: m.ID, SourceRevision: m.Revision, StartRune: start, EndRune: end}
	if start < 0 || end <= start {
		return u, errors.New("证据区间无效")
	}
	baseRune := 0
	baseByte := int64(0)
	if start > 0 && len(t.checkpoints) > 0 && t.stride > 0 {
		idx := int(int64(start) / t.stride)
		if idx >= len(t.checkpoints) {
			idx = len(t.checkpoints) - 1
		}
		baseRune = int(int64(idx) * t.stride)
		baseByte = t.checkpoints[idx]
	}
	rem := t.size - baseByte
	bufSize := int(min(int64(8192), max(int64(256), rem+1)))
	b := bufio.NewReaderSize(io.NewSectionReader(t.readerAt(), baseByte, rem), bufSize)
	at := int(baseByte)
	for i := baseRune; i < end; i++ {
		if i == start {
			u.StartByte = at
		}
		_, n, e := b.ReadRune()
		if e != nil {
			return u, e
		}
		at += n
	}
	u.EndByte = at
	return u, nil
}
func (t textFile) reference(u derived.EvidenceUnit) (domain.EvidenceReference, error) {
	h := sha256.New()
	spanLen := int64(u.EndByte - u.StartByte)
	if t.mem != nil {
		_, _ = h.Write(t.mem.data[u.StartByte:u.EndByte])
	} else {
		bufCap := int(min(int64(ChunkBytes), max(int64(256), spanLen+16)))
		if _, e := io.CopyBuffer(h, io.NewSectionReader(t.readerAt(), int64(u.StartByte), spanLen), make([]byte, bufCap)); e != nil {
			return domain.EvidenceReference{}, e
		}
	}
	return derived.StreamEvidenceReference(u.SourceID, u.SourceRevision, u.StartRune, u.EndRune, u.StartByte, u.EndByte, hex.EncodeToString(h.Sum(nil)))
}

// RankEvidence keeps passage ordering on disk. Only the selected references
// and one bounded text window are retained, regardless of document length.
func (s *Store) RankEvidence(ctx context.Context, generation, id, query string, limit int) ([]domain.EvidenceReference, error) {
	return s.RankEvidenceSource(ctx, generation, id, StringSource(query), limit)
}
func (s *Store) RankEvidenceAndSummarySource(ctx context.Context, generation string, m contract.AssetMeta, query contract.ContentSource, summary string, limit int) ([]domain.EvidenceReference, string, error) {
	if limit <= 0 {
		return nil, summary, nil
	}
	if limit > 8 {
		return nil, summary, errors.New("证据数量超过工具预算")
	}
	release, e := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, 1024*1024, false)
	if e != nil {
		return nil, summary, e
	}
	defer release()
	var refs []domain.EvidenceReference
	outSummary := summary
	e = s.WithSnapshot(ctx, func(ctx context.Context) error {
		text, e := s.spoolContent(ctx, m)
		if e != nil {
			return e
		}
		defer text.close()
		var cachedUnits []derived.EvidenceUnit
		if text.size <= 32768 {
			if wErr := derived.WalkEvidenceRanges(m.ID, m.Revision, io.NewSectionReader(text.readerAt(), 0, text.size), func(u derived.EvidenceUnit) error {
				cachedUnits = append(cachedUnits, u)
				return nil
			}); wErr != nil {
				return wErr
			}
		}
		walk := func(visit func(derived.EvidenceUnit) error) error {
			if cachedUnits != nil {
				for _, u := range cachedUnits {
					if vErr := visit(u); vErr != nil {
						return vErr
					}
				}
				return nil
			}
			return derived.WalkEvidenceRanges(m.ID, m.Revision, io.NewSectionReader(text.readerAt(), 0, text.size), visit)
		}
		scorer, e := s.SourceScorer(ctx, query, func(visit func(string) error) error {
			return walk(func(u derived.EvidenceUnit) error { return visit(u.Content) })
		})
		if e != nil {
			return e
		}
		refs, e = s.rankEvidenceWithSpooled(ctx, generation, m, text, scorer, walk, limit)
		if e != nil || len(refs) == 0 {
			return e
		}
		outSummary, e = s.evidenceSummaryWithSpooled(ctx, m, text, scorer, summary, refs)
		return e
	})
	return refs, outSummary, e
}

func (s *Store) RankEvidenceSource(ctx context.Context, generation, id string, query contract.ContentSource, limit int) ([]domain.EvidenceReference, error) {
	if limit <= 0 {
		return nil, nil
	}
	if limit > 8 {
		return nil, errors.New("证据数量超过工具预算")
	}
	release, e := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, 1024*1024, false)
	if e != nil {
		return nil, e
	}
	defer release()
	var refs []domain.EvidenceReference
	e = s.WithSnapshot(ctx, func(ctx context.Context) error {
		m, e := s.ReadAssetMeta(ctx, id, 0)
		if e != nil {
			return e
		}
		text, e := s.spoolContent(ctx, m)
		if e != nil {
			return e
		}
		defer text.close()
		walk := func(visit func(derived.EvidenceUnit) error) error {
			return derived.WalkEvidenceRanges(id, m.Revision, io.NewSectionReader(text.readerAt(), 0, text.size), visit)
		}
		scorer, e := s.SourceScorer(ctx, query, func(visit func(string) error) error {
			return walk(func(u derived.EvidenceUnit) error { return visit(u.Content) })
		})
		if e != nil {
			return e
		}
		refs, e = s.rankEvidenceWithSpooled(ctx, generation, m, text, scorer, walk, limit)
		return e
	})
	return refs, e
}

// unitFieldReader exposes one space-delimited document to the scorer. A single
// charged decoder services every field, including repeated names and roles.
type unitFieldReader struct {
	ctx     context.Context
	unit    semanticstream.Unit
	buffer  *bufio.Reader
	field   int
	current io.ReadCloser
}

func (r *unitFieldReader) closeField() error {
	if r.current == nil {
		return nil
	}
	err := r.current.Close()
	r.current = nil
	return err
}
func (r *unitFieldReader) Close() error {
	r.field = 2 + 2*len(r.unit.Mentions)
	return r.closeField()
}
func (r *unitFieldReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if err := r.ctx.Err(); err != nil {
			return 0, errors.Join(err, r.Close())
		}
		if r.current == nil {
			i := r.field
			if i >= 2+2*len(r.unit.Mentions) {
				return 0, io.EOF
			}
			var t semanticstream.Text
			switch {
			case i == 0:
				t = r.unit.Statement
			case i == 1:
				t = r.unit.Selector.Exact
			case i%2 == 0:
				t = r.unit.Mentions[(i-2)/2].Name
			default:
				t = r.unit.Mentions[(i-2)/2].Role
			}
			var err error
			r.current, err = t.OpenBuffered(r.ctx, r.buffer)
			if err != nil {
				return 0, err
			}
			r.field++
			if i > 0 {
				p[0] = ' '
				return 1, nil
			}
		}
		n, err := r.current.Read(p)
		if err == nil {
			return n, nil
		}
		if err != io.EOF {
			return n, errors.Join(err, r.Close())
		}
		if err = r.closeField(); err != nil || n > 0 {
			return n, err
		}
	}
}

func (s *Store) unitClueScore(ctx context.Context, p UnitProjection, scorer TextScorer) (float64, error) {
	const decoderBytes = 4096
	release, err := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, decoderBytes, false)
	if err != nil {
		return 0, err
	}
	defer release()
	var score float64
	err = s.WithUnit(ctx, p, func(unit semanticstream.Unit) error {
		fields := unitFieldReader{ctx: ctx, unit: unit, buffer: bufio.NewReaderSize(nil, decoderBytes)}
		var e error
		score, e = scorer.ScoreReader(&fields)
		return errors.Join(e, fields.Close())
	})
	return score, err
}

// VisitMatchingUnitSpans yields all known source positions from the active
// organization. Their coordinates are independent of model input stripes.
func (s *Store) VisitMatchingUnitSpans(ctx context.Context, gen, id string, query contract.ContentSource, visit func(GraphSpan, float64) error) error {
	return s.WithSnapshot(ctx, func(ctx context.Context) error {
		scorer, err := s.SourceScorer(ctx, query, nil)
		if err != nil {
			return err
		}
		return s.VisitUnits(ctx, gen, id, func(p UnitProjection) error {
			score, err := s.unitClueScore(ctx, p, scorer)
			if err != nil || score <= 0 {
				return err
			}
			if err = visit(p.Span, score); err != nil {
				return err
			}
			for _, span := range p.Context {
				if err = visit(span, score); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

func (s *Store) rankEvidenceWithSpooled(ctx context.Context, generation string, m contract.AssetMeta, text textFile, scorer TextScorer, walk func(func(derived.EvidenceUnit) error) error, limit int) ([]domain.EvidenceReference, error) {
	id := m.ID
	var refs []domain.EvidenceReference
	e := s.view(ctx, func(q queryer) error {
		var e error
		if _, e = q.ExecContext(ctx, "CREATE TEMP TABLE IF NOT EXISTS evidence_choices(ordinal INTEGER PRIMARY KEY,score REAL,start INTEGER,spans BLOB); DELETE FROM evidence_choices"); e != nil {
			return e
		}
		ordinal := 0
		put := func(units []derived.EvidenceUnit, score float64) error {
			if len(units) == 0 || score <= 0 {
				return nil
			}
			width := 0
			for i := range units {
				width += units[i].EndRune - units[i].StartRune
				units[i].Content = ""
			}
			score /= math.Sqrt(math.Max(1, float64(width)/float64(derived.DefaultEvidenceUnitRunes)))
			spans := make([][4]int, len(units))
			for i, u := range units {
				spans[i] = [4]int{u.StartRune, u.EndRune, u.StartByte, u.EndByte}
			}
			data, e := json.Marshal(spans)
			if e != nil {
				return e
			}
			_, e = q.ExecContext(ctx, "INSERT INTO evidence_choices VALUES(?,?,?,?)", ordinal, score, units[0].StartRune, data)
			ordinal++
			return e
		}
		type fastUnitJSON struct {
			Statement string `json:"statement"`
			Selector  struct {
				Exact string `json:"exact"`
			} `json:"selector"`
			Mentions []struct {
				Name string `json:"name"`
				Role string `json:"role"`
			} `json:"mentions"`
		}
		var cachedOrgID string
		var cachedChunk0 []byte
		var chunk0Loaded bool
		if e = s.VisitUnits(ctx, generation, id, func(p UnitProjection) error {
			var score float64
			scoredFast := false
			if p.Text.Start >= 0 && p.Text.End >= p.Text.Start && p.Text.End <= ChunkBytes {
				if !chunk0Loaded || cachedOrgID != p.Text.Organization {
					cachedOrgID = p.Text.Organization
					cachedChunk0 = nil
					chunk0Loaded = true
					if orgNum, pErr := parseIntID(p.Text.Organization); pErr == nil {
						var raw []byte
						if qErr := q.QueryRowContext(ctx, "SELECT bytes FROM organization_chunks WHERE organization=? AND ordinal=0", orgNum).Scan(&raw); qErr == nil {
							cachedChunk0 = append([]byte(nil), raw...)
						}
					}
				}
				if int64(len(cachedChunk0)) >= p.Text.End {
					var fu fastUnitJSON
					if json.Unmarshal(cachedChunk0[p.Text.Start:p.Text.End], &fu) == nil {
						var sb strings.Builder
						sb.Grow(len(fu.Statement) + len(fu.Selector.Exact) + len(fu.Mentions)*24 + 8)
						sb.WriteString(fu.Statement)
						sb.WriteByte(' ')
						sb.WriteString(fu.Selector.Exact)
						for _, mt := range fu.Mentions {
							sb.WriteByte(' ')
							sb.WriteString(mt.Name)
							sb.WriteByte(' ')
							sb.WriteString(mt.Role)
						}
						var sErr error
						score, sErr = scorer.ScoreReader(strings.NewReader(sb.String()))
						if sErr != nil {
							return sErr
						}
						scoredFast = true
					}
				}
			}
			if !scoredFast {
				var err error
				score, err = s.unitClueScore(ctx, p, scorer)
				if err != nil {
					return err
				}
			}
			if score <= 0 {
				return nil
			}
			var units []derived.EvidenceUnit
			for _, span := range append([]GraphSpan{p.Span}, p.Context...) {
				u, e := text.span(m, int(span.Start), int(span.End))
				if e != nil {
					return e
				}
				units = append(units, u)
			}
			return put(units, score)
		}); e != nil {
			return e
		}
		if e = walk(func(u derived.EvidenceUnit) error {
			score := scorer.Score(u.Content)
			if e := scorer.Err(); e != nil {
				return e
			}
			if score <= 0 {
				return nil
			}
			expanded, e := derived.CompleteStreamPassage(text.readerAt(), text.size, u)
			if e != nil {
				return e
			}
			return put([]derived.EvidenceUnit{expanded}, score)
		}); e != nil {
			return e
		}
		if ordinal == 0 {
			return nil
		}
		rows, e := q.QueryContext(ctx, "SELECT spans FROM evidence_choices WHERE score>0 ORDER BY score DESC,start,ordinal")
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var data []byte
			if e = rows.Scan(&data); e != nil {
				return e
			}
			var spans [][4]int
			if e = json.Unmarshal(data, &spans); e != nil {
				return e
			}
			var pending []domain.EvidenceReference
			for _, p := range spans {
				covered := false
				for _, r := range refs {
					covered = covered || (r.StartRune <= p[0] && r.EndRune >= p[1])
				}
				if covered {
					continue
				}
				ref, e := text.reference(derived.EvidenceUnit{SourceID: id, SourceRevision: m.Revision, StartRune: p[0], EndRune: p[1], StartByte: p[2], EndByte: p[3]})
				if e != nil {
					return e
				}
				pending = append(pending, ref)
			}
			if len(refs)+len(pending) > limit {
				continue
			}
			refs = append(refs, pending...)
			if len(refs) == limit {
				break
			}
		}
		return rows.Err()
	})
	return refs, e
}
