package core

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

const (
	maxRuneCheckpoints      = 1024
	minRuneCheckpointStride = 256
)

type runeCheckpointWriter struct {
	dst         io.Writer
	byteOffset  int64
	runeCount   int64
	stride      int64
	untilCheck  int64
	checkpoints []int64
	tail        [utf8.UTFMax]byte
	tailLen     int
}

func newRuneCheckpointWriter(dst io.Writer) *runeCheckpointWriter {
	return &runeCheckpointWriter{
		dst:    dst,
		stride: minRuneCheckpointStride,
	}
}

func (w *runeCheckpointWriter) recordRune(size int) {
	if w.untilCheck == 0 {
		if len(w.checkpoints) == maxRuneCheckpoints {
			for i := 0; i < maxRuneCheckpoints/2; i++ {
				w.checkpoints[i] = w.checkpoints[2*i]
			}
			w.checkpoints = w.checkpoints[:maxRuneCheckpoints/2]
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

func (w *runeCheckpointWriter) Write(p []byte) (int, error) {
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

func (w *runeCheckpointWriter) finish() {
	for w.tailLen > 0 {
		_, size := utf8.DecodeRune(w.tail[:w.tailLen])
		w.recordRune(size)
		copy(w.tail[:], w.tail[size:w.tailLen])
		w.tailLen -= size
	}
}

type streamedBody struct {
	file        *resourcebudget.File
	size        int64
	length      int
	meta        contract.AssetMeta
	stride      int64
	checkpoints []int64
}

func (b *streamedBody) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(io.NewSectionReader(b.file, 0, b.size)), nil
}

func (b *streamedBody) checkpointAt(targetRune int64) (int64, int64) {
	if targetRune <= 0 || len(b.checkpoints) == 0 || b.stride <= 0 {
		return 0, 0
	}
	idx := int(targetRune / b.stride)
	if idx >= len(b.checkpoints) {
		idx = len(b.checkpoints) - 1
	}
	return int64(idx) * b.stride, b.checkpoints[idx]
}

func (b *streamedBody) newRuneReader(baseByte int64) *bufio.Reader {
	rem := b.size - baseByte
	bufSize := int(min(int64(8192), max(int64(256), rem+1)))
	return bufio.NewReaderSize(io.NewSectionReader(b.file, baseByte, rem), bufSize)
}

func (b *streamedBody) byteSpan(ctx context.Context, start, end int64) (int64, int64, error) {
	if start == end {
		return 0, 0, nil
	}
	seekTarget := max(int64(0), min(start, end))
	baseRune, offset := b.checkpointAt(seekTarget)
	reader := b.newRuneReader(offset)
	var startByte int64
	for i := baseRune; i < end; i++ {
		if i == start {
			startByte = offset
		}
		_, size, e := reader.ReadRune()
		if e != nil {
			return 0, 0, e
		}
		offset += int64(size)
		if (i-baseRune)%16384 == 0 {
			if e = ctx.Err(); e != nil {
				return 0, 0, e
			}
		}
	}
	return startByte, offset, nil
}

func (b *streamedBody) rangeReference(start, end int64) (domain.EvidenceReference, error) {
	var offset, startByte, endByte int64
	h := sha256.New()
	if end > 0 {
		seekTarget := max(int64(0), min(start, end))
		baseRune, baseByte := b.checkpointAt(seekTarget)
		offset = baseByte
		reader := b.newRuneReader(baseByte)
		var runeBuf [utf8.UTFMax]byte
		for index := baseRune; index < end; index++ {
			v, size, err := reader.ReadRune()
			if err != nil {
				return domain.EvidenceReference{}, err
			}
			if index == start {
				startByte = offset
			}
			if index >= start {
				h.Write(utf8.AppendRune(runeBuf[:0], v))
			}
			offset += int64(size)
		}
		endByte = offset
	}
	return derived.StreamEvidenceReference(b.meta.ID, b.meta.Revision, int(start), int(end), int(startByte), int(endByte), hex.EncodeToString(h.Sum(nil)))
}

func (b *streamedBody) lineBoundsAround(boundary int) (int, int, bool, error) {
	stride := b.stride
	if stride <= 0 {
		stride = minRuneCheckpointStride
	}
	k := 0
	baseRune := 0
	baseByte := int64(0)
	if len(b.checkpoints) > 0 {
		k = int(int64(boundary-1) / stride)
		if k >= len(b.checkpoints) {
			k = len(b.checkpoints) - 1
		}
		baseRune = int(int64(k) * stride)
		baseByte = b.checkpoints[k]
	}
	reader := b.newRuneReader(baseByte)
	start, end := 0, b.length
	foundStart := false
	previous := rune(0)
	for at := baseRune; at < b.length; at++ {
		c, _, e := reader.ReadRune()
		if e != nil {
			return 0, 0, false, e
		}
		if at == boundary && (previous == '\n' || c == '\n') {
			return 0, 0, true, nil
		}
		if at < boundary && c == '\n' {
			start = at + 1
			foundStart = true
		}
		if at >= boundary && c == '\n' {
			end = at + 1
			break
		}
		previous = c
	}
	if !foundStart && k > 0 {
		for j := k - 1; j >= 0; j-- {
			jStart := int(int64(j) * stride)
			jEnd := int(int64(j+1) * stride)
			jr := b.newRuneReader(b.checkpoints[j])
			lastNL := -1
			for at := jStart; at < jEnd; at++ {
				c, _, e := jr.ReadRune()
				if e != nil {
					return 0, 0, false, e
				}
				if c == '\n' {
					lastNL = at
				}
			}
			if lastNL >= 0 {
				start = lastNL + 1
				break
			}
		}
	}
	return start, end, false, nil
}

type streamingTexts struct {
	maxBodies int
	order     []string
	ctx       context.Context
	s         *StreamingAssets
	bodies    map[string]*streamedBody
	revisions map[string]uint64
}

func (t *streamingTexts) close() error {
	var err error
	for _, b := range t.bodies {
		resourcebudget.CloseInto(&err, b.file.Close)
	}
	return err
}
func (t *streamingTexts) body(id string) (*streamedBody, error) {
	if cached := t.bodies[id]; cached != nil {
		if t.maxBodies > 0 {
			for i, k := range t.order {
				if k == id {
					t.order = append(t.order[:i], t.order[i+1:]...)
					break
				}
			}
		}
		if cached.meta.Revision == t.revisions[id] {
			if t.maxBodies > 0 {
				t.order = append(t.order, id)
			}
			return cached, nil
		}
		if err := resourcebudget.CloseOwned(cached.file.Close); err != nil {
			return nil, err
		}
		delete(t.bodies, id)
	}
	if t.maxBodies > 0 && len(t.order) >= t.maxBodies {
		old := t.order[0]
		t.order = t.order[1:]
		if err := resourcebudget.CloseOwned(t.bodies[old].file.Close); err != nil {
			return nil, err
		}
		delete(t.bodies, old)
		delete(t.revisions, old)
	}
	revision, ok := t.revisions[id]
	if !ok {
		return nil, errors.New("原文不在语义输入范围内")
	}
	m, e := t.s.Store.ReadAssetMeta(t.ctx, id, revision)
	if e != nil {
		return nil, e
	}
	f, e := resourcebudget.BufferedTempFileSized(t.ctx, t.s.Scratch, "semantic-source-", streamjson.BufferBytes, t.s.DiskBytes, resourcebudget.FromContext(t.ctx, t.s.Budget))
	if e != nil {
		return nil, e
	}
	r, e := t.s.Store.OpenContent(t.ctx, id, revision)
	if e != nil {
		resourcebudget.CloseInto(&e, f.Close)
		return nil, e
	}
	indexer := newRuneCheckpointWriter(f)
	n, e := io.CopyBuffer(indexer, r, make([]byte, streamjson.BufferBytes))
	r.Close()
	if e != nil {
		resourcebudget.CloseInto(&e, f.Close)
		return nil, e
	}
	indexer.finish()
	b := &streamedBody{
		file:        f,
		size:        n,
		length:      int(indexer.runeCount),
		meta:        m,
		stride:      indexer.stride,
		checkpoints: indexer.checkpoints,
	}
	if t.maxBodies > 0 {
		t.order = append(t.order, id)
	}
	t.bodies[id] = b
	return b, nil
}
