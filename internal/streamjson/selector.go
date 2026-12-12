package streamjson

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"io"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
)

var ErrSelectorAmbiguous = errors.New("说明原文不唯一，请提供相邻原文消歧")
var ErrSelectorMismatch = errors.New("说明定位与当前正文失配，请同步修正定位")

// ResolveSelector 对任意长正文和引用使用有界磁盘窗口；哈希只筛候选，命中仍逐字节核验。
func ResolveSelector(ctx context.Context, dir string, content contract.ContentSource, prefix, exact, suffix contract.ContentSource) (start, end int64, err error) {
	budget := resourcebudget.FromContext(ctx, nil)
	makeFile := func(source contract.ContentSource, maxBuf int) (*resourcebudget.File, int64, error) {
		f, e := resourcebudget.BufferedTempFileSized(ctx, dir, "selector-", maxBuf, 256*resourcebudget.MiB, budget)
		if e != nil {
			return nil, 0, e
		}
		r, e := source.Open(ctx)
		if e != nil {
			return nil, 0, errors.Join(e, resourcebudget.CloseOwned(f.Close))
		}
		n, e := io.CopyBuffer(f, contextReader{ctx, r}, make([]byte, BufferBytes))
		r.Close()
		if e != nil {
			return nil, 0, errors.Join(e, resourcebudget.CloseOwned(f.Close))
		}
		return f, n, nil
	}
	body, bodySize, err := makeFile(content, BufferBytes)
	if err != nil {
		return 0, 0, err
	}
	defer resourcebudget.CloseInto(&err, body.Close)
	p, plen, err := makeFile(prefix, 8192)
	if err != nil {
		return 0, 0, err
	}
	defer resourcebudget.CloseInto(&err, p.Close)
	e, elen, err := makeFile(exact, 8192)
	if err != nil {
		return 0, 0, err
	}
	defer resourcebudget.CloseInto(&err, e.Close)
	s, slen, err := makeFile(suffix, 8192)
	if err != nil {
		return 0, 0, err
	}
	defer resourcebudget.CloseInto(&err, s.Close)
	if elen == 0 {
		return 0, 0, ErrSelectorMismatch
	}
	m, err := MatchBufferedSelector(ctx, body, bodySize,
		func() io.Reader { return io.NewSectionReader(p, 0, plen) }, plen,
		func() io.Reader { return io.NewSectionReader(e, 0, elen) }, elen,
		func() io.Reader { return io.NewSectionReader(s, 0, slen) }, slen, true)
	if err != nil {
		return 0, 0, err
	}
	switch m.Count {
	case 0:
		return 0, 0, ErrSelectorMismatch
	case 1:
		return m.StartRune, m.EndRune, nil
	default:
		return 0, 0, ErrSelectorAmbiguous
	}
}

type SelectorMatch struct {
	Count     int
	StartByte int64
	EndByte   int64
	StartRune int64
	EndRune   int64
}

func MatchBufferedSelector(
	ctx context.Context,
	haystack *resourcebudget.File,
	haystackSize int64,
	openPref func() io.Reader,
	prefLen int64,
	openExact func() io.Reader,
	exactLen int64,
	openSuff func() io.Reader,
	suffLen int64,
	needRunes bool,
) (SelectorMatch, error) {
	return matchBuffered(ctx, haystack, haystackSize, openPref, prefLen, openExact, exactLen, openSuff, suffLen, needRunes, nil)
}

// VisitBufferedOccurrences visits overlapping byte matches without retaining match lists.
func VisitBufferedOccurrences(ctx context.Context, body *resourcebudget.File, bodyLen int64, exact func() io.Reader, size int64, visit func(int64) error) error {
	empty := func() io.Reader { return bytes.NewReader(nil) }
	_, err := matchBuffered(ctx, body, bodyLen, empty, 0, exact, size, empty, 0, false, visit)
	return err
}

type bufferedSlice struct {
	*io.SectionReader
	memory []byte
}

func (s bufferedSlice) InMemoryBytes() ([]byte, bool) { return s.memory, s.memory != nil }

// VisitBufferedRange reports absolute positions and checks matches across I/O blocks.
func VisitBufferedRange(ctx context.Context, f *resourcebudget.File, start, end int64, exact func() io.Reader, size int64, visit func(int64) error) error {
	part := bufferedSlice{SectionReader: io.NewSectionReader(f, start, end-start)}
	if b, ok := f.InMemoryBytes(); ok {
		part.memory = b[start:end]
	}
	empty := func() io.Reader { return bytes.NewReader(nil) }
	_, err := matchBuffered(ctx, part, end-start, empty, 0, exact, size, empty, 0, false, func(at int64) error { return visit(at + start) })
	return err
}

func matchBuffered(
	ctx context.Context,
	haystack interface {
		io.ReaderAt
		InMemoryBytes() ([]byte, bool)
	},
	haystackSize int64,
	openPref func() io.Reader,
	prefLen int64,
	openExact func() io.Reader,
	exactLen int64,
	openSuff func() io.Reader,
	suffLen int64,
	needRunes bool, visit func(int64) error,
) (SelectorMatch, error) {
	var res SelectorMatch
	if exactLen <= 0 {
		return res, errors.New("定位原文不能为空")
	}
	size := prefLen + exactLen + suffLen
	if size > haystackSize {
		return res, nil
	}
	openPattern := func() io.Reader {
		return io.MultiReader(openPref(), openExact(), openSuff())
	}
	if bodyMem, ok := haystack.InMemoryBytes(); ok && size <= int64(BufferBytes) {
		patBuf, rel, err := acquireWorkBuffer(ctx, int(size))
		if err != nil {
			return res, err
		}
		defer rel()
		if _, err := io.ReadFull(openPattern(), patBuf); err != nil {
			return res, err
		}
		searchFrom := 0
		for searchFrom <= len(bodyMem)-len(patBuf) {
			idx := bytes.Index(bodyMem[searchFrom:], patBuf)
			if idx < 0 {
				break
			}
			pos := searchFrom + idx
			if visit != nil {
				if err := visit(int64(pos) + prefLen); err != nil {
					return res, err
				}
			}
			res.Count++
			if res.Count == 1 {
				exactOff := pos + int(prefLen)
				res.StartByte = int64(exactOff)
				res.EndByte = res.StartByte + exactLen
				if needRunes {
					res.StartRune = int64(utf8.RuneCount(bodyMem[:exactOff]))
					res.EndRune = res.StartRune + int64(utf8.RuneCount(patBuf[int(prefLen):int(prefLen+exactLen)]))
				}
			}
			if visit == nil && res.Count >= 2 {
				return res, nil
			}
			searchFrom = pos + 1
		}
		return res, nil
	}

	workBuf, rel, err := acquireWorkBuffer(ctx, 4*BufferBytes)
	if err != nil {
		return res, err
	}
	defer rel()
	left := workBuf[:BufferBytes]
	right := workBuf[BufferBytes : 2*BufferBytes]

	const base uint64 = 16777619
	var wanted, power uint64
	power = 1
	patReader := bufio.NewReaderSize(openPattern(), BufferBytes)
	for i := int64(0); i < size; i++ {
		if i%int64(BufferBytes) == 0 {
			if err := ctx.Err(); err != nil {
				return res, err
			}
		}
		v, rErr := patReader.ReadByte()
		if rErr != nil {
			return res, rErr
		}
		wanted = wanted*base + uint64(v) + 1
		if i < size-1 {
			power *= base
		}
	}

	incoming := bufio.NewReaderSize(io.NewSectionReader(haystack, 0, haystackSize), BufferBytes)
	outgoing := bufio.NewReaderSize(io.NewSectionReader(haystack, 0, haystackSize), BufferBytes)
	var hash uint64
	var firstExactOff int64
	for pos := int64(0); pos < haystackSize; pos++ {
		if pos%int64(BufferBytes) == 0 {
			if err := ctx.Err(); err != nil {
				return res, err
			}
		}
		v, rErr := incoming.ReadByte()
		if rErr != nil {
			return res, rErr
		}
		if pos >= size {
			old, oErr := outgoing.ReadByte()
			if oErr != nil {
				return res, oErr
			}
			hash -= (uint64(old) + 1) * power
		}
		hash = hash*base + uint64(v) + 1
		if pos+1 < size || hash != wanted {
			continue
		}
		offset := pos + 1 - size
		actual := io.NewSectionReader(haystack, offset, size)
		expected := openPattern()
		equal := true
		for remain := size; remain > 0; {
			step := int(min(remain, int64(BufferBytes)))
			if _, rErr = io.ReadFull(actual, left[:step]); rErr != nil {
				return res, rErr
			}
			if _, rErr = io.ReadFull(expected, right[:step]); rErr != nil {
				return res, rErr
			}
			if !bytes.Equal(left[:step], right[:step]) {
				equal = false
				break
			}
			remain -= int64(step)
		}
		if equal {
			if visit != nil {
				if err := visit(offset + prefLen); err != nil {
					return res, err
				}
			}
			res.Count++
			if res.Count == 1 {
				firstExactOff = offset + prefLen
			}
			if visit == nil && res.Count >= 2 {
				return res, nil
			}
		}
	}
	if res.Count == 1 {
		res.StartByte = firstExactOff
		res.EndByte = firstExactOff + exactLen
		if needRunes {
			startR, cErr := countRunesReader(ctx, io.NewSectionReader(haystack, 0, firstExactOff))
			if cErr != nil {
				return res, cErr
			}
			exactR, eErr := countRunesReader(ctx, openExact())
			if eErr != nil {
				return res, eErr
			}
			res.StartRune = startR
			res.EndRune = startR + exactR
		}
	}
	return res, nil
}

func countRunesReader(ctx context.Context, r io.Reader) (int64, error) {
	br := bufio.NewReaderSize(r, 8192)
	var count int64
	for {
		if count%8192 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		_, _, err := br.ReadRune()
		if err == io.EOF {
			return count, nil
		}
		if err != nil {
			return 0, err
		}
		count++
	}
}

func acquireWorkBuffer(ctx context.Context, size int) ([]byte, func(), error) {
	if size <= 0 {
		return nil, func() {}, nil
	}
	if b := resourcebudget.FromContext(ctx, nil); b != nil {
		rel, err := b.Acquire(ctx, int64(size), false)
		if err != nil {
			return nil, nil, err
		}
		return make([]byte, size), rel, nil
	}
	return make([]byte, size), func() {}, nil
}
