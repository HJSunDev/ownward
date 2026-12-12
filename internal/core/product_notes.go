package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func coversInterval(known []boundedstore.RuneInterval, start, end int64) bool {
	if start < 0 || end <= start {
		return false
	}
	at := start
	for _, span := range known {
		if span.End <= at {
			continue
		}
		if span.Start > at {
			return false
		}
		at = span.End
		if at >= end {
			return true
		}
	}
	return false
}

// VisitQualifiers supplies a stable (source, ordinal) order. Immutable versions
// and link coordinates bind the set, even when a page has no room for more notes.
func (s *StreamingAssets) productNotes(ctx context.Context, target string, known []boundedstore.RuneInterval, emit func(contract.Clarification) (bool, error)) (digest string, failure error) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	var meta contract.AssetMeta
	var doc *streamjson.Document
	var it streamjson.Cursor
	var next int64
	var buffer []byte
	defer func() {
		if doc != nil {
			resourcebudget.CloseInto(&failure, doc.Close)
		}
	}()
	show := emit != nil
	err := s.Store.VisitQualifiers(ctx, target, func(ctx context.Context, q boundedstore.Qualifier) error {
		if q.ID != meta.ID {
			if doc != nil {
				err := resourcebudget.CloseOwned(doc.Close)
				doc = nil
				if err != nil {
					return err
				}
			}
			meta = q.AssetMeta
			locate := show && q.HasSelector
			if !locate && buffer == nil {
				buffer = make([]byte, streamjson.BufferBytes)
			}
			var hash string
			var err error
			hash, doc, err = s.metadataFingerprint(ctx, meta, buffer, locate)
			if err != nil {
				return err
			}
			if doc != nil {
				arr, ok, err := doc.Root().Field("explicit_relations")
				if err != nil || !ok {
					return errors.New("更正缺少权威关系")
				}
				it = arr.Children()
			}
			if err := enc.Encode([]any{q.ID, q.Revision, q.Epoch, meta.ContentSHA256, hash}); err != nil {
				return err
			}
			next = 0
		}
		if err := enc.Encode([3]int64{q.Ordinal, q.StartRune, q.EndRune}); err != nil {
			return err
		}
		if !show {
			return nil
		}
		note := contract.Clarification{SourceID: meta.ID, SourceRevision: meta.Revision}
		if q.EndRune > q.StartRune {
			var relation streamjson.Node
			for next <= q.Ordinal {
				var err error
				relation, err = it.Next()
				if err != nil {
					return err
				}
				next++
			}
			sel, ok, err := relation.Field("selector")
			if err != nil || !ok {
				return errors.New("更正缺少权威定位")
			}
			exact, ok, err := sel.Field("exact")
			if err != nil || !ok {
				return errors.New("更正缺少定位原文")
			}
			digest, err := hashContentSource(ctx, exact)
			if err != nil {
				return err
			}
			ref, err := derived.SelectorEvidenceReference(meta.ID, meta.Revision, int(q.StartRune), int(q.EndRune), digest)
			if err != nil {
				return err
			}
			note.Evidence = &ref
			note.Covered = meta.ID == target && coversInterval(known, q.StartRune, q.EndRune)
		}
		var e error
		show, e = emit(note)
		return e
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

func (s *StreamingAssets) metadataFingerprint(ctx context.Context, m contract.AssetMeta, buffer []byte, locate bool) (string, *streamjson.Document, error) {
	h := sha256.New()
	if e := json.NewEncoder(h).Encode([]any{m.ID, m.Revision, m.CreatedAt, m.UpdatedAt, m.Kind}); e != nil {
		return "", nil, e
	}
	r, e := s.Store.OpenDetailsScope(ctx, m.ID, m.Revision, m.LifecycleState == contract.LifecycleArchived)
	if e != nil {
		return "", nil, e
	}
	var doc *streamjson.Document
	if locate {
		doc, e = streamjson.Parse(ctx, s.Scratch, io.TeeReader(r, h), resourcebudget.FromContext(ctx, s.Budget), s.DiskBytes)
	} else {
		_, e = io.CopyBuffer(h, r, buffer)
	}
	return hex.EncodeToString(h.Sum(nil)), doc, errors.Join(e, r.Close())
}

func (s *StreamingAssets) issuedBasis(ctx context.Context, m contract.AssetMeta, notes string, start, end int64) (string, error) {
	ep, err := s.Store.SourceEpoch(ctx, m.ID)
	if err != nil {
		return "", err
	}
	return s.basisAtEpoch(ctx, m, notes, start, end, ep)
}
func (s *StreamingAssets) basisAtEpoch(ctx context.Context, m contract.AssetMeta, notes string, start, end int64, ep uint64) (string, error) {
	if m.LifecycleState != contract.LifecycleActive || end <= start || start < 0 {
		return "", nil
	}
	metaHash, _, err := s.metadataFingerprint(ctx, m, nil, false)
	if err != nil {
		return "", err
	}
	return encodeProductBasis(ctx, m, metaHash, notes, ep, start, end)
}

func encodeProductBasis(ctx context.Context, m contract.AssetMeta, metadata, notes string, epoch uint64, start, end int64) (string, error) {
	data, err := json.Marshal(informationBasis{Metadata: metadata, Schema: contract.BasisSchema, System: contract.InformationSystem(ctx), ID: m.ID, Revision: m.Revision, Content: m.ContentSHA256, Notes: notes, Start: int(start), End: int(end), SourceEpoch: epoch, Format: 2})
	if err != nil {
		return "", err
	}
	return "b1-" + base64.RawURLEncoding.EncodeToString(data), nil
}

func (s *StreamingAssets) inlineNotes(ctx context.Context, m contract.AssetMeta, known []boundedstore.RuneInterval, budget int) (notes []contract.Clarification, digest string, hidden bool, err error) {
	used := 2
	digest, err = s.productNotes(ctx, m.ID, known, func(c contract.Clarification) (bool, error) {
		raw, e := json.Marshal(c)
		if e != nil {
			return false, e
		}
		n := hostVisibleUnits(string(raw))
		if len(notes) > 0 {
			n++
		}
		if n > budget-used {
			hidden = true
			return false, nil
		}
		notes = append(notes, c)
		used += n
		return true, nil
	})
	return
}

func (s *StreamingAssets) currentProductBasis(ctx context.Context, m contract.AssetMeta, b informationBasis) (bool, error) {
	if b.Format != 2 || b.Revision != m.Revision || b.Content != m.ContentSHA256 {
		return false, nil
	}
	metaHash, _, e := s.metadataFingerprint(ctx, m, nil, false)
	if e != nil || metaHash != b.Metadata {
		return false, e
	}
	ep, e := s.Store.SourceEpoch(ctx, m.ID)
	if e != nil || ep != b.SourceEpoch {
		return false, e
	}
	d, e := s.productNotes(ctx, m.ID, nil, nil)
	return e == nil && d == b.Notes, e
}

func (s *StreamingAssets) noteDocument(ctx context.Context, m contract.AssetMeta, known []boundedstore.RuneInterval) (*streamjson.Document, string, error) {
	var digest string
	doc, e := streamjson.Build(ctx, s.Scratch, s.currentBudget(ctx), s.DiskBytes, func(w io.Writer) error {
		if _, e := io.WriteString(w, "["); e != nil {
			return e
		}
		first := true
		var e error
		digest, e = s.productNotes(ctx, m.ID, known, func(c contract.Clarification) (bool, error) {
			if !first {
				if _, e := io.WriteString(w, ","); e != nil {
					return false, e
				}
			}
			first = false
			return true, writeJSON(w, c)
		})
		if e != nil {
			return e
		}
		_, e = io.WriteString(w, "]")
		return e
	})
	return doc, digest, e
}
