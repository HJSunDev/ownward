package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

const originalsSchema = `
CREATE TABLE IF NOT EXISTS asset_originals(
 asset TEXT PRIMARY KEY, revision INTEGER NOT NULL,
 payload TEXT NOT NULL REFERENCES payloads(id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS original_payload ON asset_originals(payload);
`

var (
	ErrOriginalChanged        = errors.New("原件状态已变化，请重新读取")
	errOriginalStreamSnapshot = errors.New("原件流须在数据库读快照之外打开")
)

func ensureOutsideReadSnapshot(ctx context.Context) error {
	if _, ok := ctx.Value(snapshotKey{}).(snapshot); ok {
		return errOriginalStreamSnapshot
	}
	return nil
}

// OriginalRevision discovers retained source evidence without opening either payload.
func (s *Store) OriginalRevision(ctx context.Context, id string) (uint64, error) {
	return s.OriginalRevisionScope(ctx, id, false)
}

func (s *Store) OriginalRevisionScope(ctx context.Context, id string, includeArchived bool) (uint64, error) {
	revision, _, err := s.OriginalIdentity(ctx, id, includeArchived)
	return revision, err
}

func originalReference(instance, id string, revision uint64, payload string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s%c%s%c%d%c%s", instance, 0, id, 0, revision, 0, payload)
	return "orig1-" + hex.EncodeToString(h.Sum(nil))
}

func (s *Store) OriginalIdentity(ctx context.Context, id string, includeArchived bool) (uint64, string, error) {
	viewName := "live_assets"
	if includeArchived {
		viewName = "searchable_assets"
	}
	var revision uint64
	var payload, instance string
	err := s.view(ctx, func(q queryer) error {
		if e := checkAccess(ctx, q); e != nil {
			return e
		}
		var lifecycleInt int
		e := q.QueryRowContext(ctx, `SELECT COALESCE(o.revision,0), a.lifecycle_state, coalesce(o.payload,''),(SELECT value FROM store_meta WHERE key='instance_id') FROM `+viewName+` a
 LEFT JOIN asset_originals o ON o.asset=a.id WHERE a.id=?`, id).Scan(&revision, &lifecycleInt, &payload, &instance)
		if errors.Is(e, sql.ErrNoRows) {
			return ErrNotFound
		}
		if e == nil && includeArchived && lifecycleInt == 1 {
			recordDeliveryAllowArchived(ctx)
		}
		return e
	})
	if err != nil || revision == 0 {
		return revision, "", err
	}
	return revision, originalReference(instance, id, revision, payload), nil
}

// OpenOriginal streams separately retained source evidence under live-asset visibility and purge barriers.
func (s *Store) OpenOriginal(ctx context.Context, id string, details bool) (uint64, io.ReadCloser, error) {
	return s.OpenOriginalScope(ctx, id, details, false)
}

func (s *Store) OpenOriginalScope(ctx context.Context, id string, details, includeArchived bool) (uint64, io.ReadCloser, error) {
	if err := ensureOutsideReadSnapshot(ctx); err != nil {
		return 0, nil, err
	}
	part := 0
	if details {
		part = 1
	}
	viewName := "live_assets"
	if includeArchived {
		viewName = "searchable_assets"
	}
	var revision uint64
	var payload string
	var expectedBytes int64
	var expectedDigest string
	resolve := func(q queryer) (string, error) {
		if e := checkAccess(ctx, q); e != nil {
			return "", e
		}
		var rev uint64
		var p, dig string
		var expB int64
		var lifecycleInt int
		e := q.QueryRowContext(ctx, `SELECT o.revision, o.payload, a.lifecycle_state,
 CASE WHEN ?=0 THEN p.content_bytes ELSE p.details_bytes END,
 CASE WHEN ?=0 THEN p.digest ELSE '' END
 FROM asset_originals o
 JOIN `+viewName+` a ON a.id=o.asset
 JOIN payloads p ON p.id=o.payload
 WHERE o.asset=?`, part, part, id).Scan(&rev, &p, &lifecycleInt, &expB, &dig)
		if errors.Is(e, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		if e != nil {
			return "", e
		}
		if revision != 0 && (rev != revision || p != payload) {
			return "", ErrOriginalChanged
		}
		if includeArchived && lifecycleInt == 1 {
			recordDeliveryAllowArchived(ctx)
		}
		if e := recordDeliveryAssetQueryer(ctx, q, id); e != nil {
			return "", e
		}
		revision, payload = rev, p
		expectedBytes = expB
		expectedDigest = strings.TrimSpace(dig)
		return p, nil
	}
	if err := s.view(ctx, func(q queryer) error { _, e := resolve(q); return e }); err != nil {
		return 0, nil, err
	}
	r, err := s.openOriginalPart(ctx, part, expectedBytes, expectedDigest, resolve)
	return revision, r, err
}

type originalPartReader struct {
	s              *Store
	ctx            context.Context
	resolve        func(queryer) (string, error)
	part, ordinal  int
	seenBytes      int64
	expectedBytes  int64
	expectedDigest string
	hasher         hash.Hash
	buffer         []byte
	closed         bool
	release        func()
}

func (s *Store) openOriginalPart(ctx context.Context, part int, expectedBytes int64, expectedDigest string, resolve func(queryer) (string, error)) (io.ReadCloser, error) {
	if err := ensureOutsideReadSnapshot(ctx); err != nil {
		return nil, err
	}
	release, err := resourcebudget.FromContext(ctx, s.budget).Acquire(ctx, 2*ChunkBytes, false)
	if err != nil {
		return nil, err
	}
	var h hash.Hash
	if part == 0 && len(expectedDigest) == 64 {
		h = sha256.New()
	}
	return &originalPartReader{
		s:              s,
		ctx:            ctx,
		resolve:        resolve,
		part:           part,
		expectedBytes:  expectedBytes,
		expectedDigest: expectedDigest,
		hasher:         h,
		release:        release,
	}, nil
}

func (r *originalPartReader) Read(p []byte) (int, error) {
	if r.closed {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	err := r.s.view(r.ctx, func(q queryer) error {
		payload, e := r.resolve(q)
		if e != nil {
			return e
		}
		if len(r.buffer) == 0 {
			e = q.QueryRowContext(r.ctx, "SELECT bytes FROM content_chunks WHERE payload=? AND part=? AND ordinal=?", payload, r.part, r.ordinal).Scan(&r.buffer)
			if errors.Is(e, sql.ErrNoRows) {
				if r.seenBytes != r.expectedBytes {
					return fmt.Errorf("%w: 原件分块长度不一致（已读 %dB，预期 %dB）", io.ErrUnexpectedEOF, r.seenBytes, r.expectedBytes)
				}
				if r.hasher != nil && len(r.expectedDigest) == 64 && !strings.EqualFold(hex.EncodeToString(r.hasher.Sum(nil)), r.expectedDigest) {
					return fmt.Errorf("%w: 原件分块摘要与已提交权威记录不一致", io.ErrUnexpectedEOF)
				}
				return io.EOF
			}
			if e != nil {
				return e
			}
			r.ordinal++
			r.seenBytes += int64(len(r.buffer))
			if r.hasher != nil {
				_, _ = r.hasher.Write(r.buffer)
			}
		}
		return nil
	})
	if err != nil {
		_ = r.Close()
		return 0, err
	}
	n := copy(p, r.buffer)
	r.buffer = r.buffer[n:]
	return n, nil
}

func (r *originalPartReader) Close() error {
	r.closed = true
	r.buffer = nil
	if r.release != nil {
		r.release()
		r.release = nil
	}
	return nil
}
