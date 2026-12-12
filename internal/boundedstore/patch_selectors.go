package boundedstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

// Each selector contributes one bounded anchor to a shared forward scan.
// Links to exact bytes are verified on the immutable copy before accepting a match.
type patchPattern struct {
	file                                                   *resourcebudget.File
	size, prefixBytes, exactBytes, prefixRunes, exactRunes int64
	anchorEnd, anchorRunes                                 int64
	key                                                    uint64
	width, index                                           int
	found                                                  bool
}

func readPatchPattern(ctx context.Context, dir string, budget *resourcebudget.Budget, diskBytes int64, n streamjson.Node, index int, buf []byte) (p *patchPattern, err error) {
	f, err := resourcebudget.BufferedTempFileSized(ctx, dir, "patch-pattern-", 8192, diskBytes, budget)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
		}
	}()
	p = &patchPattern{file: f, index: index}
	var window uint64
	var runeCount int64
	var frequencies [256]uint8
	distinct, best := 0, 0
	for i, key := range []string{"prefix", "exact", "suffix"} {
		v, ok, err := n.Field(key)
		if err != nil {
			return nil, err
		}
		if !ok {
			if i == 1 {
				return nil, streamjson.ErrSelectorMismatch
			}
			continue
		}
		if v.Kind != '"' {
			return nil, errors.New("定位字段须为字符串")
		}
		r, err := v.Open(ctx)
		if err != nil {
			return nil, err
		}
		var count, size int64
		for {
			got, e := r.Read(buf)
			if got > 0 {
				if _, err = f.Write(buf[:got]); err != nil {
					r.Close()
					return nil, err
				}
				size += int64(got)
				for _, b := range buf[:got] {
					if p.size >= 8 {
						old := byte(window >> 56)
						frequencies[old]--
						if frequencies[old] == 0 {
							distinct--
						}
					}
					if frequencies[b] == 0 {
						distinct++
					}
					frequencies[b]++
					window = window<<8 | uint64(b)
					p.size++
					if utf8.RuneStart(b) {
						count++
						runeCount++
					}
					// A distinguishing byte inside a long repeated selector is
					// useful even when its beginning and end are identical.
					if p.size <= 8 || distinct > best {
						best = distinct
						p.key, p.anchorEnd, p.anchorRunes = window, p.size, runeCount
					}
				}
			}
			if e != nil {
				if e != io.EOF {
					r.Close()
					return nil, e
				}
				break
			}
		}
		if err = r.Close(); err != nil {
			return nil, err
		}
		if i == 0 {
			p.prefixBytes, p.prefixRunes = size, count
		}
		if i == 1 {
			if size == 0 {
				return nil, streamjson.ErrSelectorMismatch
			}
			p.exactBytes, p.exactRunes = size, count
		}
	}
	p.width = int(min(8, p.size))
	return p, nil
}

func (p *patchPattern) equal(ctx context.Context, body patchFile, at int64, left, right []byte) (bool, error) {
	if at < 0 || at+p.size > body.size {
		return false, nil
	}
	for pos := int64(0); pos < p.size; {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n := min(int64(len(left)), p.size-pos)
		if _, err := body.f.ReadAt(left[:n], at+pos); err != nil {
			return false, err
		}
		if _, err := p.file.ReadAt(right[:n], pos); err != nil {
			return false, err
		}
		if !bytes.Equal(left[:n], right[:n]) {
			return false, nil
		}
		pos += n
	}
	return true, nil
}

func locatePatchBatch(ctx context.Context, body patchFile, patterns []*patchPattern, points map[int64]int64, splices []byteSplice, scan []byte) error {
	type anchors struct {
		width int
		mask  uint64
		keys  map[uint64][]*patchPattern
	}
	var lengths []anchors
	for width := 1; width <= 8; width++ {
		bin := anchors{width: width, mask: ^uint64(0) >> uint(8*(8-width)), keys: map[uint64][]*patchPattern{}}
		for _, p := range patterns {
			if p.width == width {
				bin.keys[p.key] = append(bin.keys[p.key], p)
			}
		}
		if len(bin.keys) > 0 {
			lengths = append(lengths, bin)
		}
	}
	var check []byte
	if len(patterns) > 0 {
		var release func()
		var err error
		check, release, err = acquireWorkBuffer(ctx, 2*8192)
		if err != nil {
			return err
		}
		defer release()
	}
	var pos, runes int64
	var window uint64
	for pos < body.size {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(int64(len(scan)), body.size-pos)
		if _, err := body.f.ReadAt(scan[:n], pos); err != nil {
			return err
		}
		for _, b := range scan[:n] {
			if utf8.RuneStart(b) {
				if _, ok := points[runes]; ok {
					points[runes] = pos
				}
				runes++
			}
			pos++
			window = window<<8 | uint64(b)
			for _, bin := range lengths {
				if pos < int64(bin.width) {
					continue
				}
				for _, p := range bin.keys[window&bin.mask] {
					start := pos - p.anchorEnd
					ok, err := p.equal(ctx, body, start, check[:8192], check[8192:])
					if err != nil {
						return err
					}
					if !ok {
						continue
					}
					if p.found {
						return streamjson.ErrSelectorAmbiguous
					}
					p.found = true
					s := &splices[p.index]
					s.startByte = start + p.prefixBytes
					s.endByte = s.startByte + p.exactBytes
					s.startRune = runes - p.anchorRunes + p.prefixRunes
					s.endRune = s.startRune + p.exactRunes
				}
			}
		}
	}
	if _, ok := points[runes]; ok {
		points[runes] = pos
	}
	for _, p := range patterns {
		if !p.found {
			return streamjson.ErrSelectorMismatch
		}
	}
	return nil
}
