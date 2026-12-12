package boundedstore

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

type ExplicitLink struct {
	Ordinal            int64
	Target             string
	Type               string
	Qualifies          bool
	StartRune, EndRune int64
}

// ParseExplicitLink derives canonical metadata and the index entry from the same fields.
func ParseExplicitLink(ctx context.Context, item streamjson.Node, selfID string, selfAlias bool, ordinal int64) (ExplicitLink, streamjson.Node, error) {
	var link ExplicitLink
	var selector streamjson.Node
	field := func(name string, limit int64) (string, error) {
		n, ok, err := item.Field(name)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", errors.New("明确关系缺少字段 " + name)
		}
		v, err := n.String(limit)
		if err != nil {
			return "", err
		}
		v = strings.TrimSpace(v)
		if v == "" {
			return "", errors.New("明确关系字段不能为空 " + name)
		}
		return v, nil
	}
	kind, err := field("type", explicitLinkMaxTypeBytes)
	if err != nil {
		return link, selector, err
	}
	target, err := field("target_id", 256)
	if err != nil {
		return link, selector, err
	}
	if selfAlias && target == "$self" {
		target = selfID
	}
	selector, selected, err := item.Field("selector")
	if err != nil {
		return link, selector, err
	}
	if !selected || selector.Kind == 'n' {
		selector = streamjson.Node{}
	}
	if target == selfID && (kind != "qualifies" || selector.Kind == 0) {
		return link, selector, errors.New("信息不能显式关联自身")
	}
	if selector.Kind != 0 {
		if selector.Kind != '{' {
			return link, selector, errors.New("原文定位必须是对象")
		}
		n, ok, e := selector.Field("exact")
		if e != nil {
			return link, selector, e
		}
		if !ok {
			return link, selector, errors.New("说明定位缺少原文")
		}
		trim, e := n.Trimmed(ctx)
		if e != nil || trim.Length == 0 {
			return link, selector, errors.New("说明定位的原文不能为空")
		}
	}
	link = ExplicitLink{Ordinal: ordinal, Target: target, Type: kind, Qualifies: kind == "qualifies"}
	return link, selector, nil
}

func normalizeExplicitLink(link ExplicitLink) (ExplicitLink, error) {
	if link.Ordinal < 0 || link.Target == "" || link.StartRune < 0 || link.EndRune < link.StartRune {
		return ExplicitLink{}, errors.New("明确关系定位无效")
	}
	relType := strings.TrimSpace(link.Type)
	if relType == "" {
		if link.Qualifies {
			relType = "qualifies"
		} else {
			relType = "related_to"
		}
	}
	link.Type = relType
	return link, nil
}

const (
	explicitLinkStreamBufBytes = 8192
	explicitLinkMaxTargetBytes = 4096
	explicitLinkMaxTypeBytes   = 1024
	explicitLinkStageBatchSize = 64
)

// ExplicitLinkStream stores an arbitrary number of ExplicitLink records in an
// 8 KiB budget-admitted buffer that spills seamlessly to an ephemeral disk file,
// keeping in-memory footprint O(1) regardless of relation count.
type ExplicitLinkStream struct {
	file    *resourcebudget.File
	bw      *bufio.Writer
	br      *bufio.Reader
	bufRel  func()
	count   int64
	readPos int64
	closed  bool
}

func NewExplicitLinkStream(ctx context.Context, scratchDir string, budget *resourcebudget.Budget) (*ExplicitLinkStream, error) {
	if scratchDir == "" {
		scratchDir = os.TempDir()
	}
	var bufRel func()
	if budget != nil {
		var err error
		bufRel, err = budget.Acquire(ctx, explicitLinkStreamBufBytes, false)
		if err != nil {
			return nil, err
		}
	}
	f, err := resourcebudget.BufferedTempFileSized(ctx, scratchDir, "selector-", explicitLinkStreamBufBytes, 256*resourcebudget.MiB, budget)
	if err != nil {
		if bufRel != nil {
			bufRel()
		}
		return nil, err
	}
	return &ExplicitLinkStream{
		file:   f,
		bw:     bufio.NewWriterSize(f, explicitLinkStreamBufBytes),
		bufRel: bufRel,
	}, nil
}

func (s *ExplicitLinkStream) Append(ctx context.Context, link ExplicitLink) error {
	if s == nil || s.closed {
		return os.ErrClosed
	}
	if s.bw == nil {
		return errors.New("显式关系流已封口只读")
	}
	if s.count%256 == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	var err error
	link, err = normalizeExplicitLink(link)
	if err != nil {
		return err
	}
	if len(link.Target) > explicitLinkMaxTargetBytes || len(link.Type) > explicitLinkMaxTypeBytes {
		return errors.New("明确关系字段超出长度上限")
	}
	var hdr [33]byte
	binary.LittleEndian.PutUint64(hdr[0:8], uint64(link.Ordinal))
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(link.StartRune))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(link.EndRune))
	if link.Qualifies {
		hdr[24] = 1
	}
	binary.LittleEndian.PutUint32(hdr[25:29], uint32(len(link.Target)))
	binary.LittleEndian.PutUint32(hdr[29:33], uint32(len(link.Type)))
	if _, err := s.bw.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := io.WriteString(s.bw, link.Target); err != nil {
		return err
	}
	if _, err := io.WriteString(s.bw, link.Type); err != nil {
		return err
	}
	s.count++
	return nil
}

func (s *ExplicitLinkStream) Reset() error {
	if s == nil || s.closed {
		return os.ErrClosed
	}
	if s.bw != nil {
		if err := s.bw.Flush(); err != nil {
			return err
		}
		s.bw = nil
	}
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if s.br == nil {
		s.br = bufio.NewReaderSize(s.file, explicitLinkStreamBufBytes)
	} else {
		s.br.Reset(s.file)
	}
	s.readPos = 0
	return nil
}

func (s *ExplicitLinkStream) Next(ctx context.Context) (ExplicitLink, bool, error) {
	if s == nil || s.closed {
		return ExplicitLink{}, false, os.ErrClosed
	}
	if s.bw != nil || s.br == nil {
		if err := s.Reset(); err != nil {
			return ExplicitLink{}, false, err
		}
	}
	if s.readPos >= s.count {
		return ExplicitLink{}, false, nil
	}
	if s.readPos%256 == 0 {
		if err := ctx.Err(); err != nil {
			return ExplicitLink{}, false, err
		}
	}
	var hdr [33]byte
	if _, err := io.ReadFull(s.br, hdr[:]); err != nil {
		return ExplicitLink{}, false, err
	}
	targetLen := binary.LittleEndian.Uint32(hdr[25:29])
	typeLen := binary.LittleEndian.Uint32(hdr[29:33])
	if targetLen > explicitLinkMaxTargetBytes || typeLen > explicitLinkMaxTypeBytes {
		return ExplicitLink{}, false, errors.New("显式关系流记录损坏")
	}
	strBuf := make([]byte, int(targetLen+typeLen))
	if _, err := io.ReadFull(s.br, strBuf); err != nil {
		return ExplicitLink{}, false, err
	}
	s.readPos++
	return ExplicitLink{
		Ordinal:   int64(binary.LittleEndian.Uint64(hdr[0:8])),
		StartRune: int64(binary.LittleEndian.Uint64(hdr[8:16])),
		EndRune:   int64(binary.LittleEndian.Uint64(hdr[16:24])),
		Qualifies: hdr[24] != 0,
		Target:    string(strBuf[:targetLen]),
		Type:      string(strBuf[targetLen:]),
	}, true, nil
}

func (s *ExplicitLinkStream) Count() int64 {
	if s == nil {
		return 0
	}
	return s.count
}

func (s *ExplicitLinkStream) Close() error {
	if s == nil || s.closed {
		return nil
	}
	if err := s.file.Close(); err != nil {
		return err
	}
	s.closed = true
	s.bw = nil
	s.br = nil
	if s.bufRel != nil {
		s.bufRel()
		s.bufRel = nil
	}
	return nil
}

func (s *Store) StageLink(ctx context.Context, payload Staged, link ExplicitLink) error {
	var err error
	link, err = normalizeExplicitLink(link)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		var state, owner string
		if err := tx.QueryRowContext(ctx, "SELECT state,operation FROM payloads WHERE id=?", payload.ID).Scan(&state, &owner); err != nil {
			return err
		}
		if state != "ready" || owner != payload.Operation {
			return errors.New("关系暂存已经失效")
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO explicit_links(payload,ordinal,target,rel_type,qualifies,start_rune,end_rune) VALUES(?,?,?,?,?,?,?)",
			payload.ID, link.Ordinal, link.Target, link.Type, link.Qualifies, link.StartRune, link.EndRune)
		return err
	})
}

func (s *Store) StageLinksStream(ctx context.Context, payload Staged, stream *ExplicitLinkStream) error {
	if stream == nil || stream.Count() == 0 {
		return nil
	}
	if err := stream.Reset(); err != nil {
		return err
	}
	batch := make([]ExplicitLink, 0, explicitLinkStageBatchSize)
	flushBatch := func(items []ExplicitLink) error {
		return s.write(ctx, func(tx *sql.Tx) error {
			var state, owner string
			if err := tx.QueryRowContext(ctx, "SELECT state,operation FROM payloads WHERE id=?", payload.ID).Scan(&state, &owner); err != nil {
				return err
			}
			if state != "ready" || owner != payload.Operation {
				return errors.New("关系暂存已经失效")
			}
			stmt, err := tx.PrepareContext(ctx, "INSERT INTO explicit_links(payload,ordinal,target,rel_type,qualifies,start_rune,end_rune) VALUES(?,?,?,?,?,?,?)")
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, link := range items {
				if _, err := stmt.ExecContext(ctx, payload.ID, link.Ordinal, link.Target, link.Type, link.Qualifies, link.StartRune, link.EndRune); err != nil {
					return err
				}
			}
			return nil
		})
	}
	for {
		link, ok, err := stream.Next(ctx)
		if err != nil {
			return err
		}
		if ok {
			link, err = normalizeExplicitLink(link)
			if err != nil {
				return err
			}
			batch = append(batch, link)
		}
		if len(batch) >= explicitLinkStageBatchSize || (!ok && len(batch) > 0) {
			if err := flushBatch(batch); err != nil {
				return err
			}
			batch = batch[:0]
		}
		if !ok {
			return nil
		}
	}
}

type Qualifier struct {
	Meta contract.AssetMeta
	Link ExplicitLink
}

func (s *Store) VisitQualifiers(ctx context.Context, target string, visit func(Qualifier) error) error {
	// 游标不跨外部回调持有连接；已在快照内时直接复用当前快照事务，避免双并发读流互等第二条读连接死锁。
	last := ""
	ordinal := int64(-1)
	for {
		c, done, err := s.snapshotReader(ctx)
		if err != nil {
			return err
		}
		var q Qualifier
		var created, updated string
		var lifecycleInt, tierInt int
		err = c.QueryRowContext(ctx, "SELECT "+assetColumns+",l.ordinal,l.rel_type,l.start_rune,l.end_rune FROM explicit_links l CROSS JOIN live_assets a ON a.payload=l.payload CROSS JOIN payloads p ON p.id=a.payload WHERE l.target=? AND l.qualifies=1 AND (a.id>? OR (a.id=? AND l.ordinal>?)) ORDER BY a.id,l.ordinal LIMIT 1",
			target, last, last, ordinal).Scan(
			&q.Meta.ID, &q.Meta.Revision, &created, &updated, &q.Meta.Kind,
			&lifecycleInt, &tierInt, &q.Meta.ArchivedAt, &q.Meta.ArchiveOp,
			&q.Meta.ContentBytes, &q.Meta.ContentSHA256,
			&q.Link.Ordinal, &q.Link.Type, &q.Link.StartRune, &q.Link.EndRune)
		done()
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		q.Meta.LifecycleState = decodeLifecycleState(lifecycleInt)
		q.Meta.RetrievalTier = decodeRetrievalTier(tierInt)
		q.Link.Target = target
		q.Meta.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
		if err != nil {
			return err
		}
		q.Meta.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
		if err != nil {
			return err
		}
		q.Link.Qualifies = true
		last = q.Meta.ID
		ordinal = q.Link.Ordinal
		if err = visit(q); err != nil {
			return err
		}
	}
}

func (s *Store) AssetEpoch(ctx context.Context) (uint64, error) {
	var n uint64
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='asset_epoch'").Scan(&n)
	})
	return n, err
}

func (s *Store) SourceEpoch(ctx context.Context, id string) (uint64, error) {
	var n uint64
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id=?), 0)", id).Scan(&n)
	})
	return n, err
}
