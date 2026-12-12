package core

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"io"
	"math/bits"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

const (
	locatorBytes         = 512 << 10
	locatorResidentBytes = 200 << 10
	maxSourceWindows     = 4096
	// Bound the mandatory cold probes. Unrepresented windows retain their own positions and scores.
	locatorRepresentatives = 4
)

type locatorKey struct {
	access               boundedstore.CursorAccess
	id, gen, space, org  string
	revision, epoch      uint64
	startByte, startRune int64
}
type localSpan struct {
	startByte, startRune int64
	shape                uint64
	bytes, runes         uint16
	group                uint8
}
type representative struct {
	at     int
	vector []float32
}
type nativeRange struct {
	start, end      int64
	literal, object float32
}
type sourceLocator struct {
	ranges             []nativeRange
	rangeQuery         string
	queryDigest        string
	queryVectors       [][]float32
	key                locatorKey
	spans              []localSpan
	centers            []representative
	refined            []representative
	oldest             int
	nextByte, nextRune int64
	totalBytes         int64
	release            func()
	retain             bool
}
type locatorUse struct {
	key     locatorKey
	cancel  context.CancelFunc
	done    chan struct{}
	invalid bool
}
type locatorPool struct {
	mu     sync.Mutex
	active *locatorUse
	ready  *sourceLocator
	spare  *sourceLocator // 仅上一个来源的向量，共用 ready 或 active 的额度
}

func (s *StreamingAssets) validLocator(ctx context.Context, k locatorKey) bool {
	access, err := s.Store.CursorAccess(ctx)
	if err != nil || access != k.access {
		return false
	}
	m, e := s.Store.ReadAssetMeta(ctx, k.id, k.revision)
	if e != nil || m.Revision != k.revision {
		return false
	}
	ep, e := s.Store.SourceEpoch(ctx, k.id)
	if e != nil || ep != k.epoch {
		return false
	}
	g, space, e := s.Store.Generation(ctx)
	if errors.Is(e, sql.ErrNoRows) {
		g, space, e = "", "", nil
	}
	if e != nil || g != k.gen || (g != "" && space != k.space) {
		return false
	}
	if g != "" {
		o, err := s.Store.CurrentOrganization(ctx, g, k.id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, boundedstore.ErrNotFound) {
			return false
		}
		return o.ID == k.org
	}
	return k.org == ""
}

func (l *sourceLocator) clearQuery() {
	for _, v := range l.queryVectors {
		clear(v)
	}
	l.queryDigest, l.queryVectors = "", nil
}
func (v *sourceLocator) close() {
	v.clearQuery()
	clear(v.spans)
	clear(v.ranges)
	for i := range v.centers {
		clear(v.centers[i].vector)
	}
	for _, r := range v.refined {
		clear(r.vector)
	}
	if v.release != nil {
		v.release()
		v.release = nil
	}
}

// 两个来源各保留最多 4 个代表、8 个实查窗和 4 个查询窗，共用 64 KiB 向量额度。
func (l *sourceLocator) windowVector(at int) []float32 {
	for _, set := range [][]representative{l.centers, l.refined} {
		for _, v := range set {
			if v.at == at {
				return v.vector
			}
		}
	}
	return nil
}
func (l *sourceLocator) keepVector(at int, v []float32) {
	entry := representative{at: at, vector: v}
	if len(l.refined) < 8 {
		l.refined = append(l.refined, entry)
		return
	}
	l.refined[l.oldest] = entry
	l.oldest = (l.oldest + 1) % len(l.refined)
}

func (s *StreamingAssets) dropIdleLocator() {
	p := &s.locators
	p.mu.Lock()
	if p.ready != nil {
		p.dropSpare()
		p.ready.close()
		p.ready = nil
	}
	p.mu.Unlock()
}

func (p *locatorPool) dropSpare() {
	if p.spare != nil {
		p.spare.close()
		p.spare = nil
	}
}

// 保留前一来源的向量，位置与当前查询的评分只保留一份。
func (p *locatorPool) take(k locatorKey) *sourceLocator {
	cur := p.ready
	p.ready = nil
	if cur == nil {
		return &sourceLocator{key: k}
	}
	if cur.key == k {
		return cur
	}
	if p.spare != nil && p.spare.key != k {
		p.dropSpare()
	}
	next := p.spare
	if next == nil {
		next = &sourceLocator{key: k}
	}
	next.release, next.retain = cur.release, cur.retain
	cur.release = nil
	clear(cur.spans)
	clear(cur.ranges)
	cur.spans, cur.ranges, cur.rangeQuery = nil, nil, ""
	p.spare = cur
	return next
}

// Cached and in-flight material have the same deletion boundary. No database
// lock is held while waiting for a previously admitted model call to finish.
func (s *StreamingAssets) cleanLocators(all bool) {
	p := &s.locators
	ctx := boundedstore.WithControlWork(context.Background())
	for {
		p.mu.Lock()
		u, c, spare := p.active, p.ready, p.spare
		p.mu.Unlock()
		if u != nil && (all || !s.validLocator(ctx, u.key)) {
			p.mu.Lock()
			if p.active == u {
				u.invalid = true
				u.cancel()
			}
			p.mu.Unlock()
			if all {
				<-u.done
				continue
			}
		}
		if spare != nil && (all || !s.validLocator(ctx, spare.key)) {
			p.mu.Lock()
			if p.spare == spare {
				p.dropSpare()
			}
			p.mu.Unlock()
			continue
		}
		if c != nil && (all || !s.validLocator(ctx, c.key)) {
			p.mu.Lock()
			if p.ready == c {
				p.dropSpare()
				p.ready = nil
				c.close()
			}
			p.mu.Unlock()
			continue
		}
		return
	}
}

func (s *StreamingAssets) borrowLocator(ctx context.Context, k locatorKey) (context.Context, *sourceLocator, func(bool), error) {
	p := &s.locators
	for {
		if e := ctx.Err(); e != nil {
			return ctx, nil, nil, e
		}
		p.mu.Lock()
		if active := p.active; active != nil {
			done := active.done
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx, nil, nil, ctx.Err()
			case <-done:
				continue
			}
		}
		work, cancel := context.WithCancel(ctx)
		u := &locatorUse{key: k, cancel: cancel, done: make(chan struct{})}
		releaseInput := s.holdCalculation(k.id)
		c := p.take(k)
		p.active = u
		p.mu.Unlock()
		finish := func(keep bool) {
			p.mu.Lock()
			cache := keep && c.retain && !u.invalid
			if cache {
				p.ready = c
			} else {
				p.dropSpare()
				c.close()
			}
			p.active = nil
			releaseInput()
			close(u.done)
			p.mu.Unlock()
			cancel()
		}
		if !s.validLocator(work, k) {
			finish(false)
			return ctx, nil, nil, boundedstore.ErrNotFound
		}
		if c.release == nil {
			if s.Budget != nil {
				c.release, c.retain = s.Budget.TryAcquire(locatorResidentBytes)
			}
			if !c.retain {
				var e error
				c.release, e = s.currentBudget(work).Acquire(work, locatorResidentBytes, false)
				if e != nil {
					finish(false)
					return ctx, nil, nil, e
				}
			}
		}
		reserve, e := s.currentBudget(work).Acquire(work, locatorBytes-locatorResidentBytes, false)
		if e != nil {
			finish(false)
			return ctx, nil, nil, e
		}
		sub, e := resourcebudget.New(locatorBytes-locatorResidentBytes, 0)
		if e != nil {
			reserve()
			finish(false)
			return ctx, nil, nil, e
		}
		return resourcebudget.WithContext(work, sub), c, func(keep bool) { reserve(); finish(keep) }, nil
	}
}

func shapeOf(text []byte) uint64 {
	var votes [64]int16
	var prev rune
	for len(text) > 0 {
		r, n := utf8.DecodeRune(text)
		text = text[n:]
		if prev != 0 {
			h := uint64(14695981039346656037)
			for _, x := range []rune{unicode.ToLower(prev), unicode.ToLower(r)} {
				var bytes [utf8.UTFMax]byte
				for _, b := range utf8.AppendRune(bytes[:0], x) {
					h = (h ^ uint64(b)) * 1099511628211
				}
			}
			for k := range votes {
				if h&(uint64(1)<<k) != 0 {
					votes[k]++
				} else {
					votes[k]--
				}
			}
		}
		prev = r
	}
	var result uint64
	for i, n := range votes {
		if n > 0 {
			result |= uint64(1) << i
		}
	}
	return result
}

func (s *StreamingAssets) locateSpans(ctx context.Context, l *sourceLocator, m contract.AssetMeta) error {
	maxWindows := maxSourceWindows
	// An organized stripe leaves room for 128 units with 16 contexts each.
	// 2048 x 32-byte model locations + 2176 x 24-byte native locations < 128 KiB.
	if l.key.org != "" {
		maxWindows /= 2
	}
	l.spans = make([]localSpan, 0, min(int64(maxWindows), m.ContentBytes-l.key.startByte+1))
	l.totalBytes = m.ContentBytes
	r, e := s.Store.OpenRange(ctx, m.ID, m.Revision, l.key.startByte, m.ContentBytes)
	if e != nil {
		return e
	}
	defer r.Close()
	reader := bufio.NewReaderSize(r, 8192)
	at, offset := l.key.startByte, l.key.startRune
	start, sr := at, offset
	buf := make([]byte, 0, 320)
	defer clear(buf[:cap(buf)])
	flush := func() {
		if len(buf) > 0 && len(strings.TrimSpace(string(buf))) > 0 {
			l.spans = append(l.spans, localSpan{startByte: start, startRune: sr, shape: shapeOf(buf), bytes: uint16(len(buf)), runes: uint16(offset - sr)})
		}
		buf = buf[:0]
		start, sr = at, offset
	}
	for {
		if e = ctx.Err(); e != nil {
			return e
		}
		ch, n, err := reader.ReadRune()
		if err == io.EOF {
			flush()
			break
		}
		if err != nil {
			return err
		}
		if len(buf)+n > 320 || ch == '\n' {
			flush()
			if len(l.spans) >= maxWindows {
				break
			}
		}
		if ch != '\n' {
			buf = utf8.AppendRune(buf, ch)
		}
		at += int64(n)
		offset++
		if ch == '\n' {
			start, sr = at, offset
		}
	}
	l.nextByte, l.nextRune = at, offset
	return nil
}

func (s *StreamingAssets) windowText(ctx context.Context, l *sourceLocator, i int) ([]byte, error) {
	span := l.spans[i]
	r, e := s.Store.OpenRange(ctx, l.key.id, l.key.revision, span.startByte, span.startByte+int64(span.bytes))
	if e != nil {
		return nil, e
	}
	b, e := io.ReadAll(r)
	return b, errors.Join(e, r.Close())
}

func (l *sourceLocator) assignCenters() {
	dist := make([]uint8, len(l.spans))
	for i := range dist {
		dist[i] = 65
	}
	at := 0
	centers := make([]representative, 0, locatorRepresentatives)
	for g := 0; g < locatorRepresentatives; g++ {
		centers = append(centers, representative{at: at})
		next := 0
		for i := range l.spans {
			d := uint8(bits.OnesCount64(l.spans[at].shape ^ l.spans[i].shape))
			if d < dist[i] {
				dist[i] = d
				l.spans[i].group = uint8(g)
			}
			if dist[i] > dist[next] {
				next = i
			}
		}
		if dist[next] == 0 {
			break
		}
		at = next
	}
	for i := range centers {
		if i < len(l.centers) && l.centers[i].at == centers[i].at {
			centers[i].vector = l.centers[i].vector
		}
	}
	l.centers = centers
}

func (s *StreamingAssets) buildRepresentatives(ctx context.Context, l *sourceLocator) error {
	if len(l.centers) == 0 || l.centers[0].vector != nil {
		return nil
	}
	if len(l.spans) == 1 && l.key.gen != "" && l.spans[0].startByte == 0 && int64(l.spans[0].bytes) == l.totalBytes {
		org, e := s.Store.CurrentOrganization(ctx, l.key.gen, l.key.id)
		if e == nil {
			header, er := s.Store.RecordHeader(ctx, org)
			if er != nil {
				return er
			}
			if header.BodyVector {
				vector, er := s.Store.RawEmbedding(ctx, org)
				if er == nil && len(vector) == 512 {
					l.centers = []representative{{at: 0, vector: append([]float32(nil), vector...)}}
					return nil
				}
				if er != nil && !errors.Is(er, sql.ErrNoRows) && !errors.Is(er, boundedstore.ErrNotFound) {
					return er
				}
			}
		} else if !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, boundedstore.ErrNotFound) {
			return e
		}
	}
	inputs := make([]string, 0, len(l.centers))
	for _, center := range l.centers {
		body, err := s.windowText(ctx, l, center.at)
		if err != nil {
			return err
		}
		inputs = append(inputs, string(body))
	}
	vectors, err := s.Embedder.EmbedDocuments(ctx, inputs)
	if err != nil {
		return err
	}
	if len(vectors) != len(l.centers) {
		return errors.New("来源推理缺少代表")
	}
	for i, v := range vectors {
		if len(v) != 512 {
			return errors.New("来源向量维度无效")
		}
		l.centers[i].vector = v
	}
	return nil
}
