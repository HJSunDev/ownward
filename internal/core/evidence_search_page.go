package core

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"math/bits"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

type sourceSearchCursor struct {
	Access                                    boundedstore.CursorAccess
	ID, Query, Generation, Space, Mode, Order string
	Groups                                    []int `json:",omitempty"`
	Organization                              string
	Revision, Epoch                           uint64
	Limit, Next                               int
	BlockByte, BlockRune, QueryByte           int64
}

type queryWindow struct {
	text  string
	shape uint64
}
type querySelection struct {
	windows []queryWindow
	omitted bool
}

// All input contributes to the query identity and the literal channel. A
// bounded set of diverse original clauses supplies the early semantic probes.
func selectQuery(ctx context.Context, query contract.ContentSource) (querySelection, error) {
	var result querySelection
	r, e := query.Open(ctx)
	if e != nil {
		return result, e
	}
	defer r.Close()
	rd := bufio.NewReaderSize(r, 8192)
	buf := make([]byte, 0, 320)
	add := func() {
		v := strings.TrimSpace(string(buf))
		buf = buf[:0]
		if v == "" {
			return
		}
		for _, old := range result.windows {
			if old.text == v {
				return
			}
		}
		w := queryWindow{v, shapeOf([]byte(v))}
		if len(result.windows) < 8 {
			result.windows = append(result.windows, w)
			return
		}
		result.omitted = true
		// Replace a redundant view if the new clause is more distinct.
		nearest := 65
		replace := 0
		redundancy := 65
		for i, a := range result.windows {
			d := bits.OnesCount64(a.shape ^ w.shape)
			nearest = min(nearest, d)
			for j := 0; j < i; j++ {
				v := bits.OnesCount64(a.shape ^ result.windows[j].shape)
				if v < redundancy {
					redundancy, replace = v, i
				}
			}
		}
		if nearest > redundancy {
			result.windows[replace] = w
		}
	}
	for {
		if e = ctx.Err(); e != nil {
			return result, e
		}
		ch, n, er := rd.ReadRune()
		if er == io.EOF {
			add()
			break
		}
		if er != nil {
			return result, er
		}
		if len(buf)+n > 320 {
			add()
		}
		buf = utf8.AppendRune(buf, ch)
		if strings.ContainsRune("。！？!?\n", ch) || ch == '.' {
			add()
		}
	}
	// Keep adjacent statements together for early probes. Explicit questions
	// remain separate. Exhaustive continuation still checks every original clause.
	if !result.omitted && len(result.windows) > 4 {
		packed := make([]queryWindow, 0, len(result.windows))
		for _, piece := range result.windows {
			if n := len(packed); n > 0 && !strings.ContainsAny(packed[n-1].text, "?!！？") && len(packed[n-1].text)+1+len(piece.text) <= 320 {
				packed[n-1].text += " " + piece.text
				result.omitted = true
			} else {
				packed = append(packed, piece)
			}
		}
		result.windows = packed
	}
	return result, nil
}

// Exact continuation covers consecutive query windows, including those not
// retained for early candidate selection. The source range is not exhausted
// until it has been evaluated for every batch of the same query.
func exactQueryBatch(ctx context.Context, src contract.ContentSource, offset int64) (querySelection, int64, bool, error) {
	var q querySelection
	r, e := src.Open(ctx)
	if e != nil {
		return q, offset, false, e
	}
	defer r.Close()
	if offset > 0 {
		if _, e = io.CopyN(io.Discard, r, offset); e != nil {
			return q, offset, false, e
		}
	}
	br := bufio.NewReaderSize(r, 8192)
	buffer := make([]byte, 0, 320)
	next := offset
	add := func() {
		v := strings.TrimSpace(string(buffer))
		if v != "" {
			q.windows = append(q.windows, queryWindow{text: v})
		}
		buffer = buffer[:0]
	}
	for {
		if e = ctx.Err(); e != nil {
			return q, next, false, e
		}
		ch, n, er := br.ReadRune()
		if er == io.EOF {
			add()
			return q, next, true, nil
		}
		if er != nil {
			return q, next, false, er
		}
		if len(buffer)+n > 320 {
			add()
			if len(q.windows) >= 4 {
				return q, next, false, nil
			}
		}
		buffer = utf8.AppendRune(buffer, ch)
		next += int64(n)
		if strings.ContainsRune("。！？!?\n.", ch) {
			add()
			if len(q.windows) >= 4 {
				_, peekErr := br.Peek(1)
				if peekErr != nil && peekErr != io.EOF {
					return q, next, false, peekErr
				}
				return q, next, peekErr == io.EOF, nil
			}
		}
	}
}

func vectorSimilarity(a, b []float32) float64 {
	var x float64
	for i, v := range a {
		if i >= len(b) {
			return 0
		}
		x += float64(v) * float64(b[i])
	}
	return x
}

// Every query clause votes independently. Keep four vectors (8 KiB) and
// recompute any extra early probes when scoring the actual source windows.
func (s *StreamingAssets) sourceQueryVectors(ctx context.Context, q querySelection, cached [][]float32, visit func([]float32)) ([][]float32, error) {
	for _, v := range cached {
		visit(v)
	}
	for next := len(cached); next < len(q.windows); {
		span := min(4, len(q.windows)-next)
		var rows [][]float32
		if batch, ok := s.Embedder.(interface {
			EmbedQueries(context.Context, []string) ([][]float32, error)
		}); ok {
			texts := make([]string, span)
			for j := range texts {
				texts[j] = q.windows[next+j].text
			}
			var err error
			rows, err = batch.EmbedQueries(ctx, texts)
			if err != nil {
				return nil, err
			}
		} else {
			v, err := s.Embedder.EmbedQuery(ctx, q.windows[next].text)
			if err != nil {
				return nil, err
			}
			span = 1
			rows = [][]float32{v}
		}
		if len(rows) != span {
			return nil, errors.New("查询推理缺少结果")
		}
		for _, v := range rows {
			if len(v) != 512 {
				return nil, errors.New("查询向量维度无效")
			}
			if len(cached) < 4 {
				cached = append(cached, v)
			}
			visit(v)
		}
		next += span
	}
	return cached, nil
}

func (s *StreamingAssets) rankSourceGroups(ctx context.Context, q querySelection, l *sourceLocator) ([]int, [][]float32, error) {
	best := make([]float64, len(l.centers))
	totals := make([]float64, len(best))
	vectors, err := s.sourceQueryVectors(ctx, q, l.queryVectors, func(v []float32) {
		for i, rep := range l.centers {
			x := vectorSimilarity(v, rep.vector)
			totals[i] += x
			best[i] = max(best[i], x)
		}
	})
	if err != nil {
		return nil, nil, err
	}
	order := make([]int, len(best))
	for i := range order {
		order[i] = i
		best[i] = (best[i] + totals[i]/float64(len(q.windows))) / 2
	}
	sort.SliceStable(order, func(i, j int) bool { return best[order[i]] > best[order[j]] })
	return order, vectors, nil
}

func orderedSourceWindows(l *sourceLocator, groups []int) ([]uint16, int) {
	order := make([]uint16, 0, len(l.spans))
	seen := make([]bool, len(l.spans))
	add := func(i int) {
		if !seen[i] {
			order = append(order, uint16(i))
			seen[i] = true
		}
	}
	byGroup := make([][]uint16, len(groups))
	for i, w := range l.spans {
		g := int(w.group)
		byGroup[g] = append(byGroup[g], uint16(i))
	}
	// Spend the first batch on both sides of the strongest groups. Taking the
	// first neighbours of every representative repeatedly samples the same
	// opening of a document and leaves later conditions unexamined.
	farEnd := func(g int) int {
		members := byGroup[g]
		center := l.centers[g].at
		left, right := int(members[0]), int(members[len(members)-1])
		if center-left > right-center {
			return left
		}
		return right
	}
	top := groups[:min(4, len(groups))]
	for rank, g := range top {
		add(l.centers[g].at)
		if rank < 2 {
			add(farEnd(g))
		}
	}
	// Already evaluated representatives are cheap. On sparse initial searches,
	// refine the distant members of the two strongest groups before publication.
	first := len(order)
	for _, g := range top {
		add(farEnd(g))
	}
	// On continuation, check a distinct interior member before the remaining
	// positions. Similarity here arranges work; every returned window is scored
	// from its own bytes.
	for _, g := range groups {
		best, distance := -1, -1
		for _, v := range byGroup[g] {
			i := int(v)
			if seen[i] {
				continue
			}
			d := bits.OnesCount64(l.spans[i].shape ^ l.spans[l.centers[g].at].shape)
			if d > distance {
				best, distance = i, d
			}
		}
		if best >= 0 {
			add(best)
		}
	}
	for pass := 0; len(order) < len(l.spans); pass++ {
		for _, g := range groups {
			v := byGroup[g]
			if pass >= len(v) {
				continue
			}
			at := pass / 2
			if pass%2 == 0 {
				at = len(v) - 1 - at
			}
			add(int(v[at]))
		}
	}
	return order, first
}

func orderIdentity(order []uint16) string {
	h := sha256.New()
	var b [2]byte
	for _, x := range order {
		b[0], b[1] = byte(x), byte(x>>8)
		_, _ = h.Write(b[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *StreamingAssets) searchEvidencePage(ctx context.Context, args streamjson.Node) (*contract.StreamResult, error) {
	query, e := queryField(ctx, args)
	if e != nil {
		return nil, e
	}
	id, e := fieldString(args, "source_id", 256)
	if e != nil {
		return nil, e
	}
	limit, e := integerField(args, "limit")
	if e != nil {
		return nil, e
	}
	if limit == 0 {
		limit = 8
	}
	if limit < 1 || limit > 20 {
		return nil, errors.New("证据数量须在 1 至 20 之间")
	}
	m, e := s.Store.ReadAssetMeta(ctx, id, 0)
	if e != nil {
		return nil, e
	}
	ep, e := s.Store.SourceEpoch(ctx, id)
	if e != nil {
		return nil, e
	}
	gen, space, e := s.Store.Generation(ctx)
	if errors.Is(e, sql.ErrNoRows) {
		gen, space = "", ""
	} else if e != nil {
		return nil, e
	}
	hasModel := s.Embedder != nil && (space == "" || space == s.Embedder.Space().ID)
	if hasModel && space == "" {
		space = s.Embedder.Space().ID
	}
	digest, e := hashContentSource(ctx, query)
	if e != nil {
		return nil, e
	}
	access, e := s.Store.CursorAccess(ctx)
	if e != nil {
		return nil, e
	}
	state := sourceSearchCursor{Access: access, ID: id, Query: digest, Generation: gen, Space: space, Revision: m.Revision, Epoch: ep, Limit: limit, Mode: "priority"}
	token, e := optionalString(args, "cursor", 8192)
	if e != nil {
		return nil, e
	}
	if gen != "" {
		o, err := s.Store.CurrentOrganization(ctx, gen, id)
		if err == nil {
			state.Organization = o.ID
		} else if !errors.Is(err, boundedstore.ErrNotFound) && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if token != "" {
		var saved sourceSearchCursor
		if e = s.openProductCursor(ctx, "evsrch1:", token, &saved); e != nil {
			return nil, e
		}
		if state.Access != saved.Access || state.ID != saved.ID || state.Query != saved.Query || state.Revision != saved.Revision || state.Epoch != saved.Epoch || state.Organization != saved.Organization || state.Space != saved.Space || state.Generation != saved.Generation || state.Limit != saved.Limit {
			return nil, errors.New("篇内查询、来源或权限已变化，请从首包开始")
		}
		state = saved
	}
	page := contract.EvidenceSearchPage{Evidence: []domain.EvidenceReference{}, VectorDegraded: !hasModel}
	writePage := func(check context.Context, w io.Writer) error {
		if _, er := s.Store.ReadAssetMeta(check, id, m.Revision); er != nil {
			return er
		}
		actual, er := s.Store.SourceEpoch(check, id)
		if er != nil {
			return er
		}
		g, _, er := s.Store.Generation(check)
		if errors.Is(er, sql.ErrNoRows) {
			g, er = "", nil
		}
		if er != nil {
			return er
		}
		if gen != "" {
			o, oe := s.Store.CurrentOrganization(check, gen, id)
			if oe != nil && !errors.Is(oe, boundedstore.ErrNotFound) && !errors.Is(oe, sql.ErrNoRows) {
				return oe
			}
			if o.ID != state.Organization {
				return errors.New("来源组织已变化")
			}
		}
		if actual != ep || g != gen {
			return errors.New("取证来源已变化")
		}
		if page.Incomplete {
			page.NextCursor, er = s.sealProductCursor(check, "evsrch1:", state)
			if er != nil {
				return er
			}
		}
		return writeJSON(w, page)
	}
	finish := func() (*contract.StreamResult, error) { return s.buildRetrieval(ctx, writePage) }
	k := locatorKey{access: access, id: id, gen: gen, space: space, org: state.Organization, revision: m.Revision, epoch: ep, startByte: state.BlockByte, startRune: state.BlockRune}
	work, loc, release, e := s.borrowLocator(ctx, k)
	if e != nil {
		return nil, e
	}
	cacheOK := false
	defer func() { release(cacheOK) }()
	needShape := loc.spans == nil
	if needShape {
		if e = s.locateSpans(work, loc, m); e != nil {
			return nil, e
		}
	}
	if len(loc.spans) == 0 {
		cacheOK = true
		return finish()
	}
	var selection querySelection
	nextQuery, queryEnd := state.QueryByte, true
	if state.Mode == "exact" {
		selection, nextQuery, queryEnd, e = exactQueryBatch(work, query, state.QueryByte)
	} else {
		selection, e = selectQuery(work, query)
	}
	if e != nil {
		return nil, e
	}
	var queryVectors [][]float32
	var order []uint16
	firstBatch := 0
	if state.Mode == "priority" {
		if loc.queryDigest != digest {
			loc.clearQuery()
		}
		queryVectors = loc.queryVectors
		if needShape || len(loc.centers) == 0 {
			loc.assignCenters()
		}
		if len(state.Groups) > 0 {
			if len(state.Groups) != len(loc.centers) {
				return nil, errors.New("定位材料的组数已变化")
			}
			order, firstBatch = orderedSourceWindows(loc, state.Groups)
		} else if state.Order == "" && hasModel && len(selection.windows) > 0 {
			e = s.buildRepresentatives(work, loc)
			if e == nil {
				state.Groups, queryVectors, e = s.rankSourceGroups(work, selection, loc)
				if e == nil {
					order, firstBatch = orderedSourceWindows(loc, state.Groups)
				}
			}
			if e != nil {
				if work.Err() != nil {
					return nil, work.Err()
				}
				page.VectorDegraded = true
			}
		}
	}
	if state.Mode == "exact" || len(order) == 0 {
		order = make([]uint16, len(loc.spans))
		for i := range order {
			order[i] = uint16(i)
		}
	}
	// Only this request's applicable channels may contribute to its order,
	// page size or scores. Geometry and document vectors are source-specific.
	var ranges queryRanges
	if state.Mode == "priority" && state.BlockByte == 0 && (state.Organization != "" || m.ContentBytes <= 512*1024) {
		ranges, e = s.nativeRangesForQuery(work, loc, query, digest)
		if e != nil {
			return nil, e
		}
		order = ranges.mergeOrder(loc.spans, order)
	}
	binding := orderIdentity(order)
	if state.Order != "" && state.Order != binding {
		return nil, errors.New("来源定位顺序已变化，请重新获取证据")
	}
	state.Order = binding
	if state.Next < 0 || state.Next >= len(order) {
		return nil, errors.New("篇内游标越界")
	}
	// Reserve a place for every model-evaluated window. Without a model, skip
	// cheap negative windows locally and stop before consuming another hit.
	stop := min(len(order), state.Next+limit)
	if state.Next == 0 && len(order) > limit && firstBatch > 0 && len(ranges) == 0 {
		stop = min(stop, firstBatch)
	}
	if page.VectorDegraded {
		stop = min(len(order), state.Next+max(64, limit))
	}
	type score struct {
		ref                       domain.EvidenceReference
		semantic, literal, object float64
		ordinal                   int
	}
	type inputWindow struct {
		index, ordinal  int
		data            []byte
		ref             domain.EvidenceReference
		literal, object float64
	}
	var inputs []inputWindow
	defer func() {
		for i := range inputs {
			clear(inputs[i].data)
		}
	}()
	// Collect bounded raw windows under one short snapshot; never hold the
	// SQLite reader while waiting for a model slot or inference.
	e = s.Store.WithSnapshot(work, func(snap context.Context) error {
		scorer, err := s.Store.SourceScorer(snap, query, nil)
		if err != nil {
			return err
		}
		var coords boundedstore.TextCoordinates
		for n := state.Next; n < stop && len(inputs) < limit; n++ {
			state.Next = n + 1
			i := int(order[n])
			if i >= len(loc.spans) {
				v := ranges[i-len(loc.spans)]
				if coords.Payload == "" {
					coords, err = s.Store.TextCoordinates(snap, id, false, false)
					if err != nil {
						return err
					}
				}
				ref, e := s.nativeEvidence(snap, loc, coords, v)
				if e != nil {
					return e
				}
				inputs = append(inputs, inputWindow{index: i, ordinal: n, ref: ref, literal: float64(v.literal), object: float64(v.object)})
				continue
			}
			data, e := s.windowText(snap, loc, i)
			if e != nil {
				return e
			}
			lex, endByte, endRune, e := s.scoreWindowText(snap, loc, i, data, scorer)
			if e != nil {
				return e
			}
			span := loc.spans[i]
			known := ranges.at(span.startRune, span.startRune+int64(span.runes))
			if page.VectorDegraded && lex <= 0 && known.literal <= 0 && known.object <= 0 {
				clear(data)
				continue
			}
			var ref domain.EvidenceReference
			if endByte == span.startByte+int64(len(data)) {
				h := sha256.Sum256(data)
				ref, e = derived.StreamEvidenceReference(id, m.Revision, int(span.startRune), int(endRune), int(span.startByte), int(endByte), hex.EncodeToString(h[:]))
			} else {
				ref, e = s.evidenceAtBytes(snap, id, m.Revision, span.startRune, endRune, span.startByte, endByte)
			}
			if e != nil {
				return e
			}
			inputs = append(inputs, inputWindow{index: i, ordinal: n, data: data, ref: ref, literal: max(lex, float64(known.literal)), object: float64(known.object)})
		}
		return nil
	})
	if e != nil {
		return nil, e
	}
	var scored []score
	actual := make([][]float32, len(inputs))
	var need []string
	var indexes []int
	semanticScores := make([]float64, len(inputs))
	if !page.VectorDegraded {
		for i, in := range inputs {
			if in.index >= len(loc.spans) {
				continue
			}
			actual[i] = loc.windowVector(in.index)
			if actual[i] == nil {
				need = append(need, string(in.data))
				indexes = append(indexes, i)
			}
		}
		if len(need) > 0 {
			vectors, err := s.Embedder.EmbedDocuments(work, need)
			if err != nil {
				if work.Err() != nil {
					return nil, work.Err()
				}
				page.VectorDegraded = true
			} else {
				if len(vectors) != len(need) {
					return nil, errors.New("来源推理缺少结果")
				}
				for j, v := range vectors {
					if len(v) != 512 {
						return nil, errors.New("来源向量维度无效")
					}
					i := indexes[j]
					actual[i] = v
					loc.keepVector(inputs[i].index, v)
				}
			}
		}
	}
	if !page.VectorDegraded && len(selection.windows) > 0 {
		total := make([]float64, len(inputs))
		usedQuery, err := s.sourceQueryVectors(work, selection, queryVectors, func(v []float32) {
			for i, row := range actual {
				x := vectorSimilarity(v, row)
				total[i] += x
				semanticScores[i] = max(semanticScores[i], x)
			}
		})
		if err != nil {
			if work.Err() != nil {
				return nil, work.Err()
			}
			page.VectorDegraded = true
			clear(semanticScores)
		} else {
			if state.Mode == "priority" {
				loc.queryDigest, loc.queryVectors = digest, usedQuery
			}
			for i := range semanticScores {
				semanticScores[i] *= 1 + total[i]/(2*float64(len(selection.windows)))
			}
		}
	}
	byRef := make(map[string]int, len(inputs))
	for i, in := range inputs {
		if in.literal > 0 || semanticScores[i] > 0 || in.object > 0 {
			if at, exists := byRef[in.ref.ID]; exists {
				x := &scored[at]
				x.literal = max(x.literal, in.literal)
				x.object = max(x.object, in.object)
				x.semantic = max(x.semantic, semanticScores[i])
			} else {
				byRef[in.ref.ID] = len(scored)
				scored = append(scored, score{ref: in.ref, literal: in.literal, semantic: semanticScores[i], object: in.object, ordinal: in.ordinal})
			}
		}
	}
	rrf := make(map[int]float64, len(scored))
	for _, channel := range []func(score) float64{func(x score) float64 { return x.literal }, func(x score) float64 { return x.semantic }, func(x score) float64 { return x.object }} {
		sort.SliceStable(scored, func(i, j int) bool {
			a, b := channel(scored[i]), channel(scored[j])
			if a == b {
				return scored[i].ordinal < scored[j].ordinal
			}
			return a > b
		})
		for rank, x := range scored {
			if channel(x) <= 0 {
				break
			}
			rrf[x.ordinal] += 1 / float64(61+rank)
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		a, b := rrf[scored[i].ordinal], rrf[scored[j].ordinal]
		if math.Abs(a-b) < 1e-15 {
			return scored[i].ordinal < scored[j].ordinal
		}
		return a > b
	})
	for _, x := range scored[:min(limit, len(scored))] {
		page.Evidence = append(page.Evidence, x.ref)
	}
	page.Incomplete = state.Next < len(order)
	if !page.Incomplete {
		switch {
		case state.Mode == "priority" && selection.omitted && !page.VectorDegraded:
			state.Mode, state.Next, state.Order, state.Groups = "exact", 0, "", nil
			page.Incomplete = true
		case state.Mode == "exact" && !queryEnd && !page.VectorDegraded:
			state.QueryByte, state.Next, state.Order = nextQuery, 0, ""
			page.Incomplete = true
		case loc.nextByte < m.ContentBytes:
			state.QueryByte = 0
			state.BlockByte, state.BlockRune = loc.nextByte, loc.nextRune
			state.Mode, state.Next, state.Order, state.Groups = "priority", 0, "", nil
			page.Incomplete = true
		}
	}
	cacheOK = s.validLocator(work, k)
	if !cacheOK {
		if work.Err() != nil {
			return nil, work.Err()
		}
		return nil, boundedstore.ErrNotFound
	}
	return finish()
}
