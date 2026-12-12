package boundedstore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

// RuneInterval describes text actually submitted by this update, in the new revision.
type RuneInterval struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type patchFile struct {
	f    *resourcebudget.File
	size int64
}

func (p patchFile) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(io.NewSectionReader(p.f, 0, p.size)), nil
}

type PatchedText struct {
	original, updated patchFile
	splices           []byteSplice
	Ranges            []RuneInterval
}

func (p *PatchedText) Open(ctx context.Context) (io.ReadCloser, error) { return p.updated.Open(ctx) }
func (p *PatchedText) Close() error {
	var errs []error
	for _, f := range []*resourcebudget.File{p.original.f, p.updated.f} {
		if f != nil {
			errs = append(errs, f.Close())
		}
	}
	return errors.Join(errs...)
}
func (p *PatchedText) RewriteRelations(ctx context.Context, scratch string, budget *resourcebudget.Budget, id string, details io.Reader) (*streamjson.Document, *ExplicitLinkStream, error) {
	return RewriteDetailsStreamForSplices(ctx, scratch, budget, id, p.original, p.updated, details, p.splices, false)
}

// PreparePatches takes one bounded copy of the pinned source. All selectors
// and splice coordinates are resolved on those same immutable bytes before staging.
func PreparePatches(ctx context.Context, scratch string, budget *resourcebudget.Budget, diskBytes int64, src contract.ContentSource, n streamjson.Node) (result *PatchedText, failure error) {
	if n.Kind != '[' || n.Count < 1 || n.Count > 16 {
		return nil, errors.New("局部修订须含 1 到 16 项")
	}
	p := &PatchedText{}
	f, size, e := copySourceToBufferedFile(ctx, scratch, budget, src, ChunkBytes)
	if e != nil {
		return nil, e
	}
	p.original = patchFile{f, size}
	defer func() {
		if failure != nil {
			resourcebudget.CloseInto(&failure, p.Close)
			result = nil
		}
	}()
	buf, release, e := acquireWorkBuffer(ctx, ChunkBytes)
	if e != nil {
		return nil, e
	}
	defer release()
	var patterns []*patchPattern
	defer func() {
		for _, p := range patterns {
			resourcebudget.CloseInto(&failure, p.file.Close)
		}
	}()
	var replacements []streamjson.Node
	points := map[int64]int64{}
	it := n.Children()
	for {
		item, e := it.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		repl, ok, e := item.Field("replacement")
		if e != nil || !ok || repl.Kind != '"' {
			return nil, errors.New("每处修订需要字符串 replacement")
		}
		sel, hasSel, e := item.Field("selector")
		if e != nil {
			return nil, e
		}
		start, hasStart, e := item.Field("start_rune")
		if e != nil {
			return nil, e
		}
		end, hasEnd, e := item.Field("end_rune")
		if e != nil {
			return nil, e
		}
		if hasSel == (hasStart || hasEnd) || hasStart != hasEnd {
			return nil, errors.New("每处修订须以唯一 selector 或完整字符区间定位")
		}
		sp := byteSplice{spanIdx: len(replacements)}
		if hasSel {
			pattern, err := readPatchPattern(ctx, scratch, budget, diskBytes, sel, len(replacements), buf)
			if err != nil {
				return nil, err
			}
			patterns = append(patterns, pattern)
		} else {
			if e = start.DecodeSmall(&sp.startRune, 64); e != nil {
				return nil, e
			}
			if e = end.DecodeSmall(&sp.endRune, 64); e != nil {
				return nil, e
			}
			if start.Kind == 'n' || end.Kind == 'n' || sp.startRune < 0 || sp.endRune < sp.startRune {
				return nil, errors.New("修订区间无效")
			}
			points[sp.startRune], points[sp.endRune] = -1, -1
			sp.startByte = -1
		}
		p.splices = append(p.splices, sp)
		replacements = append(replacements, repl)
	}
	if e = locatePatchBatch(ctx, p.original, patterns, points, p.splices, buf); e != nil {
		return nil, e
	}
	for i := range p.splices {
		sp := &p.splices[i]
		if sp.startByte < 0 {
			sp.startByte, sp.endByte = points[sp.startRune], points[sp.endRune]
			if sp.startByte < 0 || sp.endByte < 0 {
				return nil, errors.New("修订区间超出原文")
			}
		}
	}
	sort.Slice(p.splices, func(i, j int) bool { return p.splices[i].startByte < p.splices[j].startByte })
	for i := 1; i < len(p.splices); i++ {
		prev, next := p.splices[i-1], p.splices[i]
		if next.startByte < prev.endByte || next.startByte == prev.startByte {
			return nil, errors.New("同批修订区间重叠或共用起点")
		}
	}
	out, e := resourcebudget.BufferedTempFileSized(ctx, scratch, "patch-", ChunkBytes, diskBytes, budget)
	if e != nil {
		return nil, e
	}
	p.updated.f = out
	var bytePos, delta int64
	copyPart := func(end int64) error {
		n, e := io.CopyBuffer(out, io.NewSectionReader(f, bytePos, end-bytePos), buf)
		p.updated.size += n
		return e
	}
	for i := range p.splices {
		sp := &p.splices[i]
		if e = copyPart(sp.startByte); e != nil {
			return nil, e
		}
		r, e := replacements[sp.spanIdx].Open(ctx)
		if e != nil {
			return nil, e
		}
		for {
			n, er := r.Read(buf)
			if n > 0 {
				for _, b := range buf[:n] {
					if utf8.RuneStart(b) {
						sp.replRunes++
					}
				}
				w, ew := out.Write(buf[:n])
				p.updated.size += int64(w)
				if ew != nil {
					r.Close()
					return nil, ew
				}
			}
			if er == io.EOF {
				break
			}
			if er != nil {
				r.Close()
				return nil, er
			}
		}
		if e = r.Close(); e != nil {
			return nil, e
		}
		start := sp.startRune + delta
		if sp.replRunes > 0 {
			p.Ranges = append(p.Ranges, RuneInterval{start, start + sp.replRunes})
		}
		delta += sp.replRunes - (sp.endRune - sp.startRune)
		bytePos = sp.endByte
	}
	if e = copyPart(size); e != nil {
		return nil, e
	}
	return p, nil
}

type productOutcome struct {
	contract.MutationOutcome
	Submitted []RuneInterval `json:"submitted,omitempty"`
}

// Submitted intervals share the mutation receipt's publication and erasure lifetime.
func (s *Store) PatchReceiptRanges(ctx context.Context, op contract.OperationIdentity) ([]RuneInterval, error) {
	var ranges []RuneInterval
	err := s.view(ctx, func(q queryer) error {
		_, raw, found, e := lookupRawReceipt(ctx, q, op)
		if e != nil || !found {
			return e
		}
		var out []productOutcome
		if e = json.Unmarshal(raw, &out); e != nil {
			return e
		}
		if len(out) == 1 && !out[0].Purged {
			ranges = out[0].Submitted
		}
		return nil
	})
	return ranges, err
}
