package boundedstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sort"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

type redactVersion struct {
	file  *resourcebudget.File
	size  int64
	edits []byteSplice
	kept  []byteSplice
}

func (v *redactVersion) Open(context.Context) (io.ReadCloser, error) {
	return io.NopCloser(io.NewSectionReader(v.file, 0, v.size)), nil
}

type redactNeedle struct {
	v             *redactVersion
	start, length int64
}

func (n redactNeedle) open() io.Reader { return io.NewSectionReader(n.v.file, n.start, n.length) }

type redactPlan struct {
	target            contract.PurgeTarget
	current, original *redactVersion
	staged            *preStagedRedact
	needles           []redactNeedle
}

func (p *redactPlan) close() error {
	var err error
	for _, v := range []*redactVersion{p.current, p.original} {
		if v != nil && v.file != nil {
			err = errors.Join(err, v.file.Close())
		}
	}
	return err
}
func affectedVersions(mask int) []string {
	var names []string
	if mask&1 != 0 {
		names = append(names, "current")
	}
	if mask&2 != 0 {
		names = append(names, "original")
	}
	return names
}
func (ps *preStagedRedact) mask() int {
	var result int
	if ps.stagedCurrent.ID != "" {
		result |= 1
	}
	if ps.replaceOriginal {
		result |= 2
	}
	return result
}

func (s *Store) planRedaction(ctx context.Context, t contract.PurgeTarget) (p *redactPlan, err error) {
	version := "current"
	defer func() {
		if err != nil {
			err = fmt.Errorf("%s: %w", version, redactFailure(ctx, err))
		}
	}()
	if len(t.Spans) < 1 || len(t.Spans) > 64 {
		return nil, redactConflict("单目标擦除区间须为 1 至 64 个")
	}
	ps := &preStagedRedact{id: t.ID, expectedRev: t.ExpectedRevision}
	var instance string
	err = s.view(ctx, func(q queryer) error {
		var revision uint64
		e := q.QueryRowContext(ctx, `SELECT a.revision,coalesce(epoch.revision,0),coalesce(o.revision,0),coalesce(o.payload,''),(SELECT value FROM store_meta WHERE key='instance_id')
 FROM searchable_assets a LEFT JOIN source_epochs epoch ON epoch.id=a.id LEFT JOIN asset_originals o ON o.asset=a.id WHERE a.id=?`, t.ID).Scan(&revision, &ps.oldSourceEpoch, &ps.expectedOrigRev, &ps.expectedOrigPay, &instance)
		if errors.Is(e, sql.ErrNoRows) {
			return contract.ErrPurgeScopeChanged
		}
		if e != nil {
			return e
		}
		if revision != t.ExpectedRevision {
			return contract.ErrPurgeScopeChanged
		}
		ps.hasOriginal = ps.expectedOrigPay != ""
		return nil
	})
	if err != nil {
		return nil, err
	}
	if t.OriginalRef != "" && (!ps.hasOriginal || t.OriginalRef != originalReference(instance, t.ID, ps.expectedOrigRev, ps.expectedOrigPay)) {
		version = "original"
		return nil, ErrOriginalChanged
	}
	plan := &redactPlan{target: t, staged: ps}
	defer func() {
		if err != nil {
			resourcebudget.CloseInto(&err, plan.close)
		}
	}()
	load := func(original bool) (*redactVersion, error) {
		src := storePartSource{store: s, id: t.ID, revision: t.ExpectedRevision, includeArchived: true, original: original}
		f, n, e := copySourceToBufferedFile(ctx, s.directory, resourcebudget.FromContext(ctx, s.budget), src, 2048)
		if e != nil {
			return nil, e
		}
		return &redactVersion{file: f, size: n}, nil
	}
	if plan.current, err = load(false); err != nil {
		return nil, err
	}
	if ps.hasOriginal {
		version = "original"
		if plan.original, err = load(true); err != nil {
			return nil, err
		}
	}
	for _, span := range t.Spans {
		version = "current"
		counterpart := "original"
		anchor, other := plan.current, plan.original
		switch span.AnchorVersion {
		case "", "current":
		case "original":
			version, counterpart = "original", "current"
			if plan.original == nil || t.OriginalRef == "" {
				return nil, ErrOriginalChanged
			}
			anchor, other = other, anchor
		default:
			return nil, redactConflict("定位版本无效")
		}
		if span.CounterpartMatches != nil && (t.OriginalRef == "" || other == nil) {
			version = "original"
			return nil, ErrOriginalChanged
		}
		loc, e := resolveSpanRedactSplices(ctx, anchor, []contract.PurgeSpan{span})
		if e != nil {
			return nil, e
		}
		primary := loc[0]
		anchor.edits = append(anchor.edits, primary)
		needle := redactNeedle{anchor, primary.startByte, primary.endByte - primary.startByte}
		plan.needles = append(plan.needles, needle)
		if other == nil {
			continue
		}
		version = counterpart
		if span.CounterpartMatches != nil {
			if e := resolveCounterpart(ctx, other, needle, span); e != nil {
				return nil, e
			}
			continue
		}
		var pre, suf func() io.Reader
		var plen, slen int64
		if sel := span.Selector; sel != nil {
			pre = func() io.Reader { return bytes.NewBufferString(sel.Prefix) }
			suf = func() io.Reader { return bytes.NewBufferString(sel.Suffix) }
			plen = int64(len(sel.Prefix))
			slen = int64(len(sel.Suffix))
		} else {
			plen = primary.startByte - primary.prefStartByte
			slen = primary.suffEndByte - primary.endByte
			pre = func() io.Reader { return io.NewSectionReader(anchor.file, primary.prefStartByte, plen) }
			suf = func() io.Reader { return io.NewSectionReader(anchor.file, primary.endByte, slen) }
		}
		m, e := matchBufferedFilePattern(ctx, other.file, other.size, pre, plen, needle.open, needle.length, suf, slen)
		if e != nil {
			return nil, e
		}
		if m.count == 1 {
			other.edits = append(other.edits, byteSplice{startRune: m.startRune, endRune: m.endRune, startByte: m.startByte, endByte: m.endByte, replacement: primary.replacement, replRunes: primary.replRunes})
			continue
		}
		if e = streamjson.VisitBufferedOccurrences(ctx, other.file, other.size, needle.open, needle.length, func(int64) error {
			return redactConflict("另一版本的对应范围不唯一，请核对版本后提供 counterpart_matches")
		}); e != nil {
			return nil, e
		}
	}
	for _, v := range []*redactVersion{plan.current, plan.original} {
		if v == nil {
			continue
		}
		version = "current"
		if v == plan.original {
			version = "original"
		}
		sort.Slice(v.edits, func(i, j int) bool { return v.edits[i].startByte < v.edits[j].startByte })
		merged := v.edits[:0]
		for _, e := range v.edits {
			if len(merged) > 0 {
				prev := merged[len(merged)-1]
				if prev.endByte > e.startByte {
					if prev.startByte == e.startByte && prev.endByte == e.endByte && bytes.Equal(prev.replacement, e.replacement) {
						continue
					}
					return nil, redactConflict("版本内擦除区间冲突")
				}
			}
			merged = append(merged, e)
		}
		v.edits = merged
	}
	return plan, nil
}

func resolveCounterpart(ctx context.Context, v *redactVersion, n redactNeedle, span contract.PurgeSpan) error {
	type declared struct {
		edit   byteSplice
		redact bool
	}
	matches := map[int64]declared{}
	for _, m := range span.CounterpartMatches {
		if m.Disposition != "redact" && m.Disposition != "preserve" {
			return redactConflict("另一版本的处置无效")
		}
		exact := m.Exact
		if m.Selector != nil {
			if exact != "" {
				return redactConflict("重复的精确文本")
			}
			exact = m.Selector.Exact
		}
		if int64(len(exact)) != n.length {
			return redactConflict("两版目标串不一致")
		}
		// The input exact string has already passed the request size bound.
		r := n.open()
		buffer := make([]byte, 8192)
		for offset := 0; offset < len(exact); {
			take := min(len(buffer), len(exact)-offset)
			if _, err := io.ReadFull(r, buffer[:take]); err != nil {
				return err
			}
			if string(buffer[:take]) != exact[offset:offset+take] {
				return redactConflict("两版目标串不一致")
			}
			offset += take
		}
		loc, err := resolveSpanRedactSplices(ctx, v, []contract.PurgeSpan{{Selector: m.Selector, StartRune: m.StartRune, EndRune: m.EndRune, Replacement: span.Replacement}})
		if err != nil {
			return err
		}
		e := loc[0]
		if e.endByte-e.startByte != n.length {
			return redactConflict("另一版本的区间与目标长度不符")
		}
		if _, dup := matches[e.startByte]; dup {
			return redactConflict("另一版本的处置重复")
		}
		matches[e.startByte] = declared{e, m.Disposition == "redact"}
	}
	err := streamjson.VisitBufferedOccurrences(ctx, v.file, v.size, n.open, n.length, func(at int64) error {
		match, ok := matches[at]
		if !ok {
			return redactConflict("另一版本存在未判明的目标位置")
		}
		if match.redact {
			v.edits = append(v.edits, match.edit)
		} else {
			v.kept = append(v.kept, match.edit)
		}
		delete(matches, at)
		return nil
	})
	if err != nil {
		return err
	}
	if len(matches) != 0 {
		return redactConflict("另一版本的指定位置未命中")
	}
	return nil
}

func (s *Store) stageRedaction(ctx context.Context, key string, p *redactPlan, original bool, needles []redactNeedle) (failure error) {
	v := p.current
	if original {
		v = p.original
	}
	if v == nil || len(v.edits) == 0 {
		return nil
	}
	for _, e := range v.edits {
		for _, k := range v.kept {
			if e.startByte < k.endByte && k.startByte < e.endByte {
				return redactConflict("保留与擦除授权冲突")
			}
		}
	}
	rewritten := splicedContentSource{base: v, splices: v.edits}
	budget := resourcebudget.FromContext(ctx, s.budget)
	body, size, err := copySourceToBufferedFile(ctx, s.directory, budget, rewritten, ChunkBytes)
	if err != nil {
		return err
	}
	defer resourcebudget.CloseInto(&failure, body.Close)
	newVersion := &redactVersion{file: body, size: size}
	// Only edits create new matches. Confine each scan to the bytes whose
	// provenance can intersect an insertion or straddle a deletion junction.
	for _, needle := range needles {
		var delta int64
		for _, e := range v.edits {
			left := e.startByte + delta
			right := left + int64(len(e.replacement))
			delta += int64(len(e.replacement)) - (e.endByte - e.startByte)
			start := max(int64(0), left-needle.length+1)
			end := min(size, right+needle.length-1)
			if end-start < needle.length {
				continue
			}
			err = streamjson.VisitBufferedRange(ctx, body, start, end, needle.open, needle.length, func(at int64) error {
				if at < right && at+needle.length > left {
					return redactConflict("编辑后的拼接会重新生成待擦内容")
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
	}
	var details io.ReadCloser
	if original {
		_, details, err = s.OpenOriginalScope(ctx, p.target.ID, true, true)
	} else {
		details, err = s.OpenDetailsScope(ctx, p.target.ID, p.target.ExpectedRevision, true)
	}
	if err != nil {
		return err
	}
	doc, links, err := RewriteDetailsStreamForSplices(ctx, s.directory, budget, p.target.ID, v, newVersion, details, v.edits, true)
	_ = details.Close()
	if err != nil {
		return err
	}
	defer func() {
		failure = errors.Join(failure, resourcebudget.CloseOwned(func() error { return errors.Join(doc.Close(), links.Close()) }))
	}()
	staged, err := s.stageForAsset(ctx, key, p.target.ID, p.staged.oldSourceEpoch, newVersion, streamjson.RawSource{Node: doc.Root()}, true)
	if err != nil {
		return err
	}
	if original {
		p.staged.replaceOriginal = true
		p.staged.stagedOriginal = staged
	} else {
		p.staged.stagedCurrent = staged
	}
	if err = s.StageLinksStream(ctx, staged, links); err != nil {
		return err
	}
	if !original {
		return s.prepareLexical(ctx, staged, p.target.ID)
	}
	return nil
}

func (s *Store) prepareRedactions(ctx context.Context, key string, targets []contract.PurgeTarget, staged map[string]*preStagedRedact) (failure error) {
	plans := make([]*redactPlan, 0, len(targets))
	var needles []redactNeedle
	defer func() {
		failure = errors.Join(failure, resourcebudget.CloseOwned(func() error {
			var err error
			for _, p := range plans {
				err = errors.Join(err, p.close())
			}
			return err
		}))
	}()
	for i, t := range targets {
		p, err := s.planRedaction(ctx, t)
		if err != nil {
			return fmt.Errorf("擦除目标 %d：%w", i+1, err)
		}
		plans = append(plans, p)
		staged[t.ID] = p.staged
		needles = append(needles, p.needles...)
	}
	for i, p := range plans {
		for _, o := range []bool{false, true} {
			if err := s.stageRedaction(ctx, key, p, o, needles); err != nil {
				version := "current"
				if o {
					version = "original"
				}
				return fmt.Errorf("擦除目标 %d %s：%w", i+1, version, redactFailure(ctx, err))
			}
		}
	}
	return nil
}

// Only fixed validation messages may cross the purge boundary. I/O and
// parser errors can contain material from the selected versions.
type redactConflict string

func (e redactConflict) Error() string { return string(e) }

func redactFailure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var conflict redactConflict
	if errors.As(err, &conflict) {
		return conflict
	}
	for _, known := range []error{ErrNotFound, ErrOriginalChanged, contract.ErrPurgeScopeChanged, ErrSnapshotInterrupted} {
		if errors.Is(err, known) {
			return known
		}
	}
	return errors.New("无法读取、定位或写入受控版本")
}
