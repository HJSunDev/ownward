package boundedstore

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
)

const (
	nav3Domain             = "nav-v3"
	maxNav3CompressedBytes = 40 * 1024
	maxNavStateJSONBytes   = 64 * 1024
)

func packNav3Payload(generation string, assetEpoch, derivedEpoch uint64, expiresUnix int64, compressed []byte) []byte {
	genBytes := []byte(generation)
	buf := make([]byte, 2+len(genBytes)+24+len(compressed))
	binary.BigEndian.PutUint16(buf[0:2], uint16(len(genBytes)))
	copy(buf[2:2+len(genBytes)], genBytes)
	off := 2 + len(genBytes)
	binary.BigEndian.PutUint64(buf[off:off+8], assetEpoch)
	binary.BigEndian.PutUint64(buf[off+8:off+16], derivedEpoch)
	binary.BigEndian.PutUint64(buf[off+16:off+24], uint64(expiresUnix))
	copy(buf[off+24:], compressed)
	return buf
}

func unpackNav3Payload(buf []byte) (generation string, assetEpoch, derivedEpoch uint64, expiresUnix int64, compressed []byte, ok bool) {
	if len(buf) < 26 {
		return "", 0, 0, 0, nil, false
	}
	genLen := int(binary.BigEndian.Uint16(buf[0:2]))
	if genLen > 256 || len(buf) < 2+genLen+24 {
		return "", 0, 0, 0, nil, false
	}
	generation = string(buf[2 : 2+genLen])
	off := 2 + genLen
	assetEpoch = binary.BigEndian.Uint64(buf[off : off+8])
	derivedEpoch = binary.BigEndian.Uint64(buf[off+8 : off+16])
	expiresUnix = int64(binary.BigEndian.Uint64(buf[off+16 : off+24]))
	compressed = buf[off+24:]
	return generation, assetEpoch, derivedEpoch, expiresUnix, compressed, len(compressed) > 0 && len(compressed) <= maxNav3CompressedBytes
}

type adjacencyPosition struct {
	Direction int
	Sequence  int64
	Ordinal   int
}
type navigationPosition struct {
	ID    string
	Depth int
	Via   string
	After adjacencyPosition
}
type navigationState struct {
	Queue []navigationPosition
	Types []string
	Depth int
}

// Expiry, reclamation or an authority-version change invalidates a navigation
// position. Storage failures and corrupt cursor state are separate errors.
var ErrNavigationExpired = errors.New("导航接续已失效，请从原资产重新导航")

type rawAdjacentRow struct {
	owner    string
	lSrc     string
	lDst     string
	lType    string
	orgID    int64
	grounded bool
	data     []byte
	next     adjacencyPosition
}

func queryAdjacentBatch(ctx context.Context, q queryer, genSeq int64, id string, after adjacencyPosition, batchLimit int, dst []rawAdjacentRow) ([]rawAdjacentRow, error) {
	dst = dst[:0]
	if genSeq <= 0 {
		return dst, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT o.asset,o.id,l.source,l.target,l.type,l.grounded,l.data,l.direction,o.pub_seq,l.ordinal FROM (
 SELECT organization,ordinal,source,target,type,grounded,data,0 AS direction FROM graph_links WHERE source=? AND grounded=0
 UNION ALL SELECT organization,ordinal,source,target,type,grounded,data,1 FROM graph_links WHERE target=? AND grounded=0
 UNION ALL SELECT organization,ordinal,source,target,type,grounded,data,2 FROM graph_links WHERE source=? AND grounded=1
 UNION ALL SELECT organization,ordinal,source,target,type,grounded,data,2 FROM graph_links WHERE target=? AND grounded=1 AND source<>?
 ) l
 CROSS JOIN organizations o ON o.id=l.organization AND o.gen_id=? AND o.state='active'
 CROSS JOIN live_assets a ON a.id=o.asset AND a.revision=o.revision AND a.deleted=0
 WHERE l.direction>? OR (l.direction=? AND (o.pub_seq>? OR (o.pub_seq=? AND l.ordinal>?)))
 ORDER BY l.direction,o.pub_seq,l.ordinal LIMIT ?`,
		id, id, id, id, id, genSeq, after.Direction, after.Direction, after.Sequence, after.Sequence, after.Ordinal, batchLimit)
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

// NavigatePage uses the same bounded DFS and edge budget as the original
// navigation. Continuations retain positions, not graph contents or open reads.
func (s *Store) NavigatePage(ctx context.Context, generation string, start, types []string, depth, limit int) (NavigationPage, error) {
	page := NavigationPage{}
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 100)
	if depth <= 0 {
		depth = 1
	}
	depth = min(depth, 5)
	state := navigationState{Types: types, Depth: depth}
	err := s.view(ctx, func(q queryer) error {
		var assetEpoch, derivedEpoch uint64
		if err := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='asset_epoch'").Scan(&assetEpoch); err != nil {
			return err
		}
		err := q.QueryRowContext(ctx, "SELECT epoch FROM derived_state WHERE singleton=1").Scan(&derivedEpoch)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var genSeq int64 = -1
		if err = q.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", generation).Scan(&genSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if len(start) == 1 && strings.HasPrefix(start[0], "nav3:") {
			rawToken := strings.TrimPrefix(start[0], "nav3:")
			if len(rawToken) == 0 || len(rawToken) > 60*1024 {
				return errors.New("导航接续无效")
			}
			decoded, dErr := base64.RawURLEncoding.DecodeString(rawToken)
			if dErr != nil || len(decoded) <= 32 {
				return errors.New("导航接续无效")
			}
			payload, sig := decoded[:len(decoded)-32], decoded[len(decoded)-32:]
			sysID, secret, _, sErr := readCursorSigningIdentity(ctx, q)
			if sErr != nil {
				return sErr
			}
			expectedSig, hErr := computeCursorHMAC(secret, nav3Domain, sysID, payload)
			if hErr != nil {
				return hErr
			}
			if subtle.ConstantTimeCompare(expectedSig[:], sig) != 1 {
				return errors.New("导航接续无效")
			}
			tokGen, tokAssetEpoch, tokDerivedEpoch, tokExpires, compressed, ok := unpackNav3Payload(payload)
			if !ok {
				return errors.New("导航接续无效")
			}
			if tokGen != generation || tokAssetEpoch != assetEpoch || tokDerivedEpoch != derivedEpoch || tokExpires <= time.Now().Unix() {
				return ErrNavigationExpired
			}
			fr := flate.NewReader(bytes.NewReader(compressed))
			inflated, rErr := io.ReadAll(io.LimitReader(fr, maxNavStateJSONBytes+1))
			_ = fr.Close()
			if rErr != nil || len(inflated) == 0 || len(inflated) > maxNavStateJSONBytes {
				return errors.New("导航接续无效")
			}
			if json.Unmarshal(inflated, &state) != nil || state.Depth < 1 || state.Depth > 5 || len(state.Queue) > 105 {
				return errors.New("导航接续无效")
			}
		} else if len(start) == 1 && strings.HasPrefix(start[0], "nav2:") {
			var data []byte
			err = q.QueryRowContext(ctx, "SELECT state FROM navigation_cursors WHERE id=? AND principal=? AND generation=? AND asset_epoch=? AND derived_epoch=? AND expires>?", strings.TrimPrefix(start[0], "nav2:"), contract.AuthenticationDigest(ctx), generation, assetEpoch, derivedEpoch, time.Now().Unix()).Scan(&data)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNavigationExpired
			}
			if err != nil {
				return err
			}
			if json.Unmarshal(data, &state) != nil || state.Depth < 1 || state.Depth > 5 || len(state.Queue) > 105 {
				return errors.New("导航接续无效")
			}
		} else {
			if len(start) > 100 {
				return errors.New("导航起点超过单次范围")
			}
			seen := map[string]bool{}
			for n := len(start) - 1; n >= 0; n-- {
				id := strings.TrimSpace(start[n])
				if id != "" && !seen[id] {
					seen[id] = true
					state.Queue = append(state.Queue, navigationPosition{ID: id, After: adjacencyPosition{Direction: -1, Ordinal: -1}})
				}
			}
		}
		allowed := map[string]bool{}
		for _, typ := range state.Types {
			allowed[strings.TrimSpace(typ)] = true
		}
		seen := map[string]bool{}
		var adjNodeID string
		var adjAfter adjacencyPosition
		var adjBatch []rawAdjacentRow
		adjIdx := 0
		for len(state.Queue) > 0 && len(page.Edges) < limit && page.Examined < 512 {
			pos := &state.Queue[len(state.Queue)-1]
			if pos.Depth >= state.Depth {
				state.Queue = state.Queue[:len(state.Queue)-1]
				continue
			}
			if adjNodeID != pos.ID || adjAfter != pos.After || adjIdx >= len(adjBatch) {
				var bErr error
				adjBatch, bErr = queryAdjacentBatch(ctx, q, genSeq, pos.ID, pos.After, 16, adjBatch)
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
			edge, valid, e := graphEdge(ctx, q, genSeq, rawRow.owner, rawRow.orgID, rawRow.lSrc, rawRow.lDst, rawRow.lType, rawRow.grounded, rawRow.data)
			if e != nil {
				return e
			}
			pos.After = rawRow.next
			adjAfter = rawRow.next
			page.Examined++
			if !valid || (len(allowed) > 0 && !allowed[edge.Type]) {
				continue
			}
			key := edge.SourceID + "\x00" + edge.Type + "\x00" + edge.TargetID + "\x00" + edge.Evidence
			if edge.Grounded != nil {
				key = edge.OwnerID + "\x00" + edge.Grounded.ID
			}
			digest := sha256.Sum256([]byte(key))
			key = hex.EncodeToString(digest[:16])
			if key == pos.Via || seen[key] {
				continue
			}
			seen[key] = true
			edge.Depth = pos.Depth + 1
			next := edge.TargetID
			if next == pos.ID {
				next = edge.SourceID
			}
			page.Edges = append(page.Edges, edge)
			onPath := false
			for _, ancestor := range state.Queue {
				if ancestor.ID == next {
					onPath = true
					break
				}
			}
			if !onPath && edge.Depth < state.Depth {
				state.Queue = append(state.Queue, navigationPosition{ID: next, Depth: edge.Depth, Via: key, After: adjacencyPosition{Direction: -1, Ordinal: -1}})
			}
		}
		if len(state.Queue) > 0 {
			data, e := json.Marshal(state)
			if e != nil {
				return e
			}
			if len(data) > maxNavStateJSONBytes {
				return errors.New("导航接续超过工作预算")
			}
			var compBuf bytes.Buffer
			fw, e := flate.NewWriter(&compBuf, flate.DefaultCompression)
			if e != nil {
				return e
			}
			if _, e = fw.Write(data); e != nil {
				_ = fw.Close()
				return e
			}
			if e = fw.Close(); e != nil {
				return e
			}
			if compBuf.Len() > maxNav3CompressedBytes {
				return errors.New("导航接续超过工作预算")
			}
			sysID, secret, _, e := readCursorSigningIdentity(ctx, q)
			if e != nil {
				return e
			}
			payload := packNav3Payload(generation, assetEpoch, derivedEpoch, time.Now().Add(30*time.Minute).Unix(), compBuf.Bytes())
			sig, e := computeCursorHMAC(secret, nav3Domain, sysID, payload)
			if e != nil {
				return e
			}
			combined := make([]byte, len(payload)+32)
			copy(combined, payload)
			copy(combined[len(payload):], sig[:])
			page.Continuation = "nav3:" + base64.RawURLEncoding.EncodeToString(combined)
			page.Incomplete = true
		}
		return nil
	})
	return page, err
}
