package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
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
	now := time.Now().UnixMilli()
	e := s.view(ctx, func(q queryer) error {
		rows, e := q.QueryContext(ctx, `SELECT j.asset
 FROM semantic_jobs j
 CROSS JOIN live_assets a ON a.id=j.asset AND a.revision=j.revision
 LEFT JOIN derived_state d ON d.singleton=1
 LEFT JOIN organization_execution x ON x.asset=j.asset
 WHERE (x.asset IS NULL OR x.token='' OR x.expires<=? OR x.revision<>a.revision OR x.generation<>coalesce(d.generation,'')
  OR NOT EXISTS(SELECT 1 FROM access_header h WHERE h.singleton=1 AND h.system=x.system AND h.revision=x.principal_revision AND h.deletion_epoch=x.deletion_epoch AND h.stopping=0))
 ORDER BY a.updated,j.asset LIMIT ?`, now, limit)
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

type ShortVectorCandidate struct {
	Meta           contract.AssetMeta
	Generation     string
	Space          string
	SourceEpoch    uint64
	ExpectedHeadID string
}

// ShortVectorCandidates selects pending live assets up to maxBytes that are not
// held by an active valid external lease, have no prepared semantic work or
// accepted semantic result in the active generation, and still lack a vector.
func (s *Store) ShortVectorCandidates(ctx context.Context, maxBytes int64, limit int, afterAsset string) ([]ShortVectorCandidate, error) {
	return s.ShortVectorCandidatesAt(ctx, maxBytes, limit, afterAsset, time.Now().UnixMilli())
}

func (s *Store) ShortVectorCandidatesAt(ctx context.Context, maxBytes int64, limit int, afterAsset string, nowUnixMilli int64) ([]ShortVectorCandidate, error) {
	if limit <= 0 {
		return nil, nil
	}
	var out []ShortVectorCandidate
	now := nowUnixMilli
	err := s.view(ctx, func(q queryer) error {
		var genID, space string
		var genSeq int64
		e := q.QueryRowContext(ctx, `SELECT d.generation,g.seq,g.space FROM derived_state d JOIN generations g ON g.id=d.generation WHERE d.singleton=1`).Scan(&genID, &genSeq, &space)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		rows, e := q.QueryContext(ctx, `SELECT `+assetColumns+`,
 coalesce((SELECT revision FROM source_epochs WHERE id=a.id),0),
 coalesce((SELECT organization FROM organization_heads WHERE gen_id=? AND asset=a.id), coalesce(o.id,0)),
 coalesce(o.id,0), coalesce(o.work_id,''), coalesce(o.status,'')
 FROM semantic_jobs j
 CROSS JOIN live_assets a ON a.id=j.asset AND a.revision=j.revision
 CROSS JOIN payloads p ON p.id=a.payload
 LEFT JOIN organization_execution x ON x.asset=j.asset
 LEFT JOIN organizations o ON o.gen_id=? AND o.asset=a.id AND o.state='active'
 WHERE j.asset>? AND p.content_bytes>0 AND p.content_bytes<=?
  AND (x.asset IS NULL OR x.token='' OR x.expires<=? OR x.revision<>a.revision OR x.generation<>?
   OR NOT EXISTS(SELECT 1 FROM access_header h WHERE h.singleton=1 AND h.system=x.system AND h.revision=x.principal_revision AND h.deletion_epoch=x.deletion_epoch AND h.stopping=0))
  AND (o.id IS NULL OR (o.revision=a.revision AND o.work_id='' AND o.status='pending' AND NOT EXISTS(SELECT 1 FROM vectors v WHERE v.organization=o.id)))
 ORDER BY j.asset LIMIT ?`, genSeq, genSeq, afterAsset, maxBytes, now, genID, limit)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var m contract.AssetMeta
			var created, updated, workID, status string
			var lifecycleInt, tierInt int
			var srcEpoch uint64
			var headID, orgID int64
			if e := rows.Scan(&m.ID, &m.Revision, &created, &updated, &m.Kind, &lifecycleInt, &tierInt, &m.ArchivedAt, &m.ArchiveOp, &m.ContentBytes, &m.ContentSHA256, &srcEpoch, &headID, &orgID, &workID, &status); e != nil {
				return e
			}
			m.LifecycleState = decodeLifecycleState(lifecycleInt)
			m.RetrievalTier = decodeRetrievalTier(tierInt)
			if orgID != 0 {
				var hdrBlob []byte
				if e := q.QueryRowContext(ctx, "SELECT data FROM organization_headers WHERE organization=?", orgID).Scan(&hdrBlob); e == nil {
					if ch, dErr := decodeCompactHeaderBlob(hdrBlob); dErr == nil && ch.Receipt != nil {
						continue
					}
				}
			}
			m.CreatedAt, e = time.Parse(time.RFC3339Nano, created)
			if e != nil {
				return e
			}
			m.UpdatedAt, e = time.Parse(time.RFC3339Nano, updated)
			if e != nil {
				return e
			}
			out = append(out, ShortVectorCandidate{
				Meta:           m,
				Generation:     genID,
				Space:          space,
				SourceEpoch:    srcEpoch,
				ExpectedHeadID: formatIntID(headID),
			})
		}
		return rows.Err()
	})
	return out, err
}

// NextShortVectorLeaseWake returns the earliest expiration timestamp among
// active valid organization leases currently holding pending <=maxBytes assets
// without vectors.
func (s *Store) NextShortVectorLeaseWake(ctx context.Context, maxBytes int64) (time.Time, bool, error) {
	return s.NextShortVectorLeaseWakeAfter(ctx, maxBytes, time.Now().UnixMilli())
}

// NextShortVectorLeaseWakeAfter uses the exact `afterUnixMilli` boundary from
// the start of the preceding candidate scan so any lease that was still valid
// during the scan (`x.expires > afterUnixMilli`) is guaranteed to be observed
// here even if it expires between the two queries.
func (s *Store) NextShortVectorLeaseWakeAfter(ctx context.Context, maxBytes int64, afterUnixMilli int64) (time.Time, bool, error) {
	var foundExpiry int64
	var found bool
	err := s.view(ctx, func(q queryer) error {
		var genID string
		var genSeq int64
		e := q.QueryRowContext(ctx, `SELECT d.generation,g.seq FROM derived_state d JOIN generations g ON g.id=d.generation WHERE d.singleton=1`).Scan(&genID, &genSeq)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		rows, e := q.QueryContext(ctx, `SELECT x.expires, coalesce(o.id,0)
 FROM organization_execution x
 CROSS JOIN semantic_jobs j ON j.asset=x.asset
 CROSS JOIN live_assets a ON a.id=j.asset AND a.revision=j.revision
 CROSS JOIN payloads p ON p.id=a.payload
 LEFT JOIN organizations o ON o.gen_id=? AND o.asset=a.id AND o.state='active'
 WHERE p.content_bytes>0 AND p.content_bytes<=?
  AND x.token<>'' AND x.expires>? AND x.revision=a.revision AND x.generation=?
  AND EXISTS(SELECT 1 FROM access_header h WHERE h.singleton=1 AND h.system=x.system AND h.revision=x.principal_revision AND h.deletion_epoch=x.deletion_epoch AND h.stopping=0)
  AND (o.id IS NULL OR (o.revision=a.revision AND o.work_id='' AND o.status='pending' AND NOT EXISTS(SELECT 1 FROM vectors v WHERE v.organization=o.id)))
 ORDER BY x.expires ASC`,
			genSeq, maxBytes, afterUnixMilli, genID)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var exp, orgID int64
			if e := rows.Scan(&exp, &orgID); e != nil {
				return e
			}
			if orgID != 0 {
				var hdrBlob []byte
				if e := q.QueryRowContext(ctx, "SELECT data FROM organization_headers WHERE organization=?", orgID).Scan(&hdrBlob); e == nil {
					if ch, dErr := decodeCompactHeaderBlob(hdrBlob); dErr == nil && ch.Receipt != nil {
						continue
					}
				}
			}
			if exp > 0 {
				foundExpiry = exp
				found = true
				return nil
			}
		}
		return rows.Err()
	})
	if err != nil || !found {
		return time.Time{}, false, err
	}
	return time.UnixMilli(foundExpiry), true, nil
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
