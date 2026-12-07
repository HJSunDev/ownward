package boundedstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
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

// byteSplice records only integer byte/rune offsets and the short redact tag (<= 32B);
// it never retains target plaintext or surrounding anchor substrings in RAM.
type byteSplice struct {
	startByte     int64
	endByte       int64
	startRune     int64
	endRune       int64
	prefStartByte int64
	suffEndByte   int64
	spanIdx       int
	replacement   []byte
	replRunes     int64
}

type splicedContentSource struct {
	base    contract.ContentSource
	splices []byteSplice
}

func (sc splicedContentSource) Open(ctx context.Context) (io.ReadCloser, error) {
	rawBuf, bufRel, err := acquireWorkBuffer(ctx, ChunkBytes)
	if err != nil {
		return nil, err
	}
	r, err := sc.base.Open(ctx)
	if err != nil {
		bufRel()
		return nil, err
	}
	return &splicedReader{
		ctx:     ctx,
		r:       r,
		splices: sc.splices,
		rawBuf:  rawBuf,
		bufRel:  bufRel,
	}, nil
}

type splicedReader struct {
	ctx     context.Context
	r       io.ReadCloser
	splices []byteSplice
	spIdx   int
	rawPos  int64
	rawBuf  []byte
	bufRel  func()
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
	if sr.bufRel != nil {
		sr.bufRel()
		sr.bufRel = nil
	}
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
	if int64(len(prefix))+int64(len(exact))+int64(len(suffix)) > int64(ChunkBytes) {
		return streamMatchSources(
			ctx,
			"",
			resourcebudget.FromContext(ctx, nil),
			src,
			StringSource(prefix),
			StringSource(exact),
			StringSource(suffix),
		)
	}
	pat := prefix + exact + suffix
	patBytes := []byte(pat)
	prefLen := len(prefix)
	exactLen := len(exact)
	exactRunes := int64(utf8.RuneCountInString(exact))

	workBuf, bufRel, err := acquireWorkBuffer(ctx, ChunkBytes+len(patBytes))
	if err != nil {
		return res, err
	}
	defer bufRel()

	r, err := src.Open(ctx)
	if err != nil {
		return res, err
	}
	defer r.Close()

	readBuf := workBuf[:ChunkBytes]
	window := make([]byte, 0, len(patBytes)+ChunkBytes)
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

// locateRuneSpanBytes locates [exactStartByte, exactEndByte) for [startRune, endRune)
// in one 64 KiB streaming UTF-8 pass without retaining target text in memory.
func locateRuneSpanBytes(ctx context.Context, bodyFile *resourcebudget.File, bodyLen, startRune, endRune int64) (int64, int64, error) {
	if startRune < 0 || endRune <= startRune {
		return 0, 0, errors.New("字符区间无效")
	}
	buf, bufRel, err := acquireWorkBuffer(ctx, ChunkBytes)
	if err != nil {
		return 0, 0, err
	}
	defer bufRel()

	r := io.NewSectionReader(bodyFile, 0, bodyLen)
	var carry []byte
	var curByte int64
	var curRune int64
	var startByte int64
	foundStart := false

	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		n, rErr := r.Read(buf)
		if n > 0 {
			carry = append(carry, buf[:n]...)
			pos := 0
			for pos < len(carry) {
				if !utf8.FullRune(carry[pos:]) && rErr == nil {
					break
				}
				_, sz := utf8.DecodeRune(carry[pos:])
				if !foundStart && curRune == startRune {
					startByte = curByte
					foundStart = true
				}
				curByte += int64(sz)
				curRune++
				if foundStart && curRune == endRune {
					return startByte, curByte, nil
				}
				pos += sz
			}
			carry = append(carry[:0], carry[pos:]...)
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return 0, 0, rErr
		}
	}
	return 0, 0, errors.New("字符区间越界")
}

func alignUTF8PrefixStart(bodyFile *resourcebudget.File, exactStartByte, windowBytes int64) (int64, error) {
	if windowBytes <= 0 {
		return exactStartByte, nil
	}
	if windowBytes >= exactStartByte {
		return 0, nil
	}
	raw := exactStartByte - windowBytes
	probeLen := int(min(int64(utf8.UTFMax), exactStartByte-raw))
	var probe [utf8.UTFMax]byte
	n, err := bodyFile.ReadAt(probe[:probeLen], raw)
	if err != nil && err != io.EOF {
		return 0, err
	}
	for i := 0; i < n; i++ {
		if utf8.RuneStart(probe[i]) {
			return raw + int64(i), nil
		}
	}
	return exactStartByte, nil
}

func alignUTF8SuffixEnd(bodyFile *resourcebudget.File, bodyLen, exactEndByte, windowBytes int64) (int64, error) {
	if windowBytes <= 0 {
		return exactEndByte, nil
	}
	if windowBytes >= bodyLen-exactEndByte {
		return bodyLen, nil
	}
	raw := exactEndByte + windowBytes
	probeLen := int(min(int64(utf8.UTFMax), bodyLen-raw))
	var probe [utf8.UTFMax]byte
	n, err := bodyFile.ReadAt(probe[:probeLen], raw)
	if err != nil && err != io.EOF {
		return 0, err
	}
	for i := 0; i < n; i++ {
		if utf8.RuneStart(probe[i]) {
			return raw + int64(i), nil
		}
	}
	return bodyLen, nil
}

// selectMinimalUTF8WindowBounds expands surrounding UTF-8 byte windows exponentially
// (0 -> 16B -> 64B -> 256B -> 1KiB -> 4KiB -> ... -> [0, bodyLen)) without any fixed
// context-length cap, guaranteeing unique disambiguation for every valid span in bodyFile.
func selectMinimalUTF8WindowBounds(ctx context.Context, bodyFile *resourcebudget.File, bodyLen, exactStartByte, exactEndByte int64) (int64, int64, error) {
	eLen := exactEndByte - exactStartByte
	if eLen <= 0 || exactStartByte < 0 || exactEndByte > bodyLen {
		return 0, 0, errors.New("定位原文不能为空")
	}
	checkBounds := func(pStart, sEnd int64) (bool, error) {
		pLen := exactStartByte - pStart
		sLen := sEnd - exactEndByte
		m, err := matchBufferedFilePatternOpts(
			ctx,
			bodyFile,
			bodyLen,
			func() io.Reader { return io.NewSectionReader(bodyFile, pStart, pLen) },
			pLen,
			func() io.Reader { return io.NewSectionReader(bodyFile, exactStartByte, eLen) },
			eLen,
			func() io.Reader { return io.NewSectionReader(bodyFile, exactEndByte, sLen) },
			sLen,
			false,
		)
		if err != nil {
			return false, err
		}
		return m.count == 1 && m.startByte == exactStartByte && m.endByte == exactEndByte, nil
	}

	prevP, prevS := int64(-1), int64(-1)
	for windowBytes := int64(0); ; {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		pStart, err := alignUTF8PrefixStart(bodyFile, exactStartByte, windowBytes)
		if err != nil {
			return 0, 0, err
		}
		sEnd, err := alignUTF8SuffixEnd(bodyFile, bodyLen, exactEndByte, windowBytes)
		if err != nil {
			return 0, 0, err
		}
		if pStart != prevP || sEnd != prevS {
			prevP, prevS = pStart, sEnd
			unique, cErr := checkBounds(pStart, sEnd)
			if cErr != nil {
				return 0, 0, cErr
			}
			if unique {
				// Trim unnecessary one-sided suffix or prefix on normal-sized bodies.
				if bodyLen <= 1024*1024 && pStart < exactStartByte && sEnd > exactEndByte {
					if okPrefOnly, pErr := checkBounds(pStart, exactEndByte); pErr != nil {
						return 0, 0, pErr
					} else if okPrefOnly {
						return pStart, exactEndByte, nil
					}
					if okSuffOnly, sErr := checkBounds(exactStartByte, sEnd); sErr != nil {
						return 0, 0, sErr
					} else if okSuffOnly {
						return exactStartByte, sEnd, nil
					}
				}
				return pStart, sEnd, nil
			}
		}
		if pStart == 0 && sEnd == bodyLen {
			break
		}
		if windowBytes == 0 {
			windowBytes = 16
		} else {
			windowBytes *= 4
		}
	}
	return 0, 0, errors.New("重提说明定位仍存在重复段落歧义")
}

func writeMinimalSelectorAtBytesStreamJSON(ctx context.Context, w io.Writer, bodyFile *resourcebudget.File, bodyLen, exactStartByte, exactEndByte int64) error {
	pStart, sEnd, err := selectMinimalUTF8WindowBounds(ctx, bodyFile, bodyLen, exactStartByte, exactEndByte)
	if err != nil {
		return err
	}
	eLen := exactEndByte - exactStartByte
	pLen := exactStartByte - pStart
	sLen := sEnd - exactEndByte

	if _, err := io.WriteString(w, `{"exact":`); err != nil {
		return err
	}
	if err := streamjson.WriteString(ctx, w, io.NewSectionReader(bodyFile, exactStartByte, eLen)); err != nil {
		return err
	}
	if pLen > 0 {
		if _, err := io.WriteString(w, `,"prefix":`); err != nil {
			return err
		}
		if err := streamjson.WriteString(ctx, w, io.NewSectionReader(bodyFile, pStart, pLen)); err != nil {
			return err
		}
	}
	if sLen > 0 {
		if _, err := io.WriteString(w, `,"suffix":`); err != nil {
			return err
		}
		if err := streamjson.WriteString(ctx, w, io.NewSectionReader(bodyFile, exactEndByte, sLen)); err != nil {
			return err
		}
	}
	_, err = io.WriteString(w, "}")
	return err
}

func writePreservedSelectorSourcesStreamJSON(
	ctx context.Context,
	w io.Writer,
	bodyFile *resourcebudget.File,
	exactStartByte, exactEndByte int64,
	hasPref bool,
	prefSrc contract.ContentSource,
	hasSuff bool,
	suffSrc contract.ContentSource,
) error {
	eLen := exactEndByte - exactStartByte
	if _, err := io.WriteString(w, `{"exact":`); err != nil {
		return err
	}
	if err := streamjson.WriteString(ctx, w, io.NewSectionReader(bodyFile, exactStartByte, eLen)); err != nil {
		return err
	}
	if hasPref {
		rc, err := prefSrc.Open(ctx)
		if err != nil {
			return err
		}
		if _, wErr := io.WriteString(w, `,"prefix":`); wErr != nil {
			_ = rc.Close()
			return wErr
		}
		wErr := streamjson.WriteString(ctx, w, rc)
		_ = rc.Close()
		if wErr != nil {
			return wErr
		}
	}
	if hasSuff {
		rc, err := suffSrc.Open(ctx)
		if err != nil {
			return err
		}
		if _, wErr := io.WriteString(w, `,"suffix":`); wErr != nil {
			_ = rc.Close()
			return wErr
		}
		wErr := streamjson.WriteString(ctx, w, rc)
		_ = rc.Close()
		if wErr != nil {
			return wErr
		}
	}
	_, err := io.WriteString(w, "}")
	return err
}

// ExtractMinimalSelector extracts a minimal unambiguous {exact, prefix, suffix}
// selector for [startRune, endRune) from src using bounded buffered files and
// exponential UTF-8 window expansion without any exact-length or context-length cap.
func ExtractMinimalSelector(ctx context.Context, src contract.ContentSource, startRune, endRune int64) (domain.TextSelector, error) {
	bodyFile, bodyLen, err := copySourceToBufferedFile(ctx, "", resourcebudget.FromContext(ctx, nil), src, ChunkBytes)
	if err != nil {
		return domain.TextSelector{}, err
	}
	defer bodyFile.Close()
	exactStartByte, exactEndByte, err := locateRuneSpanBytes(ctx, bodyFile, bodyLen, startRune, endRune)
	if err != nil {
		return domain.TextSelector{}, err
	}
	pStart, sEnd, err := selectMinimalUTF8WindowBounds(ctx, bodyFile, bodyLen, exactStartByte, exactEndByte)
	if err != nil {
		return domain.TextSelector{}, err
	}
	readSlice := func(off, n int64) (string, error) {
		if n <= 0 {
			return "", nil
		}
		raw, rErr := io.ReadAll(io.NewSectionReader(bodyFile, off, n))
		if rErr != nil {
			return "", rErr
		}
		return string(raw), nil
	}
	exactStr, err := readSlice(exactStartByte, exactEndByte-exactStartByte)
	if err != nil {
		return domain.TextSelector{}, err
	}
	prefStr, err := readSlice(pStart, exactStartByte-pStart)
	if err != nil {
		return domain.TextSelector{}, err
	}
	suffStr, err := readSlice(exactEndByte, sEnd-exactEndByte)
	if err != nil {
		return domain.TextSelector{}, err
	}
	return domain.TextSelector{
		Exact:  exactStr,
		Prefix: prefStr,
		Suffix: suffStr,
	}, nil
}

type runeSpanLocator struct {
	spanIdx       int
	startRune     int64
	endRune       int64
	startByte     int64
	endByte       int64
	prefStartByte int64
	suffEndByte   int64
	foundStart    bool
	foundEnd      bool
	foundSuff     bool
}

// streamResolveRuneSpansBatch resolves byte offsets and 8-rune surrounding anchor byte
// bounds for all non-overlapping rune spans in a single 64 KiB streaming pass without
// accumulating or retaining any target plaintext in memory.
func streamResolveRuneSpansBatch(ctx context.Context, src contract.ContentSource, queries []runeSpanLocator, anchorRunes int64) error {
	if len(queries) == 0 {
		return nil
	}
	if anchorRunes <= 0 {
		anchorRunes = 8
	}
	buf, bufRel, err := acquireWorkBuffer(ctx, ChunkBytes)
	if err != nil {
		return err
	}
	defer bufRel()

	r, err := src.Open(ctx)
	if err != nil {
		return err
	}
	defer r.Close()

	recentByte := make([]int64, anchorRunes)
	var carry []byte
	var curByte int64
	var curRune int64
	activeIdx := 0
	suffIdx := 0

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rErr := r.Read(buf)
		if n > 0 {
			carry = append(carry, buf[:n]...)
			pos := 0
			for pos < len(carry) {
				if !utf8.FullRune(carry[pos:]) && rErr == nil {
					break
				}
				_, sz := utf8.DecodeRune(carry[pos:])
				for suffIdx < len(queries) && queries[suffIdx].foundEnd && curRune == queries[suffIdx].endRune+anchorRunes {
					queries[suffIdx].suffEndByte = curByte
					queries[suffIdx].foundSuff = true
					suffIdx++
				}
				if activeIdx < len(queries) && !queries[activeIdx].foundStart && curRune == queries[activeIdx].startRune {
					queries[activeIdx].startByte = curByte
					if curRune >= anchorRunes {
						queries[activeIdx].prefStartByte = recentByte[(curRune-anchorRunes)%anchorRunes]
					} else {
						queries[activeIdx].prefStartByte = 0
					}
					queries[activeIdx].foundStart = true
				}
				recentByte[curRune%anchorRunes] = curByte
				curByte += int64(sz)
				curRune++
				if activeIdx < len(queries) && queries[activeIdx].foundStart && curRune == queries[activeIdx].endRune {
					queries[activeIdx].endByte = curByte
					queries[activeIdx].foundEnd = true
					activeIdx++
				}
				pos += sz
				if activeIdx >= len(queries) && suffIdx >= len(queries) {
					return nil
				}
			}
			carry = append(carry[:0], carry[pos:]...)
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return rErr
		}
	}
	for i := range queries {
		if !queries[i].foundStart || !queries[i].foundEnd {
			return errors.New("字符区间越界")
		}
		if !queries[i].foundSuff {
			queries[i].suffEndByte = curByte
			queries[i].foundSuff = true
		}
	}
	return nil
}

func copySourceToBufferedFile(ctx context.Context, scratchDir string, budget *resourcebudget.Budget, src contract.ContentSource, maxMemBuf int) (*resourcebudget.File, int64, error) {
	dir := scratchDir
	if dir == "" {
		dir = os.TempDir()
	}
	f, err := resourcebudget.BufferedTempFileSized(ctx, dir, "selector-", maxMemBuf, 256*resourcebudget.MiB, budget)
	if err != nil {
		return nil, 0, err
	}
	copyBuf, rel, err := acquireWorkBuffer(ctx, ChunkBytes)
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	defer rel()
	r, err := src.Open(ctx)
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	n, err := io.CopyBuffer(f, r, copyBuf)
	_ = r.Close()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, n, nil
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

func matchBufferedFilePattern(
	ctx context.Context,
	haystack *resourcebudget.File,
	haystackSize int64,
	openPref func() io.Reader,
	prefLen int64,
	openExact func() io.Reader,
	exactLen int64,
	openSuff func() io.Reader,
	suffLen int64,
) (patternMatch, error) {
	return matchBufferedFilePatternOpts(ctx, haystack, haystackSize, openPref, prefLen, openExact, exactLen, openSuff, suffLen, true)
}

func matchBufferedFilePatternOpts(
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
) (patternMatch, error) {
	var res patternMatch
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
	if bodyMem, ok := haystack.InMemoryBytes(); ok && size <= int64(ChunkBytes) {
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
			res.count++
			if res.count == 1 {
				exactOff := pos + int(prefLen)
				res.startByte = int64(exactOff)
				res.endByte = res.startByte + exactLen
				if needRunes {
					res.startRune = int64(utf8.RuneCount(bodyMem[:exactOff]))
					res.endRune = res.startRune + int64(utf8.RuneCount(patBuf[int(prefLen):int(prefLen+exactLen)]))
				}
			}
			if res.count >= 2 {
				return res, nil
			}
			searchFrom = pos + 1
		}
		return res, nil
	}

	workBuf, rel, err := acquireWorkBuffer(ctx, 4*ChunkBytes)
	if err != nil {
		return res, err
	}
	defer rel()
	left := workBuf[:ChunkBytes]
	right := workBuf[ChunkBytes : 2*ChunkBytes]

	const base uint64 = 16777619
	var wanted, power uint64
	power = 1
	patReader := bufio.NewReaderSize(openPattern(), ChunkBytes)
	for i := int64(0); i < size; i++ {
		if i%int64(ChunkBytes) == 0 {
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

	incoming := bufio.NewReaderSize(io.NewSectionReader(haystack, 0, haystackSize), ChunkBytes)
	outgoing := bufio.NewReaderSize(io.NewSectionReader(haystack, 0, haystackSize), ChunkBytes)
	var hash uint64
	var firstExactOff int64
	for pos := int64(0); pos < haystackSize; pos++ {
		if pos%int64(ChunkBytes) == 0 {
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
			step := int(min(remain, int64(ChunkBytes)))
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
			res.count++
			if res.count == 1 {
				firstExactOff = offset + prefLen
			}
			if res.count >= 2 {
				return res, nil
			}
		}
	}
	if res.count == 1 {
		res.startByte = firstExactOff
		res.endByte = firstExactOff + exactLen
		if needRunes {
			startR, cErr := countRunesReader(ctx, io.NewSectionReader(haystack, 0, firstExactOff))
			if cErr != nil {
				return res, cErr
			}
			exactR, eErr := countRunesReader(ctx, openExact())
			if eErr != nil {
				return res, eErr
			}
			res.startRune = startR
			res.endRune = startR + exactR
		}
	}
	return res, nil
}

func matchSourcesOnBufferedBody(
	ctx context.Context,
	scratchDir string,
	budget *resourcebudget.Budget,
	bodyFile *resourcebudget.File,
	bodyLen int64,
	prefSrc, exactSrc, suffSrc contract.ContentSource,
) (patternMatch, error) {
	return matchSourcesOnBufferedBodyOpts(ctx, scratchDir, budget, bodyFile, bodyLen, prefSrc, exactSrc, suffSrc, true)
}

func matchSourcesOnBufferedBodyOpts(
	ctx context.Context,
	scratchDir string,
	budget *resourcebudget.Budget,
	bodyFile *resourcebudget.File,
	bodyLen int64,
	prefSrc, exactSrc, suffSrc contract.ContentSource,
	needRunes bool,
) (patternMatch, error) {
	prefFile, prefLen, err := copySourceToBufferedFile(ctx, scratchDir, budget, prefSrc, 8192)
	if err != nil {
		return patternMatch{}, err
	}
	defer prefFile.Close()
	exactFile, exactLen, err := copySourceToBufferedFile(ctx, scratchDir, budget, exactSrc, 8192)
	if err != nil {
		return patternMatch{}, err
	}
	defer exactFile.Close()
	suffFile, suffLen, err := copySourceToBufferedFile(ctx, scratchDir, budget, suffSrc, 8192)
	if err != nil {
		return patternMatch{}, err
	}
	defer suffFile.Close()
	return matchBufferedFilePatternOpts(
		ctx,
		bodyFile,
		bodyLen,
		func() io.Reader { return io.NewSectionReader(prefFile, 0, prefLen) },
		prefLen,
		func() io.Reader { return io.NewSectionReader(exactFile, 0, exactLen) },
		exactLen,
		func() io.Reader { return io.NewSectionReader(suffFile, 0, suffLen) },
		suffLen,
		needRunes,
	)
}

func streamMatchSources(
	ctx context.Context,
	scratchDir string,
	budget *resourcebudget.Budget,
	haystackSrc contract.ContentSource,
	prefSrc, exactSrc, suffSrc contract.ContentSource,
) (patternMatch, error) {
	bodyFile, bodyLen, err := copySourceToBufferedFile(ctx, scratchDir, budget, haystackSrc, ChunkBytes)
	if err != nil {
		return patternMatch{}, err
	}
	defer bodyFile.Close()
	return matchSourcesOnBufferedBody(ctx, scratchDir, budget, bodyFile, bodyLen, prefSrc, exactSrc, suffSrc)
}

func writeSmallJSONValue(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func stringNodeHasBytes(ctx context.Context, n streamjson.Node) (bool, error) {
	if n.Kind != '"' {
		return false, nil
	}
	r, err := n.Open(ctx)
	if err != nil {
		return false, err
	}
	var probe [1]byte
	readN, rErr := r.Read(probe[:])
	_ = r.Close()
	if rErr != nil && rErr != io.EOF {
		return false, rErr
	}
	return readN > 0, nil
}

// RewriteDetailsStreamForSplices streams part=1 details JSON and surviving ExplicitLink
// index records through bounded scratch files without imposing any metadata size cap or
// retaining []ExplicitLink / selector exact text in memory:
//   - contexts and source are copied verbatim in 64 KiB chunks;
//   - dropOnOverlap=true (span_redact): relations whose selector overlaps any edit are dropped;
//   - dropOnOverlap=false (update.patches): overlapping selector returns an explicit error;
//   - surviving relations with selectors shift by cumulative deltaRune and stream-write a
//     minimal unambiguous {exact, prefix, suffix} from newContent without a 256 KiB cap.
func RewriteDetailsStreamForSplices(
	ctx context.Context,
	scratchDir string,
	budget *resourcebudget.Budget,
	selfID string,
	oldContent contract.ContentSource,
	newContent contract.ContentSource,
	oldDetails io.Reader,
	splices []byteSplice,
	dropOnOverlap bool,
) (*streamjson.Document, *ExplicitLinkStream, error) {
	if scratchDir == "" {
		scratchDir = os.TempDir()
	}
	if budget == nil {
		var err error
		budget, err = resourcebudget.New(4*resourcebudget.MiB, 0)
		if err != nil {
			return nil, nil, err
		}
	}
	oldDoc, err := streamjson.Parse(ctx, scratchDir, &defaultNullReader{src: oldDetails}, budget, 256*resourcebudget.MiB)
	if err != nil {
		return nil, nil, err
	}
	defer oldDoc.Close()

	root := oldDoc.Root()
	var contextsNode, relationsNode, sourceNode streamjson.Node
	var hasContexts, hasRelations, hasSource bool
	if root.Kind != 'n' {
		if root.Kind != '{' {
			return nil, nil, errors.New("资产详情必须为对象")
		}
		if contextsNode, hasContexts, err = root.Field("contexts"); err != nil {
			return nil, nil, err
		}
		if relationsNode, hasRelations, err = root.Field("explicit_relations"); err != nil {
			return nil, nil, err
		}
		if sourceNode, hasSource, err = root.Field("source"); err != nil {
			return nil, nil, err
		}
	}

	linkStream, err := NewExplicitLinkStream(ctx, scratchDir, budget)
	if err != nil {
		return nil, nil, err
	}
	var oldBodyFile, newBodyFile *resourcebudget.File
	var oldBodyLen, newBodyLen int64
	defer func() {
		if oldBodyFile != nil {
			_ = oldBodyFile.Close()
		}
		if newBodyFile != nil {
			_ = newBodyFile.Close()
		}
	}()
	ensureOldBody := func() error {
		if oldBodyFile != nil {
			return nil
		}
		var bErr error
		oldBodyFile, oldBodyLen, bErr = copySourceToBufferedFile(ctx, scratchDir, budget, oldContent, ChunkBytes)
		return bErr
	}
	ensureNewBody := func() error {
		if newBodyFile != nil {
			return nil
		}
		var bErr error
		newBodyFile, newBodyLen, bErr = copySourceToBufferedFile(ctx, scratchDir, budget, newContent, ChunkBytes)
		return bErr
	}

	newDoc, err := streamjson.Build(ctx, scratchDir, budget, 256*resourcebudget.MiB, func(w io.Writer) error {
		if _, err := io.WriteString(w, "{"); err != nil {
			return err
		}
		first := true
		if hasContexts && contextsNode.Kind == '[' && contextsNode.Count > 0 {
			if _, err := io.WriteString(w, `"contexts":`); err != nil {
				return err
			}
			if err := contextsNode.Copy(w); err != nil {
				return err
			}
			first = false
		}
		if hasRelations && relationsNode.Kind == '[' && relationsNode.Count > 0 {
			cursor := relationsNode.Children()
			wroteHeader := false
			var ord int64
			for {
				item, cErr := cursor.Next()
				if cErr == io.EOF {
					break
				}
				if cErr != nil {
					return cErr
				}
				typNode, ok, fErr := item.Field("type")
				if fErr != nil || !ok {
					return errors.New("关系缺少类型")
				}
				relType, sErr := typNode.String(256)
				if sErr != nil {
					return sErr
				}
				relType = strings.TrimSpace(relType)
				tgtNode, ok, fErr := item.Field("target_id")
				if fErr != nil || !ok {
					return errors.New("关系缺少目标")
				}
				target, sErr := tgtNode.String(512)
				if sErr != nil {
					return sErr
				}
				target = strings.TrimSpace(target)
				if target == "$self" {
					target = selfID
				}
				qualifies := relType == "qualifies"

				selNode, hasSel, fErr := item.Field("selector")
				if fErr != nil {
					return fErr
				}
				hasExact := false
				var exactNode streamjson.Node
				if hasSel && selNode.Kind == '{' {
					exactNode, hasExact, fErr = selNode.Field("exact")
					if fErr != nil {
						return fErr
					}
					if hasExact {
						hasExact, fErr = stringNodeHasBytes(ctx, exactNode)
						if fErr != nil {
							return fErr
						}
					}
				}

				writeRelPrefix := func() error {
					if !wroteHeader {
						if !first {
							if _, e := io.WriteString(w, ","); e != nil {
								return e
							}
						}
						first = false
						wroteHeader = true
						if _, e := io.WriteString(w, `"explicit_relations":[`); e != nil {
							return e
						}
						return nil
					}
					_, e := io.WriteString(w, ",")
					return e
				}

				if !hasExact {
					if e := writeRelPrefix(); e != nil {
						return e
					}
					if _, e := io.WriteString(w, `{"type":`); e != nil {
						return e
					}
					if e := writeSmallJSONValue(w, relType); e != nil {
						return e
					}
					if _, e := io.WriteString(w, `,"target_id":`); e != nil {
						return e
					}
					if e := writeSmallJSONValue(w, target); e != nil {
						return e
					}
					if _, e := io.WriteString(w, "}"); e != nil {
						return e
					}
					if e := linkStream.Append(ctx, ExplicitLink{
						Ordinal:   ord,
						Target:    target,
						Type:      relType,
						Qualifies: qualifies,
					}); e != nil {
						return e
					}
					ord++
					continue
				}

				var prefSrc, suffSrc contract.ContentSource = StringSource(""), StringSource("")
				hasPrefBytes, hasSuffBytes := false, false
				if pNode, pOK, pErr := selNode.Field("prefix"); pErr != nil {
					return pErr
				} else if pOK && pNode.Kind == '"' {
					if hasPrefBytes, pErr = stringNodeHasBytes(ctx, pNode); pErr != nil {
						return pErr
					}
					if hasPrefBytes {
						prefSrc = pNode
					}
				}
				if sNode, sOK, sErr := selNode.Field("suffix"); sErr != nil {
					return sErr
				} else if sOK && sNode.Kind == '"' {
					if hasSuffBytes, sErr = stringNodeHasBytes(ctx, sNode); sErr != nil {
						return sErr
					}
					if hasSuffBytes {
						suffSrc = sNode
					}
				}

				if e := ensureOldBody(); e != nil {
					return e
				}
				m, mErr := matchSourcesOnBufferedBody(ctx, scratchDir, budget, oldBodyFile, oldBodyLen, prefSrc, exactNode, suffSrc)
				if mErr != nil {
					return mErr
				}
				if m.count != 1 {
					if dropOnOverlap {
						continue
					}
					return errors.New("既有明确关系定位与原正文失配，请显式传入更新后的明确关系")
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
					return errors.New("局部修订区间与既有明确说明定位重叠，请同步更新 explicit_relations")
				}
				newStart := m.startRune + deltaRune
				newEnd := m.endRune + deltaRune
				if e := ensureNewBody(); e != nil {
					return e
				}
				exactStartByte, exactEndByte, bErr := locateRuneSpanBytes(ctx, newBodyFile, newBodyLen, newStart, newEnd)
				if bErr != nil {
					return bErr
				}
				mKeep, kErr := matchSourcesOnBufferedBodyOpts(ctx, scratchDir, budget, newBodyFile, newBodyLen, prefSrc, exactNode, suffSrc, false)
				if kErr != nil {
					return kErr
				}
				keepAccepted := mKeep.count == 1 && mKeep.startByte == exactStartByte && mKeep.endByte == exactEndByte

				if e := writeRelPrefix(); e != nil {
					return e
				}
				if _, e := io.WriteString(w, `{"type":`); e != nil {
					return e
				}
				if e := writeSmallJSONValue(w, relType); e != nil {
					return e
				}
				if _, e := io.WriteString(w, `,"target_id":`); e != nil {
					return e
				}
				if e := writeSmallJSONValue(w, target); e != nil {
					return e
				}
				if _, e := io.WriteString(w, `,"selector":`); e != nil {
					return e
				}
				if keepAccepted {
					if e := writePreservedSelectorSourcesStreamJSON(ctx, w, newBodyFile, exactStartByte, exactEndByte, hasPrefBytes, prefSrc, hasSuffBytes, suffSrc); e != nil {
						return e
					}
				} else {
					if e := writeMinimalSelectorAtBytesStreamJSON(ctx, w, newBodyFile, newBodyLen, exactStartByte, exactEndByte); e != nil {
						return e
					}
				}
				if _, e := io.WriteString(w, "}"); e != nil {
					return e
				}
				if e := linkStream.Append(ctx, ExplicitLink{
					Ordinal:   ord,
					Target:    target,
					Type:      relType,
					Qualifies: qualifies,
					StartRune: newStart,
					EndRune:   newEnd,
				}); e != nil {
					return e
				}
				ord++
			}
			if wroteHeader {
				if _, err := io.WriteString(w, "]"); err != nil {
					return err
				}
			}
		}
		if !first {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		if _, err := io.WriteString(w, `"source":`); err != nil {
			return err
		}
		if hasSource && sourceNode.Kind == '{' {
			if err := sourceNode.Copy(w); err != nil {
				return err
			}
		} else {
			if _, err := io.WriteString(w, "{}"); err != nil {
				return err
			}
		}
		_, err := io.WriteString(w, "}")
		return err
	})
	if err != nil {
		_ = linkStream.Close()
		return nil, nil, err
	}
	if err := linkStream.Reset(); err != nil {
		_ = newDoc.Close()
		_ = linkStream.Close()
		return nil, nil, err
	}
	return newDoc, linkStream, nil
}

func resolveSpanRedactSplices(ctx context.Context, src contract.ContentSource, spans []contract.PurgeSpan) ([]byteSplice, error) {
	if len(spans) == 0 || len(spans) > 64 {
		return nil, errors.New("单条资产局部脱敏区间数量须在 1 至 64 之间")
	}
	out := make([]byteSplice, 0, len(spans))
	var runeQueries []runeSpanLocator
	for idx, sp := range spans {
		if err := validateRedactReplacement(sp.Replacement); err != nil {
			return nil, err
		}
		hasSel := sp.Selector != nil && sp.Selector.Exact != ""
		hasRange := sp.StartRune != nil || sp.EndRune != nil
		if hasSel == hasRange {
			return nil, errors.New("每处局部脱敏须且仅须指定 selector 或 start_rune/end_rune 之一")
		}
		if hasSel {
			replBytes := []byte(sp.Replacement)
			replRunes := int64(utf8.RuneCountInString(sp.Replacement))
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
				spanIdx:     idx,
				replacement: replBytes,
				replRunes:   replRunes,
			})
		} else {
			if sp.StartRune == nil || sp.EndRune == nil {
				return nil, errors.New("字符区间须同时提供 start_rune 与 end_rune")
			}
			sr, er := int64(*sp.StartRune), int64(*sp.EndRune)
			if sr < 0 || er <= sr {
				return nil, errors.New("字符区间无效")
			}
			runeQueries = append(runeQueries, runeSpanLocator{
				spanIdx:   idx,
				startRune: sr,
				endRune:   er,
			})
		}
	}
	if len(runeQueries) > 0 {
		sort.Slice(runeQueries, func(i, j int) bool { return runeQueries[i].startRune < runeQueries[j].startRune })
		for i := 1; i < len(runeQueries); i++ {
			if runeQueries[i].startRune < runeQueries[i-1].endRune {
				return nil, errors.New("局部脱敏区间存在重叠")
			}
		}
		if err := streamResolveRuneSpansBatch(ctx, src, runeQueries, 8); err != nil {
			return nil, err
		}
		for _, rq := range runeQueries {
			if rq.endByte <= rq.startByte {
				return nil, errors.New("局部脱敏目标不能为空")
			}
			replStr := spans[rq.spanIdx].Replacement
			out = append(out, byteSplice{
				startByte:     rq.startByte,
				endByte:       rq.endByte,
				startRune:     rq.startRune,
				endRune:       rq.endRune,
				prefStartByte: rq.prefStartByte,
				suffEndByte:   rq.suffEndByte,
				spanIdx:       rq.spanIdx,
				replacement:   []byte(replStr),
				replRunes:     int64(utf8.RuneCountInString(replStr)),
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
					if err := cascadeOutgoingQualifiersFromSubqueryTx(ctx, tx, id, "SELECT ? AS payload WHERE ? <> ''", []any{curPayload, curPayload}, false); err != nil {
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
					if err := cascadeOutgoingQualifiersFromSubqueryTx(ctx, tx, id, "SELECT ? AS payload WHERE ? <> ''", []any{curPayload, curPayload}, false); err != nil {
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

func cascadeOutgoingQualifiersFromSubqueryTx(ctx context.Context, tx *sql.Tx, sourceID string, payloadSubquery string, payloadArgs []any, isPurge bool) error {
	forgetLiteral := "0"
	if isPurge {
		forgetLiteral = "1"
	}
	distinctTargetsSQL := `SELECT DISTINCT l.target AS id
 FROM (` + payloadSubquery + `) s
 CROSS JOIN explicit_links l ON l.payload=s.payload
 WHERE l.qualifies=1 AND l.target<>?`
	args := make([]any, 0, len(payloadArgs)+1)
	args = append(args, payloadArgs...)
	args = append(args, sourceID)

	if _, e := tx.ExecContext(ctx, `INSERT INTO source_epochs(id,revision)
 SELECT id,1 FROM (`+distinctTargetsSQL+`) WHERE true
 ON CONFLICT(id) DO UPDATE SET revision=source_epochs.revision+1`, args...); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor)
 SELECT id,0,'',`+forgetLiteral+`,0 FROM (`+distinctTargetsSQL+`)`, args...); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO semantic_jobs(asset,revision,reason)
 SELECT a.id,a.revision,'qualifier_changed'
 FROM (`+distinctTargetsSQL+`) q
 JOIN live_assets a ON a.id=q.id
 WHERE true
 ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,reason=excluded.reason`, args...); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `UPDATE organization_execution
 SET request_id='',token='',expires=0,attempts=0,tokens_used=0,uncertain_state=0,last_block_reason='',covered_end_rune=0
 WHERE asset IN (`+distinctTargetsSQL+`)`, args...); e != nil {
		return e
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
	const receiptBatchSize = 64
	type receiptRow struct {
		system, principal, id string
		raw                   []byte
	}
	type receiptUpdate struct {
		system, principal, id string
		results               []byte
	}
	var cursorSys, cursorPrin, cursorID string
	hasCursor := false
	for {
		batch := make([]receiptRow, 0, receiptBatchSize)
		var rows *sql.Rows
		var err error
		if !hasCursor {
			rows, err = tx.QueryContext(ctx, "SELECT system,principal,id,results FROM operation_receipts WHERE kind NOT IN ('curate','purge') ORDER BY system,principal,id LIMIT ?", receiptBatchSize)
		} else {
			rows, err = tx.QueryContext(ctx, "SELECT system,principal,id,results FROM operation_receipts WHERE kind NOT IN ('curate','purge') AND (system,principal,id) > (?,?,?) ORDER BY system,principal,id LIMIT ?", cursorSys, cursorPrin, cursorID, receiptBatchSize)
		}
		if err != nil {
			return err
		}
		for rows.Next() {
			var r receiptRow
			if sErr := rows.Scan(&r.system, &r.principal, &r.id, &r.raw); sErr != nil {
				rows.Close()
				return sErr
			}
			batch = append(batch, r)
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return rErr
		}
		rows.Close()
		if len(batch) == 0 {
			break
		}
		last := batch[len(batch)-1]
		cursorSys, cursorPrin, cursorID, hasCursor = last.system, last.principal, last.id, true

		var updates []receiptUpdate
		for _, r := range batch {
			var outcomes []contract.MutationOutcome
			if json.Unmarshal(r.raw, &outcomes) != nil {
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
					return mErr
				}
				updates = append(updates, receiptUpdate{system: r.system, principal: r.principal, id: r.id, results: enc})
			}
		}
		for _, u := range updates {
			if _, e := tx.ExecContext(ctx, "UPDATE operation_receipts SET results=? WHERE system=? AND principal=? AND id=?", u.results, u.system, u.principal, u.id); e != nil {
				return e
			}
		}
		if len(batch) < receiptBatchSize {
			break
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
			newDetailsDoc, newLinks, err := RewriteDetailsStreamForSplices(ctx, s.directory, activeBudget, t.ID, curContentSrc, redactedCurContent, detRC, curSplices, true)
			_ = detRC.Close()
			if err != nil {
				return contract.PurgeReceipt{}, err
			}
			closeCurWork := func() {
				if newDetailsDoc != nil {
					_ = newDetailsDoc.Close()
					newDetailsDoc = nil
				}
				if newLinks != nil {
					_ = newLinks.Close()
					newLinks = nil
				}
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
				origFile, origSize, oFileErr := copySourceToBufferedFile(ctx, s.directory, activeBudget, origContentSrc, ChunkBytes)
				if oFileErr != nil {
					closeCurWork()
					return contract.PurgeReceipt{}, oFileErr
				}
				var curFile *resourcebudget.File
				for _, sp := range curSplices {
					if t.Spans[sp.spanIdx].Selector == nil {
						var cFileErr error
						curFile, _, cFileErr = copySourceToBufferedFile(ctx, s.directory, activeBudget, curContentSrc, ChunkBytes)
						if cFileErr != nil {
							_ = origFile.Close()
							closeCurWork()
							return contract.PurgeReceipt{}, cFileErr
						}
						break
					}
				}
				closeOrigWork := func() {
					if curFile != nil {
						_ = curFile.Close()
						curFile = nil
					}
					if origFile != nil {
						_ = origFile.Close()
						origFile = nil
					}
				}

				var origSplices []byteSplice
				emptyReader := func() io.Reader { return strings.NewReader("") }
				for _, sp := range curSplices {
					var openPref, openExact, openSuff func() io.Reader
					var prefLen, exactLen, suffLen int64
					if sel := t.Spans[sp.spanIdx].Selector; sel != nil {
						prefStr, exactStr, suffStr := sel.Prefix, sel.Exact, sel.Suffix
						prefLen, exactLen, suffLen = int64(len(prefStr)), int64(len(exactStr)), int64(len(suffStr))
						openPref = func() io.Reader { return strings.NewReader(prefStr) }
						openExact = func() io.Reader { return strings.NewReader(exactStr) }
						openSuff = func() io.Reader { return strings.NewReader(suffStr) }
					} else {
						prefStart, exactStart, exactEnd, suffEnd := sp.prefStartByte, sp.startByte, sp.endByte, sp.suffEndByte
						prefLen = exactStart - prefStart
						exactLen = exactEnd - exactStart
						suffLen = suffEnd - exactEnd
						openPref = func() io.Reader { return io.NewSectionReader(curFile, prefStart, prefLen) }
						openExact = func() io.Reader { return io.NewSectionReader(curFile, exactStart, exactLen) }
						openSuff = func() io.Reader { return io.NewSectionReader(curFile, exactEnd, suffLen) }
					}

					mAnchor, mErr := matchBufferedFilePattern(ctx, origFile, origSize, openPref, prefLen, openExact, exactLen, openSuff, suffLen)
					if mErr != nil {
						closeOrigWork()
						closeCurWork()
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
						})
						continue
					}
					mBare, bErr := matchBufferedFilePattern(ctx, origFile, origSize, emptyReader, 0, openExact, exactLen, emptyReader, 0)
					if bErr != nil {
						closeOrigWork()
						closeCurWork()
						return contract.PurgeReceipt{}, bErr
					}
					if mBare.count > 0 {
						closeOrigWork()
						closeCurWork()
						return contract.PurgeReceipt{}, errors.New("历史留存原件仍含待抹除敏感串但邻文已变化或存在多处同串歧义，请先执行 scope=\"history\" 清零历史原件（或改用 scope=\"asset\"）后再局部脱敏")
					}
				}
				closeOrigWork()

				if len(origSplices) > 0 {
					sort.Slice(origSplices, func(i, j int) bool { return origSplices[i].startRune < origSplices[j].startRune })
					for i := 1; i < len(origSplices); i++ {
						if origSplices[i].startRune < origSplices[i-1].endRune {
							closeCurWork()
							return contract.PurgeReceipt{}, errors.New("历史原件中待脱敏定位重叠，请先执行 scope=\"history\" 清零历史原件")
						}
					}
					redactedOrigContent := splicedContentSource{base: origContentSrc, splices: origSplices}
					_, origDetRC, oErr := s.OpenOriginalScope(ctx, t.ID, true, true)
					if oErr != nil {
						closeCurWork()
						return contract.PurgeReceipt{}, oErr
					}
					newOrigDetailsDoc, newOrigLinks, wErr := RewriteDetailsStreamForSplices(ctx, s.directory, activeBudget, t.ID, origContentSrc, redactedOrigContent, origDetRC, origSplices, true)
					_ = origDetRC.Close()
					if wErr != nil {
						closeCurWork()
						return contract.PurgeReceipt{}, wErr
					}
					stagedOrig, sErr := s.StageForAsset(ctx, stageKey, t.ID, srcEpoch, redactedOrigContent, streamjson.RawSource{Node: newOrigDetailsDoc.Root()})
					_ = newOrigDetailsDoc.Close()
					if sErr != nil {
						_ = newOrigLinks.Close()
						closeCurWork()
						return contract.PurgeReceipt{}, sErr
					}
					ps.replaceOriginal = true
					ps.stagedOriginal = stagedOrig
					lErr := s.StageLinksStream(ctx, stagedOrig, newOrigLinks)
					_ = newOrigLinks.Close()
					if lErr != nil {
						closeCurWork()
						return contract.PurgeReceipt{}, lErr
					}
				}
			}

			stagedCur, err := s.StageForAsset(ctx, stageKey, t.ID, srcEpoch, redactedCurContent, streamjson.RawSource{Node: newDetailsDoc.Root()})
			_ = newDetailsDoc.Close()
			newDetailsDoc = nil
			if err != nil {
				closeCurWork()
				return contract.PurgeReceipt{}, err
			}
			ps.stagedCurrent = stagedCur
			lErr := s.StageLinksStream(ctx, stagedCur, newLinks)
			closeCurWork()
			if lErr != nil {
				return contract.PurgeReceipt{}, lErr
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
					const assetPayloadsSQL = `SELECT payload FROM (
 SELECT ? AS payload WHERE ?<>''
 UNION
 SELECT ? AS payload WHERE ?<>''
 UNION
 SELECT id AS payload FROM payloads WHERE asset_id=?
 UNION
 SELECT payload FROM reclaim_jobs WHERE asset_id=?
) WHERE payload<>''`
					assetPayloadArgs := []any{vt.curPayload, vt.curPayload, vt.origPayload, vt.origPayload, vt.id, vt.id}
					if err := cascadeOutgoingQualifiersFromSubqueryTx(ctx, tx, vt.id, assetPayloadsSQL, assetPayloadArgs, true); err != nil {
						return err
					}
					scrubArgs := append([]any{opID}, assetPayloadArgs...)
					if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO scrub_payloads(operation,payload,reason) SELECT ?,payload,'purge_asset' FROM ("+assetPayloadsSQL+")", scrubArgs...); e != nil {
						return e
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
					const histPayloadsSQL = `SELECT payload FROM (
 SELECT ? AS payload WHERE ?<>''
 UNION
 SELECT id AS payload FROM payloads WHERE asset_id=?
 UNION
 SELECT payload FROM reclaim_jobs WHERE asset_id=?
) WHERE payload<>'' AND payload<>?`
					histPayloadArgs := []any{vt.origPayload, vt.origPayload, vt.id, vt.id, vt.curPayload}
					// Cascade only historical-only outgoing qualifies -> B_old that no longer exist on vt.curPayload (§4.2.4 #1 ②).
					if err := cascadeHistoricalOnlyQualifiersFromSubqueryTx(ctx, tx, vt.id, vt.curPayload, histPayloadsSQL, histPayloadArgs); err != nil {
						return err
					}
					scrubArgs := append([]any{opID}, histPayloadArgs...)
					if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO scrub_payloads(operation,payload,reason) SELECT ?,payload,'purge_history' FROM ("+histPayloadsSQL+")", scrubArgs...); e != nil {
						return e
					}
					if _, e := tx.ExecContext(ctx, "DELETE FROM asset_originals WHERE asset=?", vt.id); e != nil {
						return e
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
					origToScrub := ""
					if ps.replaceOriginal {
						origToScrub = vt.origPayload
					}
					const redactScrubSQL = `SELECT payload FROM (
 SELECT ? AS payload WHERE ?<>''
 UNION
 SELECT ? AS payload WHERE ?<>''
 UNION
 SELECT id AS payload FROM payloads WHERE asset_id=?
 UNION
 SELECT payload FROM reclaim_jobs WHERE asset_id=?
) WHERE payload<>'' AND payload<>? AND payload<>?`
					redactScrubArgs := []any{vt.curPayload, vt.curPayload, origToScrub, origToScrub, vt.id, vt.id, ps.stagedCurrent.ID, keepOrigPayload}
					redactCascadeSQL := redactScrubSQL + " UNION SELECT ? AS payload WHERE ?<>''"
					redactCascadeArgs := append(append([]any(nil), redactScrubArgs...), ps.stagedCurrent.ID, ps.stagedCurrent.ID)
					if err := cascadeOutgoingQualifiersFromSubqueryTx(ctx, tx, vt.id, redactCascadeSQL, redactCascadeArgs, true); err != nil {
						return err
					}
					scrubArgs := append([]any{opID}, redactScrubArgs...)
					if _, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO scrub_payloads(operation,payload,reason) SELECT ?,payload,'purge_span_redact' FROM ("+redactScrubSQL+")", scrubArgs...); e != nil {
						return e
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

func cascadeHistoricalOnlyQualifiersFromSubqueryTx(ctx context.Context, tx *sql.Tx, sourceID, curPayload string, histSubquery string, histArgs []any) error {
	distinctOldTargetsSQL := `SELECT DISTINCT l.target AS id
 FROM (` + histSubquery + `) s
 CROSS JOIN explicit_links l ON l.payload=s.payload
 WHERE l.qualifies=1 AND l.target<>?
   AND NOT EXISTS(SELECT 1 FROM explicit_links cur WHERE cur.payload=? AND cur.qualifies=1 AND cur.target=l.target)`
	args := make([]any, 0, len(histArgs)+2)
	args = append(args, histArgs...)
	args = append(args, sourceID, curPayload)

	if _, e := tx.ExecContext(ctx, `INSERT INTO source_epochs(id,revision)
 SELECT id,1 FROM (`+distinctOldTargetsSQL+`) WHERE true
 ON CONFLICT(id) DO UPDATE SET revision=source_epochs.revision+1`, args...); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `INSERT OR IGNORE INTO invalidation_jobs(asset,revision,snapshot,forget,cursor)
 SELECT id,0,'',1,0 FROM (`+distinctOldTargetsSQL+`)`, args...); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO semantic_jobs(asset,revision,reason)
 SELECT a.id,a.revision,'qualifier_changed'
 FROM (`+distinctOldTargetsSQL+`) q
 JOIN live_assets a ON a.id=q.id
 WHERE true
 ON CONFLICT(asset) DO UPDATE SET revision=excluded.revision,reason=excluded.reason`, args...); e != nil {
		return e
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

type purgeScanKey struct {
	startedAt int64
	id        string
	valid     bool
}

func comparePurgeScanKey(a, b purgeScanKey) int {
	if !a.valid && !b.valid {
		return 0
	}
	if !a.valid {
		return -1
	}
	if !b.valid {
		return 1
	}
	if a.startedAt != b.startedAt {
		if a.startedAt < b.startedAt {
			return -1
		}
		return 1
	}
	return strings.Compare(a.id, b.id)
}

const purgeFinishBatchSize = 32
const purgeFinishBudgetBytes = 128 * 1024

func (s *Store) finishPurge(ctx context.Context) (bool, error) {
	if budget := resourcebudget.FromContext(ctx, s.budget); budget != nil {
		var rel func()
		var bErr error
		if ctx.Value(foregroundKey{}) == s {
			rel, bErr = budget.Acquire(ctx, purgeFinishBudgetBytes, false)
		} else {
			rel, bErr = budget.AcquireBackground(ctx, purgeFinishBudgetBytes)
		}
		if bErr != nil {
			return false, bErr
		}
		defer rel()
	}

	type cleaningOp struct {
		id              string
		startedAt       int64
		barrierDelEpoch uint64
		targets         []string
	}

	if !s.purgeSweepActive {
		s.purgeSweepActive = true
		s.purgeSweepOrigin = s.purgeCursor
		s.purgeSweepWrapped = false
		s.purgeSweepSawBlocked = false
	}
	savedCursor := s.purgeCursor
	savedOrigin := s.purgeSweepOrigin
	savedWrapped := s.purgeSweepWrapped
	savedSawBlocked := s.purgeSweepSawBlocked
	restoreSweepState := func() {
		s.purgeCursor = savedCursor
		s.purgeSweepOrigin = savedOrigin
		s.purgeSweepWrapped = savedWrapped
		s.purgeSweepSawBlocked = savedSawBlocked
		s.purgeSweepActive = true
	}

	readCleaningPage := func(after purgeScanKey) ([]cleaningOp, error) {
		page := make([]cleaningOp, 0, purgeFinishBatchSize)
		err := s.view(ctx, func(q queryer) error {
			var rows *sql.Rows
			var qErr error
			if !after.valid {
				rows, qErr = q.QueryContext(ctx, "SELECT id,started_at,barrier_del_epoch FROM purge_operations WHERE state='cleaning' ORDER BY started_at,id LIMIT ?", purgeFinishBatchSize)
			} else {
				rows, qErr = q.QueryContext(ctx, "SELECT id,started_at,barrier_del_epoch FROM purge_operations WHERE state='cleaning' AND (started_at,id) > (?,?) ORDER BY started_at,id LIMIT ?", after.startedAt, after.id, purgeFinishBatchSize)
			}
			if qErr != nil {
				return qErr
			}
			for rows.Next() {
				var item cleaningOp
				if sErr := rows.Scan(&item.id, &item.startedAt, &item.barrierDelEpoch); sErr != nil {
					rows.Close()
					return sErr
				}
				page = append(page, item)
			}
			if rErr := rows.Err(); rErr != nil {
				rows.Close()
				return rErr
			}
			rows.Close()
			for i := range page {
				tRows, tErr := q.QueryContext(ctx, "SELECT asset FROM purge_targets WHERE operation=? ORDER BY asset", page[i].id)
				if tErr != nil {
					return tErr
				}
				for tRows.Next() {
					var aid string
					if sErr := tRows.Scan(&aid); sErr != nil {
						tRows.Close()
						return sErr
					}
					page[i].targets = append(page[i].targets, aid)
				}
				if rErr := tRows.Err(); rErr != nil {
					tRows.Close()
					return rErr
				}
				tRows.Close()
			}
			return nil
		})
		return page, err
	}

	ops, e := readCleaningPage(s.purgeCursor)
	if e != nil {
		restoreSweepState()
		return false, e
	}
	if len(ops) == 0 {
		if !s.purgeCursor.valid {
			s.purgeSweepActive = false
			s.readerMu.Lock()
			s.purgeRetryPending = false
			s.readerMu.Unlock()
			return false, nil
		}
		s.purgeCursor = purgeScanKey{}
		s.purgeSweepWrapped = true
		if !s.purgeSweepOrigin.valid {
			sawBlocked := s.purgeSweepSawBlocked
			s.purgeSweepActive = false
			s.readerMu.Lock()
			s.purgeRetryPending = sawBlocked
			s.readerMu.Unlock()
			return false, nil
		}
		ops, e = readCleaningPage(purgeScanKey{})
		if e != nil {
			restoreSweepState()
			return false, e
		}
		if len(ops) == 0 {
			s.purgeSweepActive = false
			s.readerMu.Lock()
			s.purgeRetryPending = false
			s.readerMu.Unlock()
			return false, nil
		}
	}

	last := ops[len(ops)-1]
	lastKey := purgeScanKey{startedAt: last.startedAt, id: last.id, valid: true}
	completedFullSweep := false
	if len(ops) < purgeFinishBatchSize {
		s.purgeCursor = purgeScanKey{}
		s.purgeSweepWrapped = true
		if !s.purgeSweepOrigin.valid || comparePurgeScanKey(lastKey, s.purgeSweepOrigin) >= 0 {
			completedFullSweep = true
		}
	} else {
		s.purgeCursor = lastKey
		if s.purgeSweepWrapped && comparePurgeScanKey(lastKey, s.purgeSweepOrigin) >= 0 {
			completedFullSweep = true
		}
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
		restoreSweepState()
		return false, e
	}
	if anySQLPending {
		restoreSweepState()
		return true, nil
	}

	if err := s.runRelatedCleanup(); err != nil {
		restoreSweepState()
		return false, err
	}
	if more, e := s.cleanCopies(ctx, true); e != nil || more {
		restoreSweepState()
		return more, e
	}
	var hasCopies bool
	if e = s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM controlled_copies)").Scan(&hasCopies)
	}); e != nil || hasCopies {
		restoreSweepState()
		if hasCopies {
			s.purgeSweepActive = false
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
			restoreSweepState()
			return false, wErr
		}
		if blockedWS || s.hasBlockingDeliveryLease(now, item.barrierDelEpoch, item.targets) {
			hasBlockedCandidate = true
			continue
		}
		hasReadyCandidate = true
	}
	if hasBlockedCandidate {
		s.purgeSweepSawBlocked = true
	}
	if !hasReadyCandidate {
		if completedFullSweep {
			sawBlocked := s.purgeSweepSawBlocked
			s.purgeSweepActive = false
			s.readerMu.Lock()
			s.purgeRetryPending = sawBlocked
			s.readerMu.Unlock()
			return false, nil
		}
		return true, nil
	}

	s.cancelReaders()
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		restoreSweepState()
		return false, errors.New("存储已关闭")
	}
	if e = s.writeMu.acquire(ctx, controlWork); e != nil {
		s.mu.RUnlock()
		restoreSweepState()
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
		restoreSweepState()
		return false, e
	}
	if !ok {
		restoreSweepState()
		s.purgeSweepActive = false
		return false, nil
	}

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
		}
		return nil
	})
	if e != nil {
		restoreSweepState()
		return false, e
	}
	if remainingBlocked {
		s.purgeSweepSawBlocked = true
	}
	if completedFullSweep {
		sawBlocked := s.purgeSweepSawBlocked
		s.purgeSweepActive = false
		s.readerMu.Lock()
		s.purgeRetryPending = sawBlocked
		s.readerMu.Unlock()
		return false, nil
	}
	return true, nil
}
