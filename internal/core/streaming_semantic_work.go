package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func (s *StreamingAssets) detailsDocument(ctx context.Context, m contract.AssetMeta) (*streamjson.Document, error) {
	r, e := s.Store.OpenDetails(ctx, m.ID, m.Revision)
	if e != nil {
		return nil, e
	}
	defer r.Close()
	return streamjson.Parse(ctx, s.Scratch, r, resourcebudget.FromContext(ctx, s.Budget), s.DiskBytes)
}
func (s *StreamingAssets) publishRecord(ctx context.Context, generation string, record derived.Record) (boundedstore.OrganizationVersion, error) {
	data, e := json.Marshal(record)
	if e != nil {
		return boundedstore.OrganizationVersion{}, e
	}
	v, e := s.Store.StageOrganization(ctx, generation, boundedstore.StringSource(data))
	if e != nil {
		return v, e
	}
	e = s.Store.PublishOrganization(ctx, v)
	return v, e
}
func (s *StreamingAssets) prepareStreamingWork(ctx context.Context, id string) (boundedstore.OrganizationVersion, error) {
	ctx = boundedstore.EnsureOrganizationExecution(ctx, id)
	if e := s.Store.CheckOrganizationExecution(ctx, id); e != nil {
		return boundedstore.OrganizationVersion{}, e
	}
	if s.Embedder == nil {
		return boundedstore.OrganizationVersion{}, errors.New("外部语义协作未配置向量能力")
	}
	generation, space, e := s.Store.Generation(ctx)
	if errors.Is(e, sql.ErrNoRows) {
		space = s.Embedder.Space().ID
		generation, e = s.Store.InitializeGeneration(ctx, space)
	}
	if e != nil {
		return boundedstore.OrganizationVersion{}, fmt.Errorf("semantic_work %s (generation): %w", id, e)
	}
	if space != s.Embedder.Space().ID {
		return boundedstore.OrganizationVersion{}, errors.New("向量空间与当前世代不一致")
	}
	current, e := s.Store.CurrentOrganization(ctx, generation, id)
	if e == nil && current.WorkID != "" {
		return current, nil
	}
	if e != nil && !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, boundedstore.ErrNotFound) {
		return current, fmt.Errorf("semantic_work %s (current_org): %w", id, e)
	}
	m, e := s.Store.ReadAssetMeta(ctx, id, 0)
	if e != nil {
		return current, fmt.Errorf("semantic_work %s (read_meta): %w", id, e)
	}
	var vector []float32
	var embeddingError string
	if prepared, ok := shortEmbedding(ctx, id); ok && prepared.revision == m.Revision {
		vector = prepared.vector
		embeddingError = prepared.failure
	} else if e == nil && current.WorkID == "" && m.ContentBytes <= semanticEmbeddingChunkBytes {
		if hdr, hErr := s.Store.RecordHeader(ctx, current); hErr == nil && !hdr.HasSemanticResult() {
			if existingVec, vErr := s.Store.RawEmbedding(ctx, current); vErr == nil && len(existingVec) > 0 {
				vector = existingVec
			}
		}
	}
	if len(vector) == 0 && embeddingError == "" {
		if m.ContentBytes <= semanticEmbeddingChunkBytes {
			r, e := s.Store.OpenContent(ctx, id, m.Revision)
			if e != nil {
				return current, e
			}
			data, e := io.ReadAll(r)
			r.Close()
			if e != nil {
				return current, e
			}
			values, e := s.Embedder.EmbedDocuments(ctx, []string{string(data)})
			if e != nil {
				embeddingError = e.Error()
			} else if len(values) == 1 {
				vector = values[0]
			} else {
				embeddingError = "本地向量能力返回数量无效"
			}
		} else {
			embeddingError = "长信息等待语义结果生成检索表示"
		}
	}
	refs := make([]semantics.CandidateReference, 0, 12)
	var targetSourceEpoch uint64
	e = s.Store.WithSnapshot(ctx, func(ctx context.Context) error {
		var epErr error
		targetSourceEpoch, epErr = s.Store.SourceEpoch(ctx, m.ID)
		if epErr != nil {
			return epErr
		}
		positions := map[string]int{}
		appendRef := func(id string, similarity float64) error {
			if id == m.ID {
				return nil
			}
			if at, ok := positions[id]; ok {
				refs[at].Similarity = max(refs[at].Similarity, similarity)
				return nil
			}
			if len(refs) == 12 {
				return nil
			}
			candidate, e := s.Store.ReadAssetMeta(ctx, id, 0)
			if errors.Is(e, boundedstore.ErrNotFound) {
				return nil
			}
			if e != nil {
				return e
			}
			candEpoch, e := s.Store.SourceEpoch(ctx, id)
			if e != nil {
				return e
			}
			ref := semantics.CandidateReference{ID: id, Revision: candidate.Revision, SourceEpoch: candEpoch, Similarity: similarity}
			org, e := s.Store.CurrentOrganization(ctx, generation, id)
			if e == nil {
				depends, e := s.Store.DependsOn(ctx, org, m.ID)
				if e != nil {
					return e
				}
				if !depends {
					ref.OrganizationSnapshot = org.Snapshot
				}
			} else if !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, boundedstore.ErrNotFound) {
				return e
			}
			positions[id] = len(refs)
			refs = append(refs, ref)
			return nil
		}
		details, e := s.detailsDocument(ctx, m)
		if e != nil {
			return e
		}
		defer details.Close()
		if relations, ok, e := details.Root().Field("explicit_relations"); e != nil {
			return e
		} else if ok && relations.Kind == '[' {
			c := relations.Children()
			for {
				n, e := c.Next()
				if e == io.EOF {
					break
				}
				if e != nil {
					return e
				}
				target, e := fieldString(n, "target_id", 256)
				if e != nil {
					return e
				}
				if e = appendRef(target, 0); e != nil {
					return e
				}
			}
		}
		source := currentPart{store: s.Store, id: m.ID, revision: m.Revision}
		names, e := s.Store.NameSource(ctx, generation, source, 6)
		if e != nil {
			return fmt.Errorf("semantic_work %s (name_source): %w", m.ID, e)
		}
		for _, hit := range names {
			if e = appendRef(hit.ID, 0); e != nil {
				return e
			}
		}
		lexical, e := s.Store.LexicalSource(ctx, source, "", nil, 24)
		if e != nil {
			return fmt.Errorf("semantic_work %s (lexical_source): %w", m.ID, e)
		}
		for _, hit := range lexical {
			if e = appendRef(hit.ID, 0); e != nil {
				return e
			}
			if len(refs) >= 6 {
				break
			}
		}
		if len(vector) > 0 {
			hits, _, e := s.Store.VectorSearch(ctx, generation, space, vector, nil, 24)
			if e != nil {
				return fmt.Errorf("semantic_work %s (vector_search): %w", m.ID, e)
			}
			for _, hit := range hits {
				if e = appendRef(hit.ID, hit.Score); e != nil {
					return e
				}
				if len(refs) == 12 {
					break
				}
			}
		}
		for _, hit := range lexical {
			if e = appendRef(hit.ID, 0); e != nil {
				return e
			}
			if len(refs) == 12 {
				break
			}
		}
		return nil
	})
	if e != nil {
		return current, e
	}
	var nonce [16]byte
	if _, e = rand.Read(nonce[:]); e != nil {
		return current, e
	}
	ref := semantics.WorkReference{Schema: semantics.WorkReferenceSchema, ID: "sw_" + hex.EncodeToString(nonce[:]), Generation: generation, AssetID: m.ID, Revision: m.Revision, SourceEpoch: targetSourceEpoch, Candidates: refs, CreatedAt: time.Now().UTC()}
	if e = ref.Validate(); e != nil {
		return current, e
	}
	record := derived.Record{AssetID: m.ID, AssetRevision: m.Revision, SourceEpoch: targetSourceEpoch, GeneratedAt: ref.CreatedAt, Provider: s.Embedder.Name(), Status: "pending", Error: embeddingError, SemanticWorkReference: &ref, InputsKnown: true, InputAssets: refs, EmbeddingSpace: space, Embedding: vector}
	v, e := s.publishRecord(ctx, generation, record)
	if e != nil {
		return v, fmt.Errorf("semantic_work %s (publish_work): %w", m.ID, e)
	}
	return v, nil
}

func (s *StreamingAssets) semanticWorkTool(ctx context.Context, args streamjson.Node) (*contract.StreamResult, error) {
	var input struct {
		Lease    string   `json:"lease"`
		Limit    int      `json:"limit"`
		AssetIDs []string `json:"asset_ids"`
	}
	if e := args.DecodeSmall(&input, 64*1024); e != nil {
		return nil, e
	}
	if len(input.AssetIDs) > 20 {
		return nil, errors.New("定向语义工作不能超过二十项")
	}
	if input.Lease != "" {
		if len(input.AssetIDs) != 1 {
			return nil, errors.New("执行凭据必须对应唯一资产")
		}
		ctx = boundedstore.WithOrganizationExecution(ctx, input.AssetIDs[0], input.Lease)
		if e := s.Store.CheckOrganizationExecution(ctx, input.AssetIDs[0]); e != nil {
			return nil, e
		}
	} else {
		for _, id := range input.AssetIDs {
			if e := s.Store.CheckOrganizationExecution(boundedstore.WithOrganizationExecution(ctx, id, ""), id); e != nil {
				return nil, e
			}
		}
	}
	ids := input.AssetIDs
	if len(ids) == 0 {
		if input.Limit == 0 {
			input.Limit = 1
		}
		var e error
		ids, e = s.Store.PendingAssets(ctx, input.Limit)
		if e != nil {
			return nil, e
		}
	}
	// Fast read-only path: when an asset already has a current organization
	// snapshot (either pending SemanticWorkReference or completed semantic result),
	// inspect via Store.view without taking write locks unless missing work or
	// missing post-submission vectors need preparation.
	generation, _, genErr := s.Store.Generation(ctx)
	var needShortEmbed []string
	if genErr == nil {
		for _, id := range ids {
			cur, cErr := s.Store.CurrentOrganization(ctx, generation, id)
			if cErr != nil || cur.WorkID == "" {
				needShortEmbed = append(needShortEmbed, id)
			}
		}
	} else {
		needShortEmbed = ids
	}
	if len(needShortEmbed) > 0 {
		ctx = s.prepareShortEmbeddings(ctx, needShortEmbed)
	}
	var works []boundedstore.OrganizationVersion
	for _, id := range ids {
		var v boundedstore.OrganizationVersion
		var record derived.Record
		fastOK := false
		if genErr == nil {
			if cur, cErr := s.Store.CurrentOrganization(ctx, generation, id); cErr == nil && cur.WorkID != "" {
				if rec, rErr := s.Store.RecordHeader(ctx, cur); rErr == nil {
					if rec.SemanticWorkReference == nil || s.Store.ReferencesCurrent(ctx, cur.Generation, rec.SemanticWorkReference.Candidates) == nil {
						v = cur
						record = rec
						fastOK = true
					}
				}
			}
		}
		if !fastOK {
			var e error
			v, e = s.prepareStreamingWork(ctx, id)
			if e != nil {
				return nil, e
			}
			record, e = s.Store.RecordHeader(ctx, v)
			if e != nil {
				return nil, e
			}
		}
		if record.HasSemanticResult() && record.Status == "pending" {
			execCtx := boundedstore.EnsureOrganizationExecution(ctx, id)
			if input.Lease != "" {
				if e := s.resumeOrganizationVector(execCtx, v, record); e != nil {
					return nil, e
				}
			} else if len(input.AssetIDs) > 0 {
				// On-demand targeted call attempts vector completion without re-dispatching
				// AI work; if local vectors are still temporarily unavailable, keep pending.
				_ = s.resumeOrganizationVector(execCtx, v, record)
			}
			continue
		}
		if record.HasPendingSemanticWork() {
			works = append(works, v)
		}
	}
	result, err := s.buildRetrieval(ctx, func(ctx context.Context, w io.Writer) error {
		io.WriteString(w, `{"work":[`)
		for i, v := range works {
			if i > 0 {
				io.WriteString(w, ",")
			}
			current, e := s.Store.CurrentOrganization(ctx, v.Generation, v.Asset)
			if e != nil {
				return e
			}
			if current.ID != v.ID {
				return errors.New("语义工作已变化")
			}
			record, e := s.Store.RecordHeader(ctx, v)
			if e != nil {
				return e
			}
			ref := record.SemanticWorkReference
			if ref == nil {
				return errors.New("语义工作引用缺失")
			}
			if e = s.Store.ReferencesCurrent(ctx, v.Generation, ref.Candidates); e != nil {
				return e
			}
			io.WriteString(w, "{")
			for i, f := range []struct {
				k string
				v any
			}{{"schema", semantics.WorkSchema}, {"id", ref.ID}, {"generation", ref.Generation}, {"source_epoch", ref.SourceEpoch}, {"created_at", ref.CreatedAt}, {"organization_schema", semantics.OrganizationSchema}, {"organization_instructions", semantics.OrganizationInstruction()}, {"target_snapshot", ref.TargetSnapshot}} {
				if i > 0 {
					io.WriteString(w, ",")
				}
				io.WriteString(w, `"`+f.k+`":`)
				if e = writeJSON(w, f.v); e != nil {
					return e
				}
			}
			io.WriteString(w, `,"asset":`)
			m, e := s.Store.ReadAssetMeta(ctx, ref.AssetID, ref.Revision)
			if e != nil {
				return e
			}
			if _, e = s.writeInformation(ctx, w, m); e != nil {
				return e
			}
			if ref.Previous != nil {
				io.WriteString(w, `,"previous_analysis":`)
				if e = writeJSON(w, ref.Previous); e != nil {
					return e
				}
			}
			io.WriteString(w, `,"candidates":[`)
			for j, c := range ref.Candidates {
				if j > 0 {
					io.WriteString(w, ",")
				}
				if e = s.writeSemanticCandidate(ctx, w, ref.Generation, c); e != nil {
					return e
				}
			}
			io.WriteString(w, "]}")
		}
		_, e := io.WriteString(w, "]}")
		return e
	})
	if err != nil {
		return nil, fmt.Errorf("semantic_work (build_retrieval): %w", err)
	}
	if input.Lease != "" && len(works) > 0 {
		check := result.Check
		result.Check = func(delivery context.Context) error {
			if err := check(delivery); err != nil {
				return err
			}
			checking, cancel := context.WithCancel(context.WithoutCancel(ctx))
			defer cancel()
			stop := context.AfterFunc(delivery, cancel)
			defer stop()
			return s.Store.CheckOrganizationExecution(checking, input.AssetIDs[0])
		}
	}
	return result, nil
}
func (s *StreamingAssets) writeSemanticCandidate(ctx context.Context, w io.Writer, generation string, c semantics.CandidateReference) error {
	m, e := s.Store.ReadAssetMeta(ctx, c.ID, c.Revision)
	if e != nil {
		return e
	}
	io.WriteString(w, `{"id":`)
	if e = writeJSON(w, c.ID); e != nil {
		return e
	}
	io.WriteString(w, `,"revision":`)
	writeJSON(w, c.Revision)
	if c.SourceEpoch != 0 {
		io.WriteString(w, `,"source_epoch":`)
		writeJSON(w, c.SourceEpoch)
	}
	io.WriteString(w, `,"semantic_similarity":`)
	writeJSON(w, c.Similarity)
	io.WriteString(w, `,"content":`)
	r, e := s.Store.OpenContent(ctx, c.ID, c.Revision)
	if e != nil {
		return e
	}
	e = streamjson.WriteString(ctx, w, r)
	r.Close()
	if e != nil {
		return e
	}
	details, e := s.detailsDocument(ctx, m)
	if e != nil {
		return e
	}
	defer details.Close()
	n, ok, e := details.Root().Field("contexts")
	if e != nil {
		return e
	}
	if ok {
		io.WriteString(w, `,"explicit_contexts":`)
		if e = n.Copy(w); e != nil {
			return e
		}
	}
	if c.OrganizationSnapshot != "" {
		v, e := s.Store.CurrentOrganization(ctx, generation, c.ID)
		if e != nil {
			return e
		}
		if v.Snapshot != c.OrganizationSnapshot {
			return errors.New("候选组织已变化")
		}
		io.WriteString(w, `,"organization":`)
		if e = s.Store.CopyOrganizationInventory(ctx, v, w); e != nil {
			return e
		}
	}
	_, e = io.WriteString(w, "}")
	return e
}

// 只补已接受语义所缺的本地向量，原组织与回执原样保留，不重新派发AI工作。
func (s *StreamingAssets) resumeOrganizationVector(ctx context.Context, before boundedstore.OrganizationVersion, record derived.Record) error {
	reader, err := s.Store.OpenOrganization(ctx, before)
	if err != nil {
		return err
	}
	original, err := streamjson.Parse(ctx, s.Scratch, reader, resourcebudget.FromContext(ctx, s.Budget), s.DiskBytes)
	reader.Close()
	if err != nil {
		return err
	}
	defer original.Close()
	record.Embedding, err = s.Store.RawEmbedding(ctx, before)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if len(record.Embedding) == 0 {
		record.Embedding, err = s.embedSemanticAnalysis(ctx, record.Analysis)
		if err != nil {
			return err
		}
	}
	record.Status, record.Error = "ready", ""
	if record.SemanticReceipt.Status == semantics.SubmissionUncertain {
		record.Status, record.Error = "uncertain", record.SemanticReceipt.Uncertainty
	}
	writeOrg := func(w io.Writer) error {
		analysis, ok, err := original.Root().Field("analysis")
		if err != nil {
			return err
		}
		if ok {
			organization, ok, err := analysis.Field("organization")
			if err != nil {
				return err
			}
			if ok {
				return organization.Copy(w)
			}
		}
		_, err = io.WriteString(w, "null")
		return err
	}
	data, err := streamjson.Build(ctx, s.Scratch, resourcebudget.FromContext(ctx, s.Budget), s.DiskBytes, func(w io.Writer) error {
		return s.writeWithOrganization(ctx, w, record, writeOrg)
	})
	if err != nil {
		return err
	}
	defer data.Close()
	next, err := s.Store.StageOrganization(ctx, before.Generation, streamjson.RawSource{Node: data.Root()})
	if err != nil {
		return err
	}
	if next.Expected != before.ID {
		return errors.New("向量恢复期间组织已变化")
	}
	return s.Store.PublishOrganization(ctx, next)
}
