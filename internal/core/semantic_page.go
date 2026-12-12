package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
)

const semanticPageBytes = 64000

var errWorkFieldBudget = errors.New("语义工作包空间不足")

type workFieldBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *workFieldBuffer) Len() int      { return b.buf.Len() }
func (b *workFieldBuffer) Bytes() []byte { return b.buf.Bytes() }
func (b *workFieldBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, errWorkFieldBudget
	}
	return b.buf.Write(p)
}
func (b *workFieldBuffer) WriteString(v string) (int, error) {
	if len(v) > b.limit-b.Len() {
		return 0, errWorkFieldBudget
	}
	return b.buf.WriteString(v)
}

type semanticPageAnchor struct {
	work, generation            string
	index, passages             int
	startRune, startByte, total int64
}

// These locations contain no text or delivery credit. Eviction or restart only
// requires seeking forward again from the start of the same version.
func (s *StreamingAssets) pageStart(ref *semantics.WorkReference, offset int) (a semanticPageAnchor, known bool) {
	a = semanticPageAnchor{work: ref.ID, generation: ref.Generation}
	s.pageStartsMu.Lock()
	defer s.pageStartsMu.Unlock()
	for _, entry := range s.pageStarts {
		if entry.work == ref.ID && entry.generation == ref.Generation {
			known = true
			a.passages = entry.passages
			a.total = entry.total
			if entry.index <= offset && entry.index > a.index {
				a.index, a.startRune, a.startByte = entry.index, entry.startRune, entry.startByte
			}
		}
	}
	if ref.TargetRunes != nil && ref.TargetPassages != nil {
		a.total = *ref.TargetRunes
		a.passages = *ref.TargetPassages
		known = true
	}
	return
}
func (s *StreamingAssets) rememberPage(a semanticPageAnchor) {
	s.pageStartsMu.Lock()
	defer s.pageStartsMu.Unlock()
	s.pageStarts[s.pageStartNext] = a
	s.pageStartNext = (s.pageStartNext + 1) % len(s.pageStarts)
}
func (s *StreamingAssets) workPage(ctx context.Context, v boundedstore.OrganizationVersion, offset int, token string, limit int) (semantics.Work, error) {
	var work semantics.Work
	active, e := s.Store.CurrentOrganization(ctx, v.Generation, v.Asset)
	if e != nil {
		return work, e
	}
	if active.ID != v.ID {
		return work, boundedstore.ErrSnapshotInterrupted
	}
	record, e := s.Store.RecordHeader(ctx, v)
	if e != nil {
		return work, e
	}
	ref := record.SemanticWorkReference
	if ref == nil {
		return work, errors.New("语义工作已失效")
	}
	if e = s.Store.ReferencesCurrent(ctx, v.Generation, ref.Candidates); e != nil {
		return work, e
	}
	m, e := s.Store.ReadAssetMeta(ctx, ref.AssetID, ref.Revision)
	if e != nil {
		return work, e
	}
	work = semantics.Work{Schema: semantics.WorkSchema, ID: ref.ID, Generation: ref.Generation, CreatedAt: ref.CreatedAt,
		Asset:              domain.Information{Schema: domain.AssetSchema, ID: m.ID, Revision: m.Revision, Kind: m.Kind, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt},
		OrganizationSchema: semantics.OrganizationSchema, OrganizationInstructions: semantics.OrganizationInstruction(),
		TargetSnapshot: ref.TargetSnapshot, SourceEpoch: ref.SourceEpoch, Passages: []semantics.Passage{}}
	prior, e := s.Store.OrganizationPrefix(ctx, m.ID, m.Revision, v.Generation, token)
	if e != nil {
		return work, e
	}
	fixed, e := json.Marshal(work)
	if e != nil {
		return work, e
	}
	left := limit - len(fixed) - 768
	if offset == 0 {
		for _, c := range ref.Candidates {
			raw, _ := json.Marshal(c.ID)
			left -= len(raw) + 2
		}
	}
	anchor, known := s.pageStart(ref, offset)
	r, e := s.Store.OpenRange(ctx, m.ID, m.Revision, anchor.startByte, m.ContentBytes)
	if e != nil {
		return work, e
	}
	var full bool
	pageByte := anchor.startByte
	count, n, e := semantics.VisitPassages(ctx, r, func(p semantics.Passage) error {
		p.Index += anchor.index
		p.StartRune += anchor.startRune
		p.EndRune += anchor.startRune
		if p.Index < offset {
			pageByte += int64(len(p.Text))
			return nil
		}
		if full {
			return nil
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if len(raw)+1 > left {
			full = true
			if known {
				return errWorkFieldBudget
			}
			return nil
		}
		left -= len(raw) + 1
		if len(work.Passages) == 0 {
			work.PageStartRune = p.StartRune
		}
		work.Passages = append(work.Passages, p)
		work.PageEndRune = p.EndRune
		return nil
	})
	if known && errors.Is(e, errWorkFieldBudget) {
		e = nil
	}
	if e = errors.Join(e, r.Close()); e != nil {
		return work, e
	}
	if known {
		work.TotalPassages, work.TotalRunes = anchor.passages, anchor.total
	} else {
		work.TotalPassages, work.TotalRunes = count, n
	}
	if offset > 0 && offset >= work.TotalPassages {
		return work, errors.New("passage_offset 超出正文段落")
	}
	if work.TotalPassages > 0 && len(work.Passages) == 0 {
		return work, errWorkFieldBudget
	}
	var extra []semantics.Passage
	if offset == 0 && len(ref.Candidates) > 0 && len(work.Passages) > 1 {
		extra = work.Passages[1:]
		work.Passages = work.Passages[:1]
		for _, p := range extra {
			raw, _ := json.Marshal(p)
			left += len(raw) + 1
		}
	}
	if offset == 0 {
		// Copy variable metadata only within the remaining budget. Large inventories
		// retain their stable reference so a worker can read the asset independently.
		details, e := s.detailsDocument(ctx, m)
		if e != nil {
			return work, e
		}
		defer details.Close()
		for _, f := range []struct {
			key string
			dst any
		}{{"contexts", &work.Asset.Contexts}, {"explicit_relations", &work.Asset.Relations}, {"source", &work.Asset.Source}} {
			node, ok, e := details.Root().Field(f.key)
			if e != nil {
				return work, e
			}
			if !ok {
				continue
			}
			b := &workFieldBuffer{limit: min(max(0, left-100), 8192)}
			if e = node.Copy(b); errors.Is(e, errWorkFieldBudget) {
				work.Omitted = append(work.Omitted, f.key)
				continue
			} else if e != nil {
				return work, e
			}
			if e = json.Unmarshal(b.Bytes(), f.dst); e != nil {
				return work, e
			}
			encoded, e := json.Marshal(f.dst)
			if e != nil {
				return work, e
			}
			if len(encoded)+32 > left {
				switch f.key {
				case "contexts":
					work.Asset.Contexts = nil
				case "explicit_relations":
					work.Asset.Relations = nil
				case "source":
					work.Asset.Source = domain.Source{}
				}
				work.Omitted = append(work.Omitted, f.key)
				continue
			}
			left -= len(encoded) + 32
		}
		for index, cRef := range ref.Candidates {
			omitted := func() {
				for _, c := range ref.Candidates[index:] {
					work.OmittedCandidateIDs = append(work.OmittedCandidateIDs, c.ID)
				}
			}
			ref := cRef
			if left < 512 {
				omitted()
				work.Omitted = append(work.Omitted, "candidates")
				break
			}
			c := semantics.Candidate{ID: ref.ID, Revision: ref.Revision, Similarity: ref.Similarity, SourceEpoch: ref.SourceEpoch}
			if ref.OrganizationSnapshot != "" {
				version, e := s.Store.CurrentOrganization(ctx, v.Generation, ref.ID)
				if e != nil {
					return work, e
				}
				if version.Snapshot != ref.OrganizationSnapshot {
					return work, boundedstore.ErrSnapshotInterrupted
				}
				b := &workFieldBuffer{limit: min(left-256, 12288)}
				e = s.Store.CopyOrganizationInventory(ctx, version, b)
				if errors.Is(e, errWorkFieldBudget) {
					c.InventoryOmitted = true
					c.OrganizationSnapshot = ref.OrganizationSnapshot
				} else if e != nil {
					return work, e
				} else if e = json.Unmarshal(b.Bytes(), &c.Organization); e != nil {
					return work, e
				}
			} else {
				reader, e := s.Store.OpenContent(ctx, ref.ID, ref.Revision)
				if e != nil {
					return work, e
				}
				br := bufio.NewReaderSize(reader, 8192)
				var excerpt strings.Builder
				for i := 0; i < 1500; i++ {
					ch, _, e := br.ReadRune()
					if e == io.EOF {
						break
					}
					if e != nil {
						reader.Close()
						return work, e
					}
					excerpt.WriteRune(ch)
				}
				if e = reader.Close(); e != nil {
					return work, e
				}
				c.Content = excerpt.String()
			}
			raw, e := json.Marshal(c)
			if e != nil {
				return work, e
			}
			if len(raw)+2 > left {
				omitted()
				work.Omitted = append(work.Omitted, "candidates")
				break
			}
			work.Candidates = append(work.Candidates, c)
			left -= len(raw) + 2
		}
		if ref.Previous != nil {
			b, e := json.Marshal(ref.Previous)
			if e != nil {
				return work, e
			}
			if len(b)+32 <= left {
				work.Previous = ref.Previous
				left -= len(b) + 32
			} else {
				work.Omitted = append(work.Omitted, "previous_analysis")
			}
		}
	}
	for _, p := range extra {
		raw, _ := json.Marshal(p)
		if len(raw)+1 > left {
			break
		}
		work.Passages = append(work.Passages, p)
		left -= len(raw) + 1
	}
	if len(work.Passages) > 0 {
		work.PageEndRune = work.Passages[len(work.Passages)-1].EndRune
	}
	work.CoveredEndRune = prior
	if work.PageStartRune <= prior && (token != "" || offset == 0) {
		work.CoveredEndRune = max(prior, work.PageEndRune)
	}
	work.TargetComplete = work.CoveredEndRune == work.TotalRunes
	if token == "" && offset == 0 && work.TargetComplete {
		work.ID, e = s.wholeWorkID(ctx, ref)
		if e != nil {
			return work, e
		}
	}
	next := offset + len(work.Passages)
	if next < work.TotalPassages {
		work.NextPassageOffset = &next
		for _, p := range work.Passages {
			pageByte += int64(len(p.Text))
		}
		s.rememberPage(semanticPageAnchor{work: ref.ID, generation: ref.Generation, index: next, startRune: work.PageEndRune, startByte: pageByte, passages: work.TotalPassages, total: work.TotalRunes})
	}
	encoded, e := json.Marshal(work)
	if e == nil && len(encoded) > limit {
		e = errWorkFieldBudget
	}
	return work, e
}
