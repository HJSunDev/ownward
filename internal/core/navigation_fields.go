package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/semantics"
)

type navSourceSpan struct {
	Endpoint int   `json:"e,omitempty"`
	Start    int64 `json:"a"`
	End      int64 `json:"b"`
}

func navEndpoints(edge boundedstore.Edge) []semantics.GraphEndpoint {
	if edge.Grounded == nil {
		return nil
	}
	return append([]semantics.GraphEndpoint{edge.Grounded.Source, edge.Grounded.Target}, edge.Grounded.Conditions...)
}

// The owner publication and bound endpoint snapshots identify immutable fields.
// Source epochs cover erasure even when the application revision is unchanged.
func (s *StreamingAssets) navEdgeIdentity(ctx context.Context, e boundedstore.Edge, position [2]int64) (string, error) {
	h := sha256.New()
	w := json.NewEncoder(h)
	if err := w.Encode([]any{position, e.OwnerID, e.SourceID, e.TargetID, e.Depth, e.Meaning}); err != nil {
		return "", err
	}
	ids := []string{e.SourceID, e.TargetID, e.OwnerID}
	for _, ep := range navEndpoints(e) {
		ids = append(ids, ep.AssetID)
		if err := w.Encode([]any{ep.AssetID, ep.Revision, ep.Snapshot, ep.UnitID, ep.MentionID}); err != nil {
			return "", err
		}
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		m, err := s.Store.ReadAssetMeta(ctx, id, 0)
		if err != nil {
			return "", err
		}
		epoch, err := s.Store.SourceEpoch(ctx, id)
		if err != nil {
			return "", err
		}
		if err = w.Encode([]any{id, m.Revision, epoch}); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Only boundary lines added to the published unit contexts need cursor space.
// The author's ordered context locations already belong to the immutable edge.
func extraNavigationSpans(e boundedstore.Edge, r *contract.RelationEvidence) []navSourceSpan {
	if r == nil {
		return nil
	}
	count := 0
	for _, ep := range e.Endpoints {
		count += len(ep.Context)
	}
	endpoints := navEndpoints(e)
	var out []navSourceSpan
	for _, ref := range r.Context[count:] {
		for i, ep := range endpoints {
			if ep.AssetID == ref.SourceID && ep.Revision == ref.SourceRevision {
				out = append(out, navSourceSpan{i, int64(ref.StartRune), int64(ref.EndRune)})
				break
			}
		}
	}
	return out
}

type navValue struct {
	data []byte
	text boundedstore.GraphText
}

func (v navValue) size() int64 {
	if v.text.Organization != "" {
		return v.text.End - v.text.Start
	}
	return int64(len(v.data))
}

func (s *StreamingAssets) openNavValue(ctx context.Context, v navValue, offset int64) (io.ReadCloser, error) {
	if offset < 0 || offset > v.size() {
		return nil, boundedstore.ErrNavigationExpired
	}
	if v.text.Organization != "" {
		return s.Store.OpenGraphTextBytes(ctx, v.text, offset)
	}
	return io.NopCloser(bytes.NewReader(v.data[offset:])), nil
}

var navFieldNames = []string{"source_id", "target_id", "type", "depth", "confidence", "evidence", "grounded.id", "grounded.origin", "grounded.type", "grounded.meaning", "grounded.source", "grounded.target", "grounded.conditions", "grounded.context"}

type navFields struct {
	s            *StreamingAssets
	edge         boundedstore.Edge
	endpoints    []semantics.GraphEndpoint
	extra        []navSourceSpan
	contextCount int64
	coordinates  map[string]boundedstore.TextCoordinates
}

func newNavFields(s *StreamingAssets, edge boundedstore.Edge, extra []navSourceSpan) navFields {
	f := navFields{s: s, edge: edge, endpoints: navEndpoints(edge), extra: extra, contextCount: int64(len(extra)), coordinates: map[string]boundedstore.TextCoordinates{}}
	for _, ep := range edge.Endpoints {
		f.contextCount += int64(len(ep.Context))
	}
	return f
}

func (f *navFields) count(name string) int64 {
	switch name {
	case "source_id", "target_id", "type", "depth":
		return 1
	case "confidence":
		if f.edge.Confidence != 0 {
			return 1
		}
	case "evidence":
		if f.edge.Grounded == nil && f.edge.Evidence != "" {
			return 1
		}
	case "grounded.conditions":
		return int64(max(0, len(f.endpoints)-2))
	case "grounded.context":
		return f.contextCount
	default:
		if f.edge.Grounded != nil {
			return 1
		}
	}
	return 0
}

func (f *navFields) contextAt(item int64) navSourceSpan {
	for i, ep := range f.edge.Endpoints {
		if item < int64(len(ep.Context)) {
			span := ep.Context[item]
			return navSourceSpan{i, span.Start, span.End}
		}
		item -= int64(len(ep.Context))
	}
	return f.extra[item]
}

func (f *navFields) value(ctx context.Context, name string, item int64) (v navValue, err error) {
	var value any
	e := f.edge
	switch name {
	case "source_id":
		value = e.SourceID
	case "target_id":
		value = e.TargetID
	case "type":
		value = e.Type
	case "depth":
		value = e.Depth
	case "confidence":
		value = e.Confidence
	case "evidence":
		value = e.Evidence
	case "grounded.id":
		value = e.Grounded.ID
	case "grounded.origin":
		value = "derived_interpretation"
	case "grounded.type":
		value = e.Grounded.Type
	case "grounded.meaning":
		v.text = e.Meaning
		return v, nil
	default:
		var span navSourceSpan
		if name == "grounded.context" {
			span = f.contextAt(item)
		} else {
			i := 0
			if name == "grounded.target" {
				i = 1
			}
			if name == "grounded.conditions" {
				i = int(item) + 2
			}
			p := e.Endpoints[i].Span
			span = navSourceSpan{i, p.Start, p.End}
		}
		ep := f.endpoints[span.Endpoint]
		c, ok := f.coordinates[ep.AssetID]
		if !ok {
			c, err = f.s.Store.TextCoordinates(ctx, ep.AssetID, false, false)
			if err != nil {
				return v, err
			}
			if c.Revision != ep.Revision {
				return v, boundedstore.ErrNavigationExpired
			}
			f.coordinates[ep.AssetID] = c
		}
		start, er := f.s.Store.TextByteOffset(ctx, c, span.Start)
		if er != nil {
			return v, er
		}
		end, er := f.s.Store.TextByteOffset(ctx, c, span.End)
		if er != nil {
			return v, er
		}
		r, er := f.s.Store.OpenVersionPart(ctx, ep.AssetID, c, false, false, 0, start, end)
		if er != nil {
			return v, er
		}
		h := sha256.New()
		_, er = io.Copy(h, r)
		er = errors.Join(er, r.Close())
		if er != nil {
			return v, er
		}
		value, err = derived.StreamEvidenceReference(ep.AssetID, ep.Revision, int(span.Start), int(span.End), int(start), int(end), hex.EncodeToString(h.Sum(nil)))
		if err != nil {
			return v, err
		}
	}
	v.data, err = json.Marshal(value)
	return v, err
}

func (s *StreamingAssets) navFragment(ctx context.Context, edge boundedstore.Edge, state *navCursor, room int) (json.RawMessage, bool, error) {
	fields := newNavFields(s, edge, state.Extra)
	out := contract.NavigationEdge{Part: &contract.NavigationPart{ID: state.PartID, Index: state.Part}}
	base, err := jsonUnits(out)
	if err != nil {
		return nil, false, err
	}
	room -= base
	for state.Field < len(navFieldNames) {
		name := navFieldNames[state.Field]
		for state.Item < fields.count(name) {
			v, err := fields.value(ctx, name, state.Item)
			if err != nil {
				return nil, false, err
			}
			field := contract.NavigationField{Field: name, Item: state.Item}
			if state.Byte == 0 && room > 128 && v.size() <= int64(4*(room-64)) {
				r, err := s.openNavValue(ctx, v, 0)
				if err != nil {
					return nil, false, err
				}
				field.Value, err = io.ReadAll(r)
				err = errors.Join(err, r.Close())
				if err != nil {
					return nil, false, err
				}
				n, err := jsonUnits(field)
				if err != nil {
					return nil, false, err
				}
				if n+1 <= room {
					out.Fields = append(out.Fields, field)
					state.Item++
					room -= n + 1
					continue
				}
				field.Value = nil
			}
			if len(out.Fields) > 0 {
				raw, err := json.Marshal(out)
				return raw, false, err
			}
			r, err := s.openNavValue(ctx, v, state.Byte)
			if err != nil {
				return nil, false, err
			}
			text, count, used, err := textWithin(ctx, r, 1<<62, room-160)
			err = errors.Join(err, r.Close())
			if err != nil {
				return nil, false, err
			}
			if count == 0 {
				return nil, false, errors.New("导航字段无法在当前预算内前进")
			}
			state.Byte += used
			field.Fragment = &contract.ReadFragment{Field: name, Item: state.Item, Offset: state.Rune, Text: text, Complete: state.Byte == v.size()}
			out.Fields = append(out.Fields, field)
			state.Rune += count
			if !field.Fragment.Complete {
				raw, err := json.Marshal(out)
				return raw, false, err
			}
			state.Item++
			state.Rune, state.Byte = 0, 0
			n, err := jsonUnits(field)
			if err != nil {
				return nil, false, err
			}
			room -= n + 1
		}
		state.Field++
		state.Item = 0
	}
	out.Part.Complete = true
	raw, err := json.Marshal(out)
	return raw, true, err
}
