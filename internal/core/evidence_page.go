package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

type evidenceArgument struct {
	id        string
	malformed bool
}

func readEvidenceArguments(args streamjson.Node) ([]evidenceArgument, int, error) {
	contextRunes, e := integerField(args, "context_runes")
	if e != nil || contextRunes < 0 || contextRunes > 2000 {
		return nil, 0, errors.New("扩读邻域须在 0 至 2000 字符之间")
	}
	one, hasID, e := args.Field("id")
	if e != nil {
		return nil, 0, e
	}
	many, hasIDs, e := args.Field("ids")
	if e != nil {
		return nil, 0, e
	}
	if hasID == hasIDs {
		return nil, 0, errors.New("请使用 id 或 ids 指定要读取的证据")
	}
	var nodes []streamjson.Node
	if hasID {
		nodes = append(nodes, one)
	} else {
		if many.Kind != '[' || many.Count < 1 || many.Count > 16 {
			return nil, 0, errors.New("每次扩读一至十六项证据")
		}
		it := many.Children()
		for {
			v, e := it.Next()
			if e == io.EOF {
				break
			}
			if e != nil {
				return nil, 0, e
			}
			nodes = append(nodes, v)
		}
	}
	ids := make([]evidenceArgument, len(nodes))
	for i, n := range nodes {
		v, err := n.String(2048)
		if err != nil || strings.TrimSpace(v) == "" {
			ids[i] = evidenceArgument{fmt.Sprintf("invalid-item-%d", i), true}
		} else {
			ids[i] = evidenceArgument{id: v}
		}
	}
	return ids, contextRunes, nil
}

func (s *StreamingAssets) readEvidencePage(ctx context.Context, args streamjson.Node) (*contract.StreamResult, error) {
	ids, around, err := readEvidenceArguments(args)
	if err != nil {
		return nil, err
	}
	return s.buildRetrieval(ctx, func(ctx context.Context, w io.Writer) error {
		page := contract.EvidenceReadPage{Items: []contract.EvidenceRead{}}
		valid := 0
		for i, arg := range ids {
			page.OmittedIDs = nil
			for _, rest := range ids[i+1:] {
				page.OmittedIDs = append(page.OmittedIDs, rest.id)
			}
			page.Incomplete = len(page.OmittedIDs) > 0
			base, e := jsonUnits(page)
			if e != nil {
				return e
			}
			room := 48000 - base - 4
			item := contract.EvidenceRead{ID: arg.id}
			fits := true
			if arg.malformed {
				item.Error = "证据标识为空、过长或类型无效"
			} else {
				reading, trial := boundedstore.DeliveryItem(ctx)
				item, fits, e = s.readEvidenceItem(reading, arg.id, around, room, valid == 0)
				if e == nil && fits && item.Error == "" {
					e = trial.Accept()
				}
				if e = errors.Join(e, trial.Close()); e != nil {
					return e
				}
			}
			if !fits {
				page.OmittedIDs = append([]string{arg.id}, page.OmittedIDs...)
				page.Incomplete = true
				break
			}
			page.Items = append(page.Items, item)
			if item.Error == "" {
				valid++
			}
		}
		units, e := jsonUnits(page)
		if e != nil {
			return e
		}
		if units > 48000 {
			return errors.New("证据结果超过字符预算")
		}
		return writeJSON(w, page)
	})
}

func (s *StreamingAssets) readEvidenceItem(ctx context.Context, id string, around, room int, first bool) (contract.EvidenceRead, bool, error) {
	item := contract.EvidenceRead{ID: id}
	invalid := func(message string) (contract.EvidenceRead, bool, error) {
		return contract.EvidenceRead{ID: id, Error: message}, true, nil
	}
	unit, e := derived.ParseEvidenceUnitID(id)
	if e != nil {
		return invalid("证据标识无效")
	}
	m, e := s.Store.ReadAssetMeta(ctx, unit.SourceID, unit.SourceRevision)
	if errors.Is(e, boundedstore.ErrNotFound) {
		return invalid("证据来源不可用或已经修订")
	}
	if e != nil {
		return item, false, e
	}
	c, e := s.Store.TextCoordinates(ctx, m.ID, false, false)
	if e != nil {
		return item, false, e
	}
	start, end := int64(unit.StartRune), int64(unit.EndRune)
	if start < 0 || end <= start || end > c.Runes {
		return invalid("证据区间与来源不一致")
	}
	a, e := s.Store.TextByteOffset(ctx, c, start)
	if e != nil {
		return item, false, e
	}
	b, e := s.Store.TextByteOffset(ctx, c, end)
	if e != nil {
		return item, false, e
	}
	if strings.HasPrefix(id, "e2-") && (int64(unit.StartByte) != a || int64(unit.EndByte) != b) {
		return invalid("证据字节区间已失效")
	}
	r, e := s.Store.OpenVersionPart(ctx, m.ID, c, false, false, 0, a, b)
	if e != nil {
		return item, false, e
	}
	hash := sha256.New()
	_, e = io.CopyBuffer(hash, r, make([]byte, streamjson.BufferBytes))
	e = errors.Join(e, r.Close())
	if e != nil {
		return item, false, e
	}
	if !derived.EvidenceStreamMatches(unit, hex.EncodeToString(hash.Sum(nil))) {
		return invalid("证据摘要与原文不一致")
	}

	start = max(0, start-int64(around))
	end = min(c.Runes, end+int64(around))
	item.SourceID, item.SourceRevision, item.StartRune, item.EndRune = m.ID, m.Revision, int(start), int(end)
	base, e := jsonUnits(item)
	if e != nil {
		return item, false, e
	}
	notes, digest, hidden, e := s.inlineNotes(ctx, m, nil, min(16000, max(0, room-base-2200)))
	if e != nil {
		return item, false, e
	}
	item.Clarifications, item.HasUnshownClarifications = notes, hidden
	var basis string
	if !hidden {
		basis, e = s.issuedBasis(ctx, m, digest, start, end)
		if e != nil {
			return item, false, e
		}
		item.Basis = basis
	}
	base, e = jsonUnits(item)
	if e != nil {
		return item, false, e
	}
	textBudget := room - base - 128
	if textBudget < 6 {
		return item, false, nil
	}
	if !first && end-start > int64(textBudget) {
		return item, false, nil
	}
	a, e = s.Store.TextByteOffset(ctx, c, start)
	if e != nil {
		return item, false, e
	}
	b, e = s.Store.TextByteOffset(ctx, c, end)
	if e != nil {
		return item, false, e
	}
	r, e = s.Store.OpenVersionPart(ctx, m.ID, c, false, false, 0, a, b)
	if e != nil {
		return item, false, e
	}
	text, n, _, e := textWithin(ctx, r, end-start, textBudget)
	e = errors.Join(e, r.Close())
	if e != nil {
		return item, false, e
	}
	if n <= 0 || (!first && n < end-start) {
		return item, false, nil
	}
	item.Text = text
	item.EndRune = int(start + n)
	item.Truncated = start+n < end
	for i := range item.Clarifications {
		v := &item.Clarifications[i]
		if v.SourceID == m.ID && v.Evidence != nil {
			v.Covered = v.Evidence.StartRune >= item.StartRune && v.Evidence.EndRune <= item.EndRune
		}
	}
	if !hidden && item.Truncated {
		item.Basis, e = s.issuedBasis(ctx, m, digest, start, start+n)
		if e != nil {
			return item, false, e
		}
	}
	if start > 0 {
		used, e := jsonUnits(item)
		if e != nil {
			return item, false, e
		}
		if room-used > 64 {
			r, e := s.Store.OpenVersionPart(ctx, m.ID, c, false, false, 0, 0, a)
			if e != nil {
				return item, false, e
			}
			item.SourcePrelude, _, _, e = textWithin(ctx, r, min(start, 384), min(room-used-48, 2048))
			e = errors.Join(e, r.Close())
			if e != nil {
				return item, false, e
			}
		}
	}
	return item, true, nil
}
