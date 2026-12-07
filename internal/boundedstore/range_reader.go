package boundedstore

import (
	"context"
	"errors"
	"io"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

func (s *Store) OpenRange(ctx context.Context, id string, revision uint64, start, end int64) (io.ReadCloser, error) {
	return s.OpenRangeScope(ctx, id, revision, start, end, false)
}

func (s *Store) OpenRangeScope(ctx context.Context, id string, revision uint64, start, end int64, includeArchived bool) (io.ReadCloser, error) {
	release, e := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, 2*ChunkBytes, false)
	if e != nil {
		return nil, e
	}
	q, done, e := s.snapshotReader(ctx)
	if e != nil {
		release()
		return nil, e
	}
	finish := func() { done(); release() }
	viewName := "live_assets"
	if includeArchived {
		viewName = "searchable_assets"
	}
	var payload string
	var length int64
	var lifecycleInt int
	e = q.QueryRowContext(ctx, "SELECT a.payload,p.content_bytes,a.lifecycle_state FROM "+viewName+" a JOIN payloads p ON p.id=a.payload WHERE a.id=? AND a.revision=?", id, revision).Scan(&payload, &length, &lifecycleInt)
	if e != nil {
		finish()
		return nil, e
	}
	if includeArchived && lifecycleInt == 1 {
		recordDeliveryAllowArchived(ctx)
	}
	if start < 0 || end < start || end > length {
		finish()
		return nil, errors.New("原文区间无效")
	}
	rows, e := q.QueryContext(ctx, `SELECT substr(bytes,max(0,?-ordinal*65536)+1,min(length(bytes),?-ordinal*65536)-max(0,?-ordinal*65536)) FROM content_chunks WHERE payload=? AND part=0 AND ordinal>=? AND ordinal<=? AND ?<? ORDER BY ordinal`, start, end, start, payload, start/ChunkBytes, max(0, end-1)/ChunkBytes, start, end)
	if e != nil {
		finish()
		return nil, e
	}
	return &chunkReader{ctx: ctx, rows: rows, release: finish}, nil
}
