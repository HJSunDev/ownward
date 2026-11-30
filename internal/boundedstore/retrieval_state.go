package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"io"

	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

type RetrievalStamp struct {
	Assets, Derived uint64
	Generation      string
}

func (s *Store) RetrievalStamp(ctx context.Context) (RetrievalStamp, error) {
	var out RetrievalStamp
	err := s.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='asset_epoch'").Scan(&out.Assets); e != nil {
			return e
		}
		e := q.QueryRowContext(ctx, "SELECT generation,epoch FROM derived_state WHERE singleton=1").Scan(&out.Generation, &out.Derived)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		return e
	})
	return out, err
}

func (s *Store) AuthorizeRetrieval(ctx context.Context, before RetrievalStamp) error {
	// Deliberately acquire a fresh reader, not the query's former read snapshot.
	c, done, e := s.reader(ctx)
	if e != nil {
		return e
	}
	defer done()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if e = checkAccess(ctx, c); e != nil {
		return e
	}
	var now RetrievalStamp
	if e = c.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='asset_epoch'").Scan(&now.Assets); e != nil {
		return e
	}
	e = c.QueryRowContext(ctx, "SELECT generation,epoch FROM derived_state WHERE singleton=1").Scan(&now.Generation, &now.Derived)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if before != now {
		return errors.New("检索资料已变化，请重新获取")
	}
	return ctx.Err()
}

// RecordHeader reads normalized, bounded semantic fields directly from compact
// organization_headers without opening or scanning organization_chunks.
func (s *Store) RecordHeader(ctx context.Context, v OrganizationVersion) (derived.Record, error) {
	var out derived.Record
	orgID, err := parseIntID(v.ID)
	if err != nil {
		return out, sql.ErrNoRows
	}
	var blob []byte
	var asset, snapshot, status, genSpace string
	var revision, sourceEpoch uint64
	e := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, `SELECT h.data,o.asset,o.revision,o.source_epoch,o.snapshot,o.status,g.space
 FROM organization_headers h
 JOIN organizations o ON o.id=h.organization
 JOIN generations g ON g.seq=o.gen_id
 WHERE h.organization=?`, orgID).Scan(&blob, &asset, &revision, &sourceEpoch, &snapshot, &status, &genSpace)
	})
	if e != nil {
		return out, e
	}
	ch, e := decodeCompactHeaderBlob(blob)
	if e != nil {
		return out, e
	}
	if v.Snapshot != "" {
		snapshot = v.Snapshot
	}
	out = reconstructHeaderRecord(ch, asset, revision, snapshot, status, genSpace)
	out.SourceEpoch = sourceEpoch
	return out, nil
}

func (s *Store) PendingAssets(ctx context.Context, limit int) ([]string, error) {
	if limit < 1 || limit > 20 {
		return nil, errors.New("语义工作数量必须介于一和二十之间")
	}
	var out []string
	e := s.view(ctx, func(q queryer) error {
		rows, e := q.QueryContext(ctx, "SELECT j.asset FROM semantic_jobs j JOIN live_assets a ON a.id=j.asset AND a.revision=j.revision AND a.deleted=0 AND NOT EXISTS(SELECT 1 FROM organization_execution x WHERE x.asset=j.asset) ORDER BY a.updated,j.asset LIMIT ?", limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				return e
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	return out, e
}

func (s *Store) CopyOrganizationInventory(ctx context.Context, v OrganizationVersion, w io.Writer) error {
	orgID, err := parseIntID(v.ID)
	if err != nil {
		return sql.ErrNoRows
	}
	c, done, e := s.snapshotReader(ctx)
	if e != nil {
		return e
	}
	var hdrBlob []byte
	if e = c.QueryRowContext(ctx, "SELECT data FROM organization_headers WHERE organization=?", orgID).Scan(&hdrBlob); e != nil {
		done()
		return e
	}
	ch, e := decodeCompactHeaderBlob(hdrBlob)
	if e != nil {
		done()
		return e
	}
	if !ch.HasOrg {
		done()
		_, e = io.WriteString(w, "null")
		return e
	}
	rows, e := c.QueryContext(ctx, "SELECT bytes FROM organization_chunks WHERE organization=? ORDER BY ordinal", orgID)
	if e != nil {
		done()
		return e
	}
	cr := &chunkReader{ctx: ctx, rows: rows, release: done}
	doc, e := streamjson.Parse(ctx, s.directory, &defaultNullReader{src: cr}, resourcebudget.FromContext(ctx, s.budget), 256*resourcebudget.MiB)
	_ = cr.Close()
	if e != nil {
		return e
	}
	defer doc.Close()
	org := doc.Root()
	if org.Kind == 'n' {
		_, e = io.WriteString(w, "null")
		return e
	}
	if _, e = io.WriteString(w, "{"); e != nil {
		return e
	}
	for i, key := range []string{"schema", "snapshot", "units"} {
		if i > 0 {
			if _, e = io.WriteString(w, ","); e != nil {
				return e
			}
		}
		if _, e = io.WriteString(w, `"`+key+`":`); e != nil {
			return e
		}
		n, ok, fErr := org.Field(key)
		if fErr != nil {
			return fErr
		}
		if !ok {
			if _, e = io.WriteString(w, "null"); e != nil {
				return e
			}
		} else if e = n.Copy(w); e != nil {
			return e
		}
	}
	_, e = io.WriteString(w, `,"links":null}`)
	return e
}
