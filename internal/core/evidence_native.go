package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"sort"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/retrieval"
)

// Known lexical passages and organization positions belong to the source, not
// to a model stripe. They enter the first stripe's work list exactly once.
type queryRanges []nativeRange

func (s *StreamingAssets) nativeRangesForQuery(ctx context.Context, l *sourceLocator, q contract.ContentSource, digest string) (queryRanges, error) {
	if l.rangeQuery == digest {
		return l.ranges, nil
	}
	clear(l.ranges)
	items := l.ranges[:0]
	capacity := 8
	if l.key.org != "" {
		capacity += 128 * (1 + 16)
	}
	add := func(v nativeRange) error {
		if len(items) == 0 && cap(items) < capacity {
			items = make([]nativeRange, 0, capacity)
		}
		if len(items) >= capacity {
			return errors.New("已定位区间超出来源契约范围")
		}
		items = append(items, v)
		return nil
	}
	if l.key.org != "" {
		err := s.Store.VisitMatchingUnitSpans(ctx, l.key.gen, l.key.id, q, func(span boundedstore.GraphSpan, score float64) error {
			return add(nativeRange{start: span.Start, end: span.End, object: float32(score)})
		})
		if err != nil {
			return nil, err
		}
	}
	if l.totalBytes <= 512*1024 {
		err := s.Store.WithSnapshot(ctx, func(ctx context.Context) error {
			c, err := s.Store.TextCoordinates(ctx, l.key.id, false, false)
			if err != nil {
				return err
			}
			scorer, err := s.Store.SourceScorer(ctx, q, nil)
			if err != nil {
				return err
			}
			// 在已登记的定位额度内直接顺读，保留排名最靠前的八个区间。
			// 查询或来源变化才重算。模型只负责候选排序，命中仍核对原文字界。
			type hint struct {
				start, end int64
				score      float64
			}
			var top [8]hint
			body, err := s.Store.OpenRange(ctx, l.key.id, l.key.revision, 0, c.Bytes)
			if err != nil {
				return err
			}
			err = derived.WalkEvidenceRanges(l.key.id, l.key.revision, body, func(u derived.EvidenceUnit) error {
				score := scorer.Score(u.Content)
				if e := scorer.Err(); e != nil {
					return e
				}
				if score <= top[len(top)-1].score {
					return nil
				}
				at := sort.Search(len(top), func(i int) bool { return top[i].score < score })
				copy(top[at+1:], top[at:])
				top[at] = hint{int64(u.StartRune), int64(u.EndRune), score}
				return nil
			})
			if err = errors.Join(err, body.Close()); err != nil {
				return err
			}
			for _, h := range top {
				if h.score == 0 {
					break
				}
				a, err := s.Store.TextByteOffset(ctx, c, h.start)
				if err != nil {
					return err
				}
				b, err := s.Store.TextByteOffset(ctx, c, h.end)
				if err != nil {
					return err
				}
				if b < a || b-a > derived.DefaultEvidenceUnitRunes*utf8.UTFMax {
					return errors.New("词法线索区间无效")
				}
				r, err := s.Store.OpenRange(ctx, l.key.id, l.key.revision, a, b)
				if err != nil {
					return err
				}
				raw, err := io.ReadAll(r)
				err = errors.Join(err, r.Close())
				if err != nil {
					return err
				}
				weight, _, endRune, err := s.scoreTextRange(ctx, l, a, h.end, raw, a > 0, b < c.Bytes, scorer)
				if err != nil {
					return err
				}
				if weight > 0 {
					if err = add(nativeRange{start: h.start, end: endRune, literal: float32(weight)}); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.start == b.start {
			return a.end < b.end
		}
		return a.start < b.start
	})
	out := items[:0]
	for _, v := range items {
		n := len(out)
		if n > 0 && out[n-1].start == v.start && out[n-1].end == v.end {
			out[n-1].literal = max(out[n-1].literal, v.literal)
			out[n-1].object = max(out[n-1].object, v.object)
			continue
		}
		out = append(out, v)
	}
	l.ranges, l.rangeQuery = out, digest
	return out, nil
}
func (ranges queryRanges) at(a, b int64) nativeRange {
	i := sort.Search(len(ranges), func(i int) bool { v := ranges[i]; return v.start > a || v.start == a && v.end >= b })
	if i < len(ranges) && ranges[i].start == a && ranges[i].end == b {
		return ranges[i]
	}
	return nativeRange{}
}

// The position sequence contains both model windows and the organization's
// own source ranges. Equal intervals share one task and receive both scores.
func (ranges queryRanges) mergeOrder(spans []localSpan, base []uint16) []uint16 {
	if len(ranges) == 0 {
		return base
	}
	ranked := make([]int, len(ranges))
	for i := range ranked {
		ranked[i] = i
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		a, b := ranges[ranked[i]], ranges[ranked[j]]
		return max(a.literal, a.object) > max(b.literal, b.object)
	})
	seen := make([]bool, len(spans)+len(ranges))
	out := make([]uint16, 0, len(seen))
	add := func(i int) {
		if !seen[i] {
			seen[i] = true
			out = append(out, uint16(i))
		}
	}
	for n := 0; n < max(len(base), len(ranked)); n++ {
		if n < len(ranked) {
			idx := ranked[n]
			v := ranges[idx]
			i := sort.Search(len(spans), func(i int) bool { return spans[i].startRune >= v.start })
			if i < len(spans) && spans[i].startRune == v.start && v.end-v.start == int64(spans[i].runes) {
				add(i)
			} else {
				add(len(spans) + idx)
			}
		}
		if n < len(base) {
			add(int(base[n]))
		}
	}
	return out
}

func (s *StreamingAssets) evidenceAtBytes(ctx context.Context, id string, rev uint64, a, b, start, end int64) (domain.EvidenceReference, error) {
	r, err := s.Store.OpenRange(ctx, id, rev, start, end)
	if err != nil {
		return domain.EvidenceReference{}, err
	}
	h := sha256.New()
	_, err = io.CopyBuffer(h, r, make([]byte, 8192))
	err = errors.Join(err, r.Close())
	if err != nil {
		return domain.EvidenceReference{}, err
	}
	return derived.StreamEvidenceReference(id, rev, int(a), int(b), int(start), int(end), hex.EncodeToString(h.Sum(nil)))
}

func (s *StreamingAssets) nativeEvidence(ctx context.Context, l *sourceLocator, c boundedstore.TextCoordinates, r nativeRange) (domain.EvidenceReference, error) {
	a, err := s.Store.TextByteOffset(ctx, c, r.start)
	if err != nil {
		return domain.EvidenceReference{}, err
	}
	b, err := s.Store.TextByteOffset(ctx, c, r.end)
	if err != nil {
		return domain.EvidenceReference{}, err
	}
	return s.evidenceAtBytes(ctx, l.key.id, l.key.revision, r.start, r.end, a, b)
}

func (s *StreamingAssets) adjacentRune(ctx context.Context, l *sourceLocator, pos int64, before bool) (rune, error) {
	a, b := pos, min(l.totalBytes, pos+utf8.UTFMax)
	if before {
		a, b = max(0, pos-utf8.UTFMax), pos
	}
	r, err := s.Store.OpenRange(ctx, l.key.id, l.key.revision, a, b)
	if err != nil {
		return 0, err
	}
	var buf [utf8.UTFMax]byte
	_, err = io.ReadFull(r, buf[:b-a])
	err = errors.Join(err, r.Close())
	if err != nil {
		return 0, err
	}
	var v rune
	if before {
		v, _ = utf8.DecodeLastRune(buf[:b-a])
	} else {
		v, _ = utf8.DecodeRune(buf[:b-a])
	}
	return v, nil
}

// A word belongs to the window containing its first rune. A continuation
// window cannot manufacture a new word from a clipped prefix or suffix.
func (s *StreamingAssets) scoreWindowText(ctx context.Context, l *sourceLocator, i int, data []byte, scorer boundedstore.TextScorer) (float64, int64, int64, error) {
	span := l.spans[i]
	end := span.startByte + int64(len(data))
	left := i > 0 && l.spans[i-1].startByte+int64(l.spans[i-1].bytes) == span.startByte || i == 0 && l.key.startByte > 0
	right := i+1 < len(l.spans) && l.spans[i+1].startByte == end || i+1 == len(l.spans) && end < l.totalBytes
	return s.scoreTextRange(ctx, l, span.startByte, span.startRune+int64(span.runes), data, left, right, scorer)
}

func (s *StreamingAssets) scoreTextRange(ctx context.Context, l *sourceLocator, startByte, endRune int64, data []byte, leftContinuous, rightContinuous bool, scorer boundedstore.TextScorer) (float64, int64, int64, error) {
	end := startByte + int64(len(data))
	from := 0
	first, _ := utf8.DecodeRune(data)
	if leftContinuous && retrieval.WordRune(first) {
		prev, err := s.adjacentRune(ctx, l, startByte, true)
		if err != nil {
			return 0, 0, 0, err
		}
		if retrieval.WordRune(prev) {
			for from < len(data) {
				v, n := utf8.DecodeRune(data[from:])
				if !retrieval.WordRune(v) {
					break
				}
				from += n
			}
		}
	}
	if from == len(data) {
		return 0, end, endRune, nil
	}
	last, _ := utf8.DecodeLastRune(data)
	if rightContinuous {
		next, err := s.adjacentRune(ctx, l, end, false)
		if err != nil {
			return 0, 0, 0, err
		}
		if retrieval.WordRune(last) && retrieval.WordRune(next) {
			tail := len(data)
			for tail > from {
				r, n := utf8.DecodeLastRune(data[from:tail])
				if !retrieval.WordRune(r) {
					break
				}
				tail -= n
			}
			base, err := scorer.ScoreReader(bytes.NewReader(data[from:tail]))
			if err != nil {
				return 0, 0, 0, err
			}
			r, err := s.Store.OpenRange(ctx, l.key.id, l.key.revision, end, l.totalBytes)
			if err != nil {
				return 0, 0, 0, err
			}
			br := bufio.NewReaderSize(r, 4096)
			ext, extraRunes := int64(0), int64(0)
			for {
				v, n, e := br.ReadRune()
				if e == io.EOF {
					break
				}
				if e != nil {
					r.Close()
					return 0, 0, 0, e
				}
				if !retrieval.WordRune(v) {
					break
				}
				ext += int64(n)
				extraRunes++
			}
			if err = r.Close(); err != nil {
				return 0, 0, 0, err
			}
			word, err := s.Store.OpenRange(ctx, l.key.id, l.key.revision, startByte+int64(tail), end+ext)
			if err != nil {
				return 0, 0, 0, err
			}
			weight, err := scorer.ScoreReader(word)
			err = errors.Join(err, word.Close())
			if err != nil {
				return 0, 0, 0, err
			}
			if weight > 0 {
				return base + weight, end + ext, endRune + extraRunes, nil
			}
			return base, end, endRune, nil
		}
		if retrieval.CJKPair(last, next) {
			base, err := scorer.ScoreReader(bytes.NewReader(data[from:]))
			if err != nil {
				return 0, 0, 0, err
			}
			pair := scorer.Score(string([]rune{last, next}))
			left, right := scorer.Score(string(last)), scorer.Score(string(next))
			if err := scorer.Err(); err != nil {
				return 0, 0, 0, err
			}
			if pair > max(left, right) {
				return base + pair - max(left, right), end + int64(utf8.RuneLen(next)), endRune + 1, nil
			}
			return base, end, endRune, nil
		}
	}
	score, err := scorer.ScoreReader(bytes.NewReader(data[from:]))
	return score, end, endRune, err
}
