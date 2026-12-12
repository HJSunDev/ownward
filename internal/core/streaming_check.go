package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func decodeInformationBasis(ref string) (informationBasis, error) {
	var b informationBasis
	if len(ref) > 2048 || !strings.HasPrefix(ref, "b1-") {
		return b, errors.New("依据格式无效")
	}
	data, e := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(ref, "b1-"))
	if e != nil {
		return b, e
	}
	e = json.Unmarshal(data, &b)
	return b, e
}
func (s *StreamingAssets) checkTool(ctx context.Context, n streamjson.Node) (*contract.StreamResult, error) {
	var refs []string
	values, ok, e := n.Field("bases")
	if e != nil || !ok {
		return nil, errors.New("缺少待核对依据")
	}
	if e = values.DecodeSmall(&refs, 256*1024); e != nil {
		return nil, e
	}
	if len(refs) < 1 || len(refs) > contract.MaxCheckItems {
		return nil, errors.New("每次核对一至六十四项依据")
	}
	return s.buildRetrieval(ctx, func(ctx context.Context, w io.Writer) error {
		page := contract.CheckResult{Results: make([]contract.InformationCheck, len(refs))}
		meta := make([]contract.AssetMeta, len(refs))
		for i, ref := range refs {
			item := contract.InformationCheck{Index: i, Status: "unverifiable"}
			page.Results[i] = item
			b, err := decodeInformationBasis(ref)
			if err != nil || b.Schema != contract.BasisSchema || b.System != contract.InformationSystem(ctx) || b.ID == "" || len(b.ID) > 256 || b.Revision == 0 || len(b.Content) != 64 || len(b.Notes) != 64 || b.Start < 0 || b.End <= b.Start || (b.Format != 0 && b.Format != 2) {
				continue
			}
			m, err := s.Store.ReadAssetMeta(ctx, b.ID, 0)
			if errors.Is(err, boundedstore.ErrNotFound) {
				item.Status = "unavailable"
				page.Results[i] = item
				continue
			}
			if err != nil {
				return err
			}
			same, err := s.matchesIssuedBasis(ctx, m, b)
			if err != nil {
				return err
			}
			item.SourceID = m.ID
			if same {
				item.Status = "unchanged"
			} else {
				item.Status = "changed"
				meta[i] = m
			}
			page.Results[i] = item
		}
		used, e := jsonUnits(page)
		if e != nil {
			return e
		}
		for i, m := range meta {
			if m.ID == "" {
				continue
			}
			room := 48000 - used - 48
			if room < 100 {
				break
			}
			notes, _, hidden, e := s.inlineNotes(ctx, m, nil, min(16000, room-90))
			if e != nil {
				return e
			}
			if len(notes) == 0 && !hidden {
				continue
			}
			detail := contract.CheckDetail{Index: i, Clarifications: notes, HasUnshownClarifications: hidden}
			size, e := jsonUnits(detail)
			if e != nil {
				return e
			}
			if size > room {
				break
			}
			page.Details = append(page.Details, detail)
			used += size + 32
		}
		return writeJSON(w, page)
	})
}

func (s *StreamingAssets) matchesIssuedBasis(ctx context.Context, m contract.AssetMeta, b informationBasis) (bool, error) {
	if b.Format == 2 {
		return s.currentProductBasis(ctx, m, b)
	}
	if b.Format != 0 || m.Revision != b.Revision {
		return false, nil
	}
	hash := sha256.New()
	if _, e := s.writeInformation(ctx, hash, m); e != nil {
		return false, e
	}
	if hex.EncodeToString(hash.Sum(nil)) != b.Content {
		return false, nil
	}
	if b.SourceEpoch != 0 {
		epoch, err := s.Store.SourceEpoch(ctx, m.ID)
		if err != nil || epoch != b.SourceEpoch {
			return false, err
		}
	}
	notes, err := s.legacyNotesDigest(ctx, m)
	return err == nil && b.Notes == notes, err
}

func (s *StreamingAssets) verifyInputAssetBasis(ctx context.Context, assetID string, wantRev uint64, ref string) (uint64, error) {
	curSys := contract.InformationSystem(ctx)
	b, err := decodeInformationBasis(strings.TrimSpace(ref))
	if err != nil || b.Schema != contract.BasisSchema || (curSys != "" && b.System == "") || b.System != curSys ||
		b.ID == "" || b.ID != assetID || b.Revision == 0 || b.Revision != wantRev ||
		len(b.Content) != 64 || len(b.Notes) != 64 || b.Start < 0 || b.End <= b.Start {
		return 0, errors.New("补充输入资产的读取依据（basis）格式、身份或版本无效")
	}
	m, err := s.Store.ReadAssetMeta(ctx, assetID, 0)
	if err != nil {
		return 0, err
	}
	if m.Revision != wantRev {
		return 0, errors.New("语义实际输入版本已变化")
	}
	ok, e := s.matchesIssuedBasis(ctx, m, b)
	if e != nil {
		return 0, e
	}
	if !ok || b.SourceEpoch == 0 {
		return 0, errors.New("该读取依据的内容或更正已发生变化")
	}
	return b.SourceEpoch, nil
}
