package boundedstore

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strconv"
	"strings"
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

// RecordHeader reads normalized, bounded semantic fields directly from compact
// organization_headers without opening or scanning organization_chunks.
func (s *Store) RecordHeader(ctx context.Context, v OrganizationVersion) (derived.Record, error) {
	var out derived.Record
	orgID, err := parseIntID(v.ID)
	if err != nil {
		return out, sql.ErrNoRows
	}
	err = s.view(ctx, func(q queryer) error {
		var readErr error
		out, _, readErr = readOrganizationHeader(ctx, q, orgID, v.Snapshot)
		return readErr
	})
	return out, err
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
 WHERE `+visibleSemanticJob+` AND (x.asset IS NULL OR x.token='' OR x.expires<=? OR x.revision<>a.revision OR x.generation<>coalesce(d.generation,'')
  OR NOT EXISTS(SELECT 1 FROM access_header h WHERE h.singleton=1 AND h.system=x.system AND h.revision=x.principal_revision AND h.stopping=0))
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
	Meta                   contract.AssetMeta
	Generation, Space      string
	SourceEpoch            uint64
	ExpectedHeadID, Cursor string
}

// Work is selected by the actual vector gap, independently of deep semantic jobs.
// The two-part cursor keeps active assets first without skipping archived IDs.
const baseVectorCohortSQL = `SELECT ` + assetColumns + `,g.id,g.space,
  coalesce(e.revision,0),coalesce(h.organization,o.id,0)
  FROM derived_state d JOIN generations g ON g.id=d.generation
  CROSS JOIN searchable_assets a CROSS JOIN payloads p ON p.id=a.payload
  LEFT JOIN source_epochs e ON e.id=a.id
  LEFT JOIN organizations o ON o.gen_id=g.seq AND o.asset=a.id AND o.state='active'
  LEFT JOIN organization_heads h ON h.gen_id=g.seq AND h.asset=a.id
  LEFT JOIN organization_execution x ON x.asset=a.id
  WHERE d.singleton=1 AND a.lifecycle_state=? AND a.id>?
    AND NOT EXISTS(SELECT 1 FROM vectors v WHERE v.organization=o.id AND o.revision=a.revision AND o.source_epoch=coalesce(e.revision,0))
    AND (x.asset IS NULL OR x.token='' OR x.expires<=? OR x.revision<>a.revision OR x.generation<>g.id OR
      NOT EXISTS(SELECT 1 FROM access_header ah WHERE ah.singleton=1 AND ah.system=x.system AND ah.revision=x.principal_revision AND ah.stopping=0))
  ORDER BY a.id LIMIT ?`

func (s *Store) BaseVectorCandidates(ctx context.Context, limit int, after string, now int64) ([]ShortVectorCandidate, error) {
	if limit <= 0 {
		return nil, nil
	}
	state, id := 0, ""
	if after != "" {
		stateText, asset, ok := strings.Cut(after, "\x00")
		if !ok || (stateText != "0" && stateText != "1") {
			return nil, errors.New("向量工作游标无效")
		}
		if stateText == "1" {
			state = 1
		}
		id = asset
	}
	var candidates []ShortVectorCandidate
	err := s.view(ctx, func(q queryer) error {
		readCohort := func(cohort int, cursor string) error {
			rows, err := q.QueryContext(ctx, baseVectorCohortSQL, cohort, cursor, now, limit-len(candidates))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var c ShortVectorCandidate
				m := &c.Meta
				var created, updated string
				var lifecycle, tier int
				var head int64
				if err = rows.Scan(&m.ID, &m.Revision, &created, &updated, &m.Kind, &lifecycle, &tier, &m.ArchivedAt, &m.ArchiveOp, &m.ContentBytes, &m.ContentSHA256, &c.Generation, &c.Space, &c.SourceEpoch, &head); err != nil {
					return err
				}
				m.LifecycleState = decodeLifecycleState(lifecycle)
				m.RetrievalTier = decodeRetrievalTier(tier)
				if m.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
					return err
				}
				if m.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated); err != nil {
					return err
				}
				c.ExpectedHeadID = formatIntID(head)
				c.Cursor = strconv.Itoa(lifecycle) + "\x00" + m.ID
				candidates = append(candidates, c)
			}
			return rows.Err()
		}
		if e := readCohort(state, id); e != nil {
			return e
		}
		if state == 0 && len(candidates) < limit {
			return readCohort(1, "")
		}
		return nil
	})
	return candidates, err
}

func (s *Store) NextBaseVectorLeaseWake(ctx context.Context, after int64) (time.Time, bool, error) {
	var expiry sql.NullInt64
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, `SELECT min(x.expires)
 FROM organization_execution x JOIN searchable_assets a ON a.id=x.asset AND a.revision=x.revision
 JOIN derived_state d ON d.generation=x.generation JOIN generations g ON g.id=d.generation
 JOIN access_header ah ON ah.system=x.system AND ah.revision=x.principal_revision AND ah.stopping=0
 WHERE x.token<>'' AND x.expires>? AND NOT EXISTS(SELECT 1 FROM organizations o JOIN vectors v ON v.organization=o.id
 WHERE o.asset=a.id AND o.gen_id=g.seq AND o.revision=a.revision AND o.state='active' AND o.source_epoch=coalesce((SELECT revision FROM source_epochs WHERE id=a.id),0))`, after).Scan(&expiry)
	})
	return time.UnixMilli(expiry.Int64), expiry.Valid, err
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
