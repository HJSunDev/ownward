package boundedstore

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"math"
	"strconv"

	"github.com/HJSunDev/ownward/internal/semantics"
)

// InitializeGeneration initializes a new empty store or a legitimately
// stripped empty-derived store (e.g. after ordinary backup restore). Existing
// stores with derived generations change vector spaces through staged
// generations, never silent replacement.
func (s *Store) InitializeGeneration(ctx context.Context, space string) (string, error) {
	s.organizationMu.Lock()
	defer s.organizationMu.Unlock()
	generation, current, e := s.Generation(ctx)
	if e == nil {
		if current != space {
			return "", errors.New("向量空间已变化，必须重建派生世代")
		}
		return generation, nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return "", e
	}
	id, e := newID()
	if e != nil {
		return "", e
	}
	e = s.writeVectorInputs(ctx, func(tx *sql.Tx) error {
		if e := checkAccess(ctx, tx); e != nil {
			return e
		}
		var count int
		if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM searchable_assets").Scan(&count); e != nil {
			return e
		}
		if count != 0 {
			// Permit bootstrapping the first generation ONLY when the store is
			// explicitly marked empty-derived (stripped ordinary backup restore)
			// and physically holds zero generations, organizations, and vectors.
			var derivedMode string
			modeErr := tx.QueryRowContext(ctx, "SELECT value FROM store_compat WHERE key='derived_state_mode'").Scan(&derivedMode)
			var genCount, orgCount, vecCount int
			if modeErr == nil && derivedMode == DerivedStateEmpty {
				if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM generations").Scan(&genCount); e != nil {
					return e
				}
				if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM organizations").Scan(&orgCount); e != nil {
					return e
				}
				if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM vectors").Scan(&vecCount); e != nil {
					return e
				}
			}
			if modeErr != nil || derivedMode != DerivedStateEmpty || genCount != 0 || orgCount != 0 || vecCount != 0 {
				return errors.New("已有资产需通过派生世代构建接入")
			}
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO generations(id,space,state) VALUES(?,?,'active')", id, space); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO derived_state VALUES(1,?,1)", id); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('derived_state_mode',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", DerivedStatePopulated); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('derived_schema',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", CurrentDerivedSchema); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, "INSERT INTO store_compat(key,value) VALUES('derived_layout',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", strconv.Itoa(CurrentDerivedLayout))
		return e
	})
	return id, e
}

func (s *Store) RawEmbedding(ctx context.Context, v OrganizationVersion) ([]float32, error) {
	orgID, err := parseIntID(v.ID)
	if err != nil {
		return nil, nil
	}
	var out []float32
	e := s.view(ctx, func(q queryer) error {
		var data, digest []byte
		e := q.QueryRowContext(ctx, "SELECT data,digest FROM vectors WHERE organization=?", orgID).Scan(&data, &digest)
		if errors.Is(e, sql.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		raw, e := decodeRawVectorBytes(data, digest)
		if e != nil {
			return e
		}
		out = make([]float32, vectorDimensions)
		for i := range out {
			out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
		}
		return nil
	})
	return out, e
}

func (s *Store) ReferencesCurrent(ctx context.Context, generation string, refs []semantics.CandidateReference) error {
	return s.view(ctx, func(q queryer) error {
		var genSeq int64
		hasGen := false
		if len(refs) > 0 {
			if e := q.QueryRowContext(ctx, "SELECT seq FROM generations WHERE id=?", generation).Scan(&genSeq); e == nil {
				hasGen = true
			} else if !errors.Is(e, sql.ErrNoRows) {
				return e
			}
		}
		for _, ref := range refs {
			var revision, curEpoch uint64
			if e := q.QueryRowContext(ctx, "SELECT a.revision, coalesce((SELECT revision FROM source_epochs WHERE id=a.id), 0) FROM live_assets a WHERE a.id=?", ref.ID).Scan(&revision, &curEpoch); e != nil {
				return e
			}
			if ref.Revision == 0 || revision != ref.Revision {
				return errors.New("语义实际输入版本已变化")
			}
			if ref.SourceEpoch == 0 || curEpoch != ref.SourceEpoch {
				return errors.New("语义实际输入更正状态已变化")
			}
			if c := activeCollector(ctx); c != nil {
				if e := c.record(ref.ID, curEpoch, 0); e != nil {
					return e
				}
			}
			if ref.OrganizationSnapshot != "" {
				if !hasGen {
					return sql.ErrNoRows
				}
				var orgID int64
				var snapshot string
				if e := q.QueryRowContext(ctx, "SELECT id,snapshot FROM organizations WHERE gen_id=? AND asset=? AND state='active'", genSeq, ref.ID).Scan(&orgID, &snapshot); e != nil {
					return e
				}
				if snapshot != ref.OrganizationSnapshot {
					return errors.New("语义实际组织输入已变化")
				}
				ok, e := organizationInputsCurrent(ctx, q, orgID)
				if e != nil {
					return e
				}
				if !ok {
					return errors.New("语义实际组织输入已失效")
				}
			}
		}
		return nil
	})
}

func (s *Store) DependsOn(ctx context.Context, v OrganizationVersion, id string) (bool, error) {
	orgID, err := parseIntID(v.ID)
	if err != nil {
		return false, nil
	}
	var yes bool
	e := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM dependencies WHERE organization=? AND asset=?)", orgID, id).Scan(&yes)
	})
	return yes, e
}

func (s *Store) HasVectors(ctx context.Context) (bool, error) {
	var yes bool
	e := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM derived_state d
 JOIN generations g ON g.id=d.generation
 JOIN organizations o ON o.gen_id=g.seq AND o.state='active'
 JOIN vectors v ON v.organization=o.id
 WHERE d.singleton=1
)`).Scan(&yes)
	})
	return yes, e
}
