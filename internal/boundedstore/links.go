package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
)

type ExplicitLink struct {
	Ordinal            int64
	Target             string
	Type               string
	Qualifies          bool
	StartRune, EndRune int64
}

func (s *Store) StageLink(ctx context.Context, payload Staged, link ExplicitLink) error {
	if link.Ordinal < 0 || link.Target == "" || link.StartRune < 0 || link.EndRune < link.StartRune {
		return errors.New("明确关系定位无效")
	}
	relType := strings.TrimSpace(link.Type)
	if relType == "" {
		if link.Qualifies {
			relType = "qualifies"
		} else {
			relType = "related_to"
		}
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
			payload.ID, link.Ordinal, link.Target, relType, link.Qualifies, link.StartRune, link.EndRune)
		return err
	})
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
