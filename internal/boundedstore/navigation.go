package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/HJSunDev/ownward/internal/derived"
)

type adjacencyPosition struct {
	Direction int
	Peer      string `json:"Peer,omitempty"`
	Sequence  int64
	Ordinal   int
}

type navigationPosition struct {
	Revision, Epoch uint64
	Organization    int64
	ViaOrganization int64 `json:",omitempty"`
	ID              string
	Depth           int
	Via             string
	After           adjacencyPosition
}

// NavigationPath 只记录已接受的遍历位置，授权与分页由调用入口负责。
type NavigationPath struct {
	NextRoot int
	Examined int `json:"-"`
	Queue    []navigationPosition
}

// Expiry, reclamation or an authority-version change invalidates a navigation
// position. Storage failures and corrupt cursor state are separate errors.
var ErrNavigationExpired = errors.New("导航接续已失效，请从原资产重新导航")

type rawAdjacentRow struct {
	authoritative bool
	start, end    int64
	owner         string
	lSrc          string
	lDst          string
	lType         string
	orgID         int64
	grounded      bool
	data          []byte
	next          adjacencyPosition
}

// 只让同一定位的首条显式边进入遍历，页界不能改变边的身份。
const firstExplicit = ` AND (?='' OR el.rel_type IN (SELECT value FROM json_each(?))) AND NOT EXISTS (
 SELECT 1 FROM explicit_links prev INDEXED BY explicit_target
 WHERE prev.target=el.target AND prev.payload=el.payload AND prev.ordinal<el.ordinal
 AND prev.rel_type=el.rel_type AND prev.start_rune=el.start_rune AND prev.end_rune=el.end_rune)`

func queryAdjacentBatch(ctx context.Context, q queryer, genSeq int64, id string, after adjacencyPosition, batchLimit int, dst []rawAdjacentRow, filter, roots string) ([]rawAdjacentRow, error) {
	dst = dst[:0]
	// Direction 0: Authoritative outgoing explicit_links from id (both endpoints in live_assets).
	if after.Direction <= 0 {
		minOrd := -1
		if after.Direction == 0 {
			minOrd = after.Ordinal
		}
		rows, err := q.QueryContext(ctx, `SELECT el.target, el.rel_type, el.ordinal, el.start_rune, el.end_rune
 FROM live_assets src
 JOIN explicit_links el ON el.payload=src.payload
 JOIN live_assets dst ON dst.id=el.target
 WHERE src.id=? AND el.target<>? AND el.ordinal>? AND (?='' OR el.target IN (SELECT value FROM json_each(?)))`+firstExplicit+`
 ORDER BY el.ordinal LIMIT ?`, id, id, minOrd, roots, roots, filter, filter, batchLimit-len(dst))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r rawAdjacentRow
			r.authoritative = true
			r.owner = id
			r.lSrc = id
			if sErr := rows.Scan(&r.lDst, &r.lType, &r.next.Ordinal, &r.start, &r.end); sErr != nil {
				rows.Close()
				return nil, sErr
			}
			r.next.Direction = 0
			dst = append(dst, r)
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return nil, rErr
		}
		rows.Close()
		if len(dst) >= batchLimit {
			return dst, nil
		}
	}

	// Direction 1: Authoritative incoming explicit_links to id (both endpoints in live_assets).
	if after.Direction <= 1 {
		minPeer := ""
		minOrd := -1
		if after.Direction == 1 {
			minPeer = after.Peer
			minOrd = after.Ordinal
		}
		rows, err := q.QueryContext(ctx, `SELECT src.id, el.rel_type, el.ordinal, el.start_rune, el.end_rune
 FROM explicit_links el
 JOIN live_assets src ON src.payload=el.payload
 JOIN live_assets dst ON dst.id=el.target
 WHERE el.target=? AND src.id<>? AND (src.id>? OR (src.id=? AND el.ordinal>?)) AND (?='' OR src.id IN (SELECT value FROM json_each(?)))`+firstExplicit+`
 ORDER BY src.id, el.ordinal LIMIT ?`, id, id, minPeer, minPeer, minOrd, roots, roots, filter, filter, batchLimit-len(dst))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var r rawAdjacentRow
			r.authoritative = true
			r.lDst = id
			if sErr := rows.Scan(&r.lSrc, &r.lType, &r.next.Ordinal, &r.start, &r.end); sErr != nil {
				rows.Close()
				return nil, sErr
			}
			r.owner = r.lSrc
			r.next.Direction = 1
			r.next.Peer = r.lSrc
			dst = append(dst, r)
		}
		if rErr := rows.Err(); rErr != nil {
			rows.Close()
			return nil, rErr
		}
		rows.Close()
		if len(dst) >= batchLimit {
			return dst, nil
		}
	}

	if genSeq <= 0 {
		return dst, nil
	}

	// Directions 2, 3, 4: 仅含语义推导边，显式关系直接使用上方权威投影。
	afterDir := after.Direction
	afterSeq := after.Sequence
	afterOrd := after.Ordinal
	if afterDir < 2 {
		afterDir = 1
		afterSeq = -1
		afterOrd = -1
	}
	rows, err := q.QueryContext(ctx, `SELECT o.asset,o.id,l.source,l.target,l.type,l.grounded,l.data,l.direction,o.pub_seq,l.ordinal FROM (
 SELECT organization,ordinal,source,target,type,grounded,data,2 AS direction FROM graph_links gl
  WHERE source=? AND grounded=0
 UNION ALL SELECT organization,ordinal,source,target,type,grounded,data,3 FROM graph_links gl
  WHERE target=? AND grounded=0
 UNION ALL SELECT organization,ordinal,source,target,type,grounded,data,4 FROM graph_links WHERE source=? AND grounded=1
 UNION ALL SELECT organization,ordinal,source,target,type,grounded,data,4 FROM graph_links WHERE target=? AND grounded=1 AND source<>?
 ) l
 CROSS JOIN organizations o ON o.id=l.organization AND o.gen_id=? AND o.state='active'
 CROSS JOIN live_assets a ON a.id=o.asset AND a.revision=o.revision
 WHERE (?='' OR (CASE WHEN l.source=? THEN l.target ELSE l.source END) IN (SELECT value FROM json_each(?))) AND (?='' OR l.type IN (SELECT value FROM json_each(?))) AND (l.direction>? OR (l.direction=? AND (o.pub_seq>? OR (o.pub_seq=? AND l.ordinal>?))))
 ORDER BY l.direction,o.pub_seq,l.ordinal LIMIT ?`,
		id, id, id, id, id, genSeq, roots, id, roots, filter, filter, afterDir, afterDir, afterSeq, afterSeq, afterOrd, batchLimit-len(dst))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r rawAdjacentRow
		var rawData []byte
		if sErr := rows.Scan(&r.owner, &r.orgID, &r.lSrc, &r.lDst, &r.lType, &r.grounded, &rawData, &r.next.Direction, &r.next.Sequence, &r.next.Ordinal); sErr != nil {
			return nil, sErr
		}
		r.data = append([]byte(nil), rawData...)
		dst = append(dst, r)
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, rErr
	}
	return dst, nil
}

func navigationFrame(ctx context.Context, q queryer, generation int64, id string) (navigationPosition, error) {
	p := navigationPosition{ID: id, After: adjacencyPosition{Direction: -1, Ordinal: -1}}
	err := q.QueryRowContext(ctx, `SELECT a.revision,coalesce(e.revision,0),coalesce(o.id,0)
 FROM live_assets a LEFT JOIN source_epochs e ON e.id=a.id LEFT JOIN organizations o
 ON o.asset=a.id AND o.gen_id=? AND o.revision=a.revision AND o.state='active' WHERE a.id=?`, generation, id).Scan(&p.Revision, &p.Epoch, &p.Organization)
	if err == nil && p.Organization != 0 {
		var current bool
		current, err = organizationInputsCurrent(ctx, q, p.Organization)
		if !current {
			p.Organization = 0
		}
	}
	return p, err
}

func (r rawAdjacentRow) resolve(ctx context.Context, q queryer, gen int64) (Edge, bool, error) {
	if !r.authoritative {
		edge, valid, err := graphEdge(ctx, q, gen, r.owner, r.orgID, r.lSrc, r.lDst, r.lType, r.grounded, r.data)
		if err != nil || !valid || r.lSrc == r.lDst {
			return edge, valid, err
		}
		// 每个发布者内部已规范化。只核对另一端更早发布且仍有效的同向声明。
		peer := r.lSrc
		if peer == r.owner {
			peer = r.lDst
		}
		rows, err := q.QueryContext(ctx, `SELECT o.id,l.data FROM organizations o
 JOIN live_assets a ON a.id=o.asset AND a.revision=o.revision
 JOIN graph_links l ON l.organization=o.id
 WHERE o.gen_id=? AND o.asset=? AND o.state='active' AND o.pub_seq<?
 AND l.source=? AND l.target=? AND l.type=? AND l.grounded=?`,
			gen, peer, r.next.Sequence, r.lSrc, r.lDst, r.lType, r.grounded)
		if err != nil {
			return Edge{}, false, err
		}
		defer rows.Close()
		for rows.Next() {
			var org int64
			var data []byte
			if err := rows.Scan(&org, &data); err != nil {
				return Edge{}, false, err
			}
			before, ok, err := graphEdge(context.WithValue(ctx, skipDeliveryCollectorKey{}, true), q, gen, peer, org, r.lSrc, r.lDst, r.lType, r.grounded, data)
			if err != nil {
				return Edge{}, false, err
			}
			if ok && edgeKey(before) == edgeKey(edge) {
				return Edge{}, false, nil
			}
		}
		return edge, true, rows.Err()
	}
	for _, id := range []string{r.lSrc, r.lDst} {
		if err := recordDeliveryAssetQueryer(ctx, q, id); err != nil {
			return Edge{}, false, err
		}
	}
	var evidence string
	if r.end > r.start {
		evidence = fmt.Sprintf("来源原文字符区间 [%d,%d)", r.start, r.end)
	}
	return Edge{Edge: derived.Edge{SourceID: r.lSrc, TargetID: r.lDst, Type: r.lType, Confidence: 1, Evidence: evidence}}, true, nil
}

func edgeKey(edge Edge) string {
	key := edge.SourceID + "\x00" + edge.Type + "\x00" + edge.TargetID + "\x00" + edge.Evidence
	if edge.Grounded != nil {
		return edge.Grounded.ID
	}
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:16])
}

type parentEdge struct {
	root  int
	after adjacencyPosition
}

func (p parentEdge) earlierThan(other parentEdge) bool {
	a, b := p.after, other.after
	switch {
	case p.root != other.root:
		return p.root < other.root
	case a.Direction != b.Direction:
		return a.Direction < b.Direction
	case a.Peer != b.Peer:
		return a.Peer < b.Peer
	case a.Sequence != b.Sequence:
		return a.Sequence < b.Sequence
	default:
		return a.Ordinal < b.Ordinal
	}
}

// 从子节点反查指向它的第一条可用父边。排序与 queryAdjacentBatch 的四个键一致。
func firstParent(ctx context.Context, q queryer, gen int64, id string, roots []string, filter, rootSet string) (parentEdge, error) {
	first := parentEdge{root: len(roots)}
	after := adjacencyPosition{Direction: -1, Ordinal: -1}
	var batch []rawAdjacentRow
	for {
		var err error
		batch, err = queryAdjacentBatch(ctx, q, gen, id, after, 16, batch, filter, rootSet)
		if err != nil || len(batch) == 0 {
			return first, err
		}
		for _, row := range batch {
			after = row.next
			peer := row.lSrc
			if peer == id {
				peer = row.lDst
			}
			root := slices.Index(roots, peer)
			if root < 0 || root > first.root {
				continue
			}
			_, valid, err := row.resolve(ctx, q, gen)
			if err != nil {
				return first, err
			}
			if !valid {
				continue
			}
			reverse := after
			switch after.Direction {
			case 0:
				reverse.Direction, reverse.Peer = 1, id
			case 1:
				reverse.Direction, reverse.Peer = 0, ""
			case 2:
				reverse.Direction = 3
			case 3:
				reverse.Direction = 2
			}
			p := parentEdge{root, reverse}
			if p.earlierThan(first) {
				first = p
			}
		}
	}
}

// 只登记已接纳边使用的当前路径和展示材料。跳过的邻居、选父探查和
// 放不下的下一条边，均不能改变交付范围。
func (d *DeliveryCollector) acceptEdge(trial *DeliveryCollector, path []navigationPosition) error {
	for _, f := range path {
		if err := d.record(f.ID, f.Epoch, 0); err != nil {
			return err
		}
		for _, org := range []int64{f.Organization, f.ViaOrganization} {
			if org != 0 {
				if err := d.record("", 0, org); err != nil {
					return err
				}
			}
		}
	}
	return trial.Accept()
}

func (s *Store) WalkNavigation(ctx context.Context, generation string, roots, types []string, depth int, before NavigationPath, visit func(context.Context, Edge, [2]int64, NavigationPath) (accepted, stop bool, err error)) error {
	state := struct {
		NavigationPath
		Roots []string
		Depth int
	}{NavigationPath{NextRoot: before.NextRoot, Queue: slices.Clone(before.Queue)}, roots, depth}
	if state.NextRoot < 0 || state.NextRoot > len(roots) || len(state.Queue) > depth || (len(state.Queue) > 0 && state.NextRoot == 0) {
		return ErrNavigationExpired
	}
	return s.view(ctx, func(q queryer) (err error) {
		parent := activeCollector(ctx)
		filtered := context.WithValue(ctx, skipDeliveryCollectorKey{}, true)
		var trial *DeliveryCollector
		if parent != nil {
			trial = NewDeliveryCollector(ctx, parent.dir)
			defer func() { err = errors.Join(err, trial.Close()) }()
			ctx = WithDeliveryCollector(ctx, trial)
		}
		var genSeq int64 = -1
		if generation != "" {
			if err := q.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", generation).Scan(&genSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		for _, f := range state.Queue {
			if f.ViaOrganization != 0 {
				var active bool
				if er := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM organizations WHERE id=? AND gen_id=? AND state='active')", f.ViaOrganization, genSeq).Scan(&active); er != nil {
					return er
				}
				current, er := organizationInputsCurrent(filtered, q, f.ViaOrganization)
				if er != nil {
					return er
				}
				if !active || !current {
					return ErrNavigationExpired
				}
			}
			now, er := navigationFrame(filtered, q, genSeq, f.ID)
			if errors.Is(er, sql.ErrNoRows) || er == nil && (now.Revision != f.Revision || now.Epoch != f.Epoch || now.Organization != f.Organization) {
				return ErrNavigationExpired
			}
			if er != nil {
				return er
			}
		}
		var filter string
		if len(types) > 0 {
			raw, err := json.Marshal(types)
			if err != nil {
				return err
			}
			filter = string(raw)
		}
		var rootSet string
		if depth == 2 {
			b, err := json.Marshal(roots)
			if err != nil {
				return err
			}
			rootSet = string(b)
		}
		var adjNodeID string
		var adjAfter adjacencyPosition
		var adjBatch []rawAdjacentRow
		adjIdx := 0
		for len(state.Queue) > 0 || state.NextRoot < len(state.Roots) {
			if len(state.Queue) == 0 {
				root, er := navigationFrame(filtered, q, genSeq, state.Roots[state.NextRoot])
				state.NextRoot++
				if errors.Is(er, sql.ErrNoRows) {
					continue
				}
				if er != nil {
					return er
				}
				state.Queue = append(state.Queue, root)
			}
			pos := &state.Queue[len(state.Queue)-1]
			if pos.Depth >= state.Depth {
				state.Queue = state.Queue[:len(state.Queue)-1]
				continue
			}
			if adjNodeID != pos.ID || adjAfter != pos.After || adjIdx >= len(adjBatch) {
				var bErr error
				adjBatch, bErr = queryAdjacentBatch(ctx, q, genSeq, pos.ID, pos.After, 16, adjBatch, filter, "")
				if bErr != nil {
					return bErr
				}
				adjNodeID = pos.ID
				adjAfter = pos.After
				adjIdx = 0
				if len(adjBatch) == 0 {
					state.Queue = state.Queue[:len(state.Queue)-1]
					continue
				}
			}
			rawRow := adjBatch[adjIdx]
			adjIdx++
			state.Examined++
			pos.After = rawRow.next
			adjAfter = rawRow.next
			if trial != nil {
				if err := trial.Close(); err != nil {
					return err
				}
				trial.basis = DeliveryBasis{}
			}
			edge, valid, err := rawRow.resolve(ctx, q, genSeq)
			if err != nil {
				return err
			}
			if !valid {
				continue
			}
			key := edgeKey(edge)
			if key == pos.Via {
				continue
			}
			edge.Depth = pos.Depth + 1

			next := edge.TargetID
			if next == pos.ID {
				next = edge.SourceID
			}
			// 一、二跳的公共导航以最先可达的起点及父边确定归属，跨页不保留已见全集。
			emit, expand := true, edge.Depth < state.Depth
			if state.Depth <= 2 {
				if other := slices.Index(state.Roots, next); other >= 0 {
					emit = pos.Depth == 0 && other >= state.NextRoot-1
					expand = false
				} else if state.Depth == 2 {
					parent, err := firstParent(filtered, q, genSeq, next, state.Roots, filter, rootSet)
					if err != nil {
						return err
					}
					if pos.Depth == 0 {
						expand = parent.root == state.NextRoot-1 && parent.after == pos.After
					} else {
						emit = !parent.earlierThan(parentEdge{state.NextRoot - 1, state.Queue[0].After})
					}
				}
			}

			onPath := false
			for _, ancestor := range state.Queue {
				if ancestor.ID == next {
					onPath = true
					break
				}
			}
			if !onPath && expand {
				child, er := navigationFrame(filtered, q, genSeq, next)
				if er != nil {
					return er
				}
				child.Depth, child.Via, child.ViaOrganization = edge.Depth, key, rawRow.orgID
				state.Queue = append(state.Queue, child)
			}
			if !emit {
				continue
			}
			// 回调在验收整边前可能放弃新位置，不能与遍历栈共享底层切片。
			after := NavigationPath{NextRoot: state.NextRoot, Examined: state.Examined, Queue: slices.Clone(state.Queue)}
			accepted, stop, e := visit(ctx, edge, [2]int64{rawRow.orgID, int64(rawRow.next.Ordinal)}, after)
			if e == nil && accepted && parent != nil {
				e = parent.acceptEdge(trial, state.Queue)
			}
			if e != nil || stop {
				return e
			}
		}
		return nil
	})
}

// NavigatePage 只向进程内调用者返回整边及遍历位置，公开续页由产品入口处理。
func (s *Store) NavigatePage(ctx context.Context, generation string, start, types []string, depth, limit int) (NavigationPage, error) {
	return s.navigationPage(ctx, generation, start, types, depth, limit, NavigationPath{})
}
func (s *Store) navigationPage(ctx context.Context, generation string, roots, types []string, depth, limit int, before NavigationPath) (page NavigationPage, err error) {
	if len(roots) > 100 {
		return page, errors.New("导航起点超过单次范围")
	}
	if limit <= 0 {
		limit = 50
	}
	err = s.WalkNavigation(ctx, generation, NormalizeNavigationList(roots, false), types, min(5, max(1, depth)), before, func(_ context.Context, edge Edge, _ [2]int64, path NavigationPath) (bool, bool, error) {
		page.Edges = append(page.Edges, edge)
		page.NavigationPath = path
		page.Incomplete = len(page.Edges) >= min(limit, 100)
		return true, page.Incomplete, nil
	})
	return page, err
}

func NormalizeNavigationList(values []string, sortValues bool) []string {
	seen := map[string]bool{}
	var result []string
	for _, raw := range values {
		id := strings.TrimSpace(raw)
		if id != "" && !seen[id] {
			seen[id] = true
			result = append(result, id)
		}
	}
	if sortValues {
		sort.Strings(result)
	}
	return result
}
