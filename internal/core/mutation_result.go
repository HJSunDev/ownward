package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

type mutationItem struct {
	meta  contract.AssetMeta
	known []boundedstore.RuneInterval
	runes int64
	epoch uint64
}

func jsonUnits(v any) (int, error) {
	raw, err := json.Marshal(v)
	return hostVisibleUnits(string(raw)), err
}

func (s *StreamingAssets) mutationResult(ctx context.Context, op contract.OperationIdentity, tool string, args streamjson.Node, outcomes []contract.MutationOutcome) (*contract.StreamResult, error) {
	batch := tool == "ownward_create_batch"
	complete := tool != "ownward_update"
	var submitted []boundedstore.RuneInterval
	if !complete {
		content, has, err := args.Field("content")
		if err != nil {
			return nil, err
		}
		complete = has && content.Kind == '"'
		if _, patches, err := args.Field("patches"); err != nil {
			return nil, err
		} else if patches {
			submitted, err = s.Store.PatchReceiptRanges(ctx, op)
			if err != nil {
				return nil, err
			}
		}
	}
	return s.buildRetrieval(ctx, func(ctx context.Context, w io.Writer) error {
		items := make([]mutationItem, len(outcomes))
		results := make([]contract.MutationBatchResult, len(outcomes))
		for i, o := range outcomes {
			if o.Error != "" {
				if !batch {
					return errors.New(o.Error)
				}
				results[i].Error = truncate(o.Error, 256)
				continue
			}
			m, err := s.Store.ReadAssetMeta(ctx, o.Asset.ID, o.Asset.Revision)
			if errors.Is(err, boundedstore.ErrNotFound) {
				const stale = "操作已提交，原结果已更新或遗忘"
				if !batch {
					return errors.New(stale)
				}
				results[i].Error = stale
				continue
			}
			if err != nil {
				return err
			}
			coords, err := s.Store.TextCoordinates(ctx, m.ID, false, false)
			if err != nil {
				return err
			}
			known := submitted
			if complete {
				known = []boundedstore.RuneInterval{{Start: 0, End: coords.Runes}}
			}
			state, err := s.organizationStatus(ctx, m.ID)
			if err != nil {
				return err
			}
			// 用等长摘要和实际纪元预留依据长度。下方只遍历一次更正集合，再替换为真实依据。
			epoch, err := s.Store.SourceEpoch(ctx, m.ID)
			if err != nil {
				return err
			}
			reserve, err := encodeProductBasis(ctx, m, m.ContentSHA256, m.ContentSHA256, epoch, 0, coords.Runes)
			if err != nil {
				return err
			}
			r := &contract.MutationResult{ID: m.ID, Revision: m.Revision, Organization: contract.OrganizationState{Status: state.Status}, Basis: reserve, HasUnshownClarifications: true}
			if tool == "ownward_update" {
				r.UpdatedAt = m.UpdatedAt
			} else {
				r.CreatedAt = m.CreatedAt
			}
			results[i].Result = r
			items[i] = mutationItem{m, known, coords.Runes, epoch}
		}
		envelope := func() any {
			if batch {
				return struct {
					Results []contract.MutationBatchResult `json:"results"`
				}{results}
			}
			return results[0].Result
		}
		used, err := jsonUnits(envelope())
		if err != nil {
			return err
		}
		const maxUnits = 48000
		for i, info := range items {
			r := results[i].Result
			if r == nil {
				continue
			}
			before, err := jsonUnits(r)
			if err != nil {
				return err
			}
			room := maxUnits - used
			if room < 0 {
				return errors.New("回执固定字段超出预算")
			}
			notes, digest, hidden, err := s.inlineNotes(ctx, info.meta, info.known, min(16000, max(0, room-32)))
			if err != nil {
				return err
			}
			r.Clarifications, r.HasUnshownClarifications = notes, hidden
			r.Basis = ""
			if !hidden {
				r.Basis, err = s.basisAtEpoch(ctx, info.meta, digest, 0, info.runes, info.epoch)
				if err != nil {
					return err
				}
			}
			now, err := jsonUnits(r)
			if err != nil {
				return err
			}
			room -= now - before
			if room > 16 {
				doc, e := s.detailsDocument(ctx, info.meta)
				if e != nil {
					return e
				}
				n, ok, e := doc.Root().Field("contexts")
				if e == nil && ok && n.Kind == '[' && n.Count > 0 && n.End-n.Start <= int64(4*(room-16)) {
					e = n.DecodeSmall(&r.Contexts, int64(4*room))
					if e == nil {
						with, er := jsonUnits(r)
						if er != nil {
							e = er
						} else if with-now > room {
							r.Contexts = nil
						} else {
							now = with
						}
					}
				}
				doc.Close()
				if e != nil {
					return e
				}
			}
			used += now - before
		}
		if used > maxUnits {
			return errors.New("回执超过字符预算")
		}
		return writeJSON(w, envelope())
	})
}
