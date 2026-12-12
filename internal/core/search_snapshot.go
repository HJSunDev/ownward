package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
)

func (s *StreamingAssets) searchNeighbors(ctx context.Context, generation string, seeds []string, limit int, filterContexts bool) ([]boundedstore.Edge, error) {
	if len(seeds) == 0 {
		return nil, nil
	}
	var matches []boundedstore.Edge
	err := s.Store.WalkNavigation(ctx, generation, seeds, nil, 1, boundedstore.NavigationPath{}, func(ctx context.Context, edge boundedstore.Edge, _ [2]int64, _ boundedstore.NavigationPath) (bool, bool, error) {
		if filterContexts {
			for _, id := range []string{edge.SourceID, edge.TargetID} {
				ok, e := s.Store.MatchesEffectiveContexts(ctx, generation, id, nil)
				if e != nil || !ok {
					return false, false, e
				}
			}
		}
		matches = append(matches, edge)
		return true, len(matches) >= limit, nil
	})
	return matches, err
}

type rankedSourceVersion struct {
	ID                                      string
	Revision, Epoch                         uint64
	Lifecycle, Tier, Organization, Snapshot string
}

func (s *StreamingAssets) searchRankDigest(ctx context.Context, generation, scope string, ordered []candidateHitSpec) (string, error) {
	hash := sha256.New()
	enc := json.NewEncoder(hash)
	known := make(map[string]rankedSourceVersion, len(ordered))
	version := func(id string, usesOrg bool) (rankedSourceVersion, error) {
		if v, ok := known[id]; ok && usesOrg {
			return v, nil
		}
		var v rankedSourceVersion
		m, err := s.Store.ReadAssetMetaScope(ctx, id, 0, scope != contract.LifecycleActive)
		if err != nil {
			return v, err
		}
		v.ID, v.Revision, v.Lifecycle, v.Tier = m.ID, m.Revision, m.LifecycleState, m.RetrievalTier
		v.Epoch, err = s.Store.SourceEpoch(ctx, id)
		if err != nil {
			return v, err
		}
		if generation != "" && usesOrg {
			org, e := s.Store.CurrentOrganizationScope(ctx, generation, id, scope != contract.LifecycleActive)
			if e != nil && !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, boundedstore.ErrNotFound) {
				return v, e
			}
			v.Organization, v.Snapshot = org.ID, org.Snapshot
		}
		if usesOrg {
			known[id] = v
		}
		return v, nil
	}
	for _, hit := range ordered {
		v, err := version(hit.id, true)
		if err != nil {
			return "", err
		}
		if err = enc.Encode(v); err != nil {
			return "", err
		}
		if err = enc.Encode(hit.score); err != nil {
			return "", err
		}
		if err = enc.Encode(hit.signals); err != nil {
			return "", err
		}
		if err = enc.Encode(len(hit.rankEdges) + len(hit.relationEdges)); err != nil {
			return "", err
		}
		for _, edge := range append(hit.rankEdges, hit.relationEdges...) {
			owner := edge.OwnerID
			if owner == "" {
				owner = edge.SourceID
			}
			ov, err := version(owner, edge.OwnerID != "")
			if err != nil {
				return "", err
			}
			id := ""
			if edge.Grounded != nil {
				id = edge.Grounded.ID
			}
			if err = enc.Encode([5]string{edge.SourceID, edge.TargetID, edge.Type, edge.Evidence, id}); err != nil {
				return "", err
			}
			if err = enc.Encode(ov); err != nil {
				return "", err
			}
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
