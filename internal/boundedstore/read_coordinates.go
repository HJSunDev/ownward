package boundedstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"unicode/utf8"

	"modernc.org/sqlite"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

const readCoordinatesIndex = `CREATE INDEX IF NOT EXISTS read_chunk_coordinates
 ON content_chunks(payload,part,ordinal,ownward_utf8_starts(bytes)) WHERE part=0`

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ownward_utf8_starts", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		var count int64
		switch chunk := args[0].(type) {
		case []byte:
			for _, b := range chunk {
				if utf8.RuneStart(b) {
					count++
				}
			}
		case string:
			for i := 0; i < len(chunk); i++ {
				if utf8.RuneStart(chunk[i]) {
					count++
				}
			}
		default:
			return nil, errors.New("正文分块无效")
		}
		return count, nil
	})
}

// TextCoordinates describes one immutable payload; the derived covering index
// contains only offsets and counts and is omitted from authoritative exports.
type TextCoordinates struct {
	Payload      string
	Revision     uint64
	Bytes, Runes int64
	Digest       string
}

func (s *Store) TextCoordinates(ctx context.Context, id string, original, includeArchived bool) (TextCoordinates, error) {
	var out TextCoordinates
	view := "live_assets"
	if includeArchived {
		view = "searchable_assets"
	}
	from := view + " a JOIN payloads p ON p.id=a.payload"
	revision := "a.revision"
	if original {
		from = view + " a JOIN asset_originals o ON o.asset=a.id JOIN payloads p ON p.id=o.payload"
		revision = "o.revision"
	}
	err := s.view(ctx, func(q queryer) error {
		if err := checkAccess(ctx, q); err != nil {
			return err
		}
		var lifecycle int
		err := q.QueryRowContext(ctx, "SELECT p.id,"+revision+",p.content_bytes,p.digest,a.lifecycle_state FROM "+from+" WHERE a.id=?", id).Scan(&out.Payload, &out.Revision, &out.Bytes, &out.Digest, &lifecycle)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if lifecycle == 1 {
			recordDeliveryAllowArchived(ctx)
		}
		if err = recordDeliveryAssetQueryer(ctx, q, id); err != nil {
			return err
		}
		return q.QueryRowContext(ctx, `SELECT coalesce(sum(ownward_utf8_starts(bytes)),0)
 FROM content_chunks INDEXED BY read_chunk_coordinates WHERE payload=? AND part=0`, out.Payload).Scan(&out.Runes)
	})
	return out, err
}

// Only the chunk containing the requested coordinate needs its bytes decoded.
func (s *Store) OpenVersionPart(ctx context.Context, id string, meta TextCoordinates, original, includeArchived bool, part int, start, end int64) (io.ReadCloser, error) {
	if part != 0 && part != 1 {
		return nil, errors.New("载荷部分无效")
	}
	release, err := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, 2*ChunkBytes, false)
	if err != nil {
		return nil, err
	}
	q, done, err := s.snapshotReader(ctx)
	if err != nil {
		release()
		return nil, err
	}
	finish := func() { done(); release() }
	view := "live_assets"
	if includeArchived {
		view = "searchable_assets"
	}
	query := "SELECT a.payload,a.revision,a.lifecycle_state FROM " + view + " a WHERE a.id=?"
	if original {
		query = "SELECT o.payload,o.revision,a.lifecycle_state FROM " + view + " a JOIN asset_originals o ON o.asset=a.id WHERE a.id=?"
	}
	var payload string
	var rev uint64
	var state int
	if err = checkAccess(ctx, q); err == nil {
		err = q.QueryRowContext(ctx, query, id).Scan(&payload, &rev, &state)
	}
	if err != nil || payload != meta.Payload || rev != meta.Revision {
		finish()
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return nil, ErrNotFound
	}
	if state == 1 {
		recordDeliveryAllowArchived(ctx)
	}
	if err = recordDeliveryAssetQueryer(ctx, q, id); err != nil {
		finish()
		return nil, err
	}
	var rows *sql.Rows
	if part == 1 {
		rows, err = q.QueryContext(ctx, "SELECT bytes FROM content_chunks WHERE payload=? AND part=1 ORDER BY ordinal", payload)
	} else {
		if start < 0 || end < start || end > meta.Bytes {
			finish()
			return nil, errors.New("正文区间无效")
		}
		rows, err = q.QueryContext(ctx, `SELECT substr(bytes,max(0,?-ordinal*65536)+1,min(length(bytes),?-ordinal*65536)-max(0,?-ordinal*65536))
 FROM content_chunks WHERE payload=? AND part=0 AND ordinal>=? AND ordinal<=? AND ?<? ORDER BY ordinal`, start, end, start, payload, start/ChunkBytes, max(0, end-1)/ChunkBytes, start, end)
	}
	if err != nil {
		finish()
		return nil, err
	}
	return &chunkReader{ctx: ctx, rows: rows, release: finish}, nil
}

func (s *Store) TextByteOffset(ctx context.Context, meta TextCoordinates, pos int64) (int64, error) {
	if pos < 0 || pos > meta.Runes {
		return 0, errors.New("原文字符偏移越界")
	}
	if pos == meta.Runes {
		return meta.Bytes, nil
	}
	if pos == 0 {
		return 0, nil
	}
	release, err := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, ChunkBytes, false)
	if err != nil {
		return 0, err
	}
	defer release()
	var offset int64
	err = s.view(ctx, func(q queryer) error {
		rows, err := q.QueryContext(ctx, `SELECT ordinal,ownward_utf8_starts(bytes)
 FROM content_chunks INDEXED BY read_chunk_coordinates WHERE payload=? AND part=0 ORDER BY ordinal`, meta.Payload)
		if err != nil {
			return err
		}
		defer rows.Close()
		var prior, ordinal, count int64
		for rows.Next() {
			if err = rows.Scan(&ordinal, &count); err != nil {
				return err
			}
			if pos < prior+count {
				if err = rows.Close(); err != nil {
					return err
				}
				var chunk []byte
				if err = q.QueryRowContext(ctx, "SELECT bytes FROM content_chunks WHERE payload=? AND part=0 AND ordinal=?", meta.Payload, ordinal).Scan(&chunk); err != nil {
					return err
				}
				for i, b := range chunk {
					if utf8.RuneStart(b) {
						if prior == pos {
							offset = ordinal*ChunkBytes + int64(i)
							return nil
						}
						prior++
					}
				}
				break
			}
			prior += count
		}
		if err = rows.Err(); err != nil {
			return err
		}
		return errors.New("原文坐标索引与载荷不一致")
	})
	return offset, err
}
