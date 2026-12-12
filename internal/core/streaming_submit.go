package core

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"io"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/semanticstream"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func (s *StreamingAssets) sourcePrefix(ctx context.Context, m contract.AssetMeta, limit int) (string, error) {
	r, e := s.Store.OpenContentScope(ctx, m.ID, m.Revision, m.LifecycleState == contract.LifecycleArchived)
	if e != nil {
		return "", e
	}
	defer r.Close()
	b := bufio.NewReaderSize(r, streamjson.BufferBytes)
	out := make([]rune, 0, limit)
	for len(out) < limit {
		v, _, e := b.ReadRune()
		if e == io.EOF {
			break
		}
		if e != nil {
			return "", e
		}
		out = append(out, v)
	}
	return string(out), nil
}

func (s *StreamingAssets) submitStreamingSemantic(ctx context.Context, node streamjson.Node, peerEpochs map[contract.AssetVersion]uint64, retained *[]func(*error)) (out OrganizationState, failure error) {
	var v boundedstore.OrganizationVersion
	var record derived.Record
	var normalized semantics.Submission
	var generation string
	var orgDocument *streamjson.Document
	var input semantics.Submission
	var receipt semantics.SubmissionReceipt
	var assetID string
	if e := semanticOptional(node, "asset_id", &assetID, 4096); e != nil {
		return OrganizationState{}, e
	}
	var lease string
	if e := semanticOptional(node, "execution_lease", &lease, 256); e != nil {
		return OrganizationState{}, e
	}
	ctx = boundedstore.WithOrganizationExecution(ctx, assetID, lease)
	completedReplay := false
	if e := s.Store.CheckOrganizationExecution(ctx, assetID); e != nil {
		if !errors.Is(e, boundedstore.ErrOrganizationLease) {
			return OrganizationState{}, e
		}
		if e = s.Store.CheckOrganizationReplay(ctx, assetID); e != nil {
			return OrganizationState{}, e
		}
		completedReplay = true
	}
	writeOrg := func(w io.Writer) error {
		if orgDocument == nil {
			_, e := io.WriteString(w, "null")
			return e
		}
		return orgDocument.Root().Copy(w)
	}
	var requiredRunes *int64
	releaseInputs, e := s.captureInputs(ctx, func(ctx context.Context) (failure error) {
		var e error
		generation, _, e = s.Store.Generation(ctx)
		if e != nil {
			return e
		}
		v, e = s.Store.CurrentOrganization(ctx, generation, assetID)
		if e != nil {
			return e
		}
		record, e = s.Store.RecordHeader(ctx, v)
		if e != nil {
			return e
		}
		ref := record.SemanticWorkReference
		if ref == nil {
			return errors.New("语义工作不存在或已经过期")
		}
		m, e := s.Store.ReadAssetMeta(ctx, assetID, ref.Revision)
		if e != nil {
			return e
		}
		prefix, e := s.sourcePrefix(ctx, m, 513)
		if e != nil {
			return e
		}
		asset := domain.Information{ID: m.ID, Revision: m.Revision, Content: prefix, Kind: m.Kind, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt}
		var orgNode streamjson.Node
		input, orgNode, e = s.readSemanticHeader(ctx, node, asset)
		if e != nil {
			return e
		}
		whole, e := s.unpackWorkID(ctx, ref, input.WorkID)
		if e != nil {
			return e
		}
		input.WorkID = ref.ID
		if lease == "" && record.SemanticReceipt == nil && input.Status == semantics.SubmissionComplete && !whole {
			return errors.New("跨页完成须持有同一租约并读完全文")
		}
		if len(input.InputAssets) > 660 {
			return errors.New("语义调用的输入引用超过有界批量范围")
		}
		claimedEpochs := map[contract.AssetVersion]uint64{}
		if peerEpochs != nil {
			for k, ep := range peerEpochs {
				claimedEpochs[k] = ep
			}
		}
		if ref.AssetID != "" && ref.Revision != 0 && ref.SourceEpoch != 0 {
			claimedEpochs[contract.AssetVersion{ID: ref.AssetID, Revision: ref.Revision}] = ref.SourceEpoch
		}
		for _, cand := range ref.Candidates {
			if cand.ID != "" && cand.Revision != 0 && cand.SourceEpoch != 0 {
				claimedEpochs[contract.AssetVersion{ID: cand.ID, Revision: cand.Revision}] = cand.SourceEpoch
			}
		}
		if record.SemanticReceipt != nil {
			for _, prev := range record.InputAssets {
				if prev.ID != "" && prev.Revision != 0 && prev.SourceEpoch != 0 {
					key := contract.AssetVersion{ID: prev.ID, Revision: prev.Revision}
					if _, exists := claimedEpochs[key]; !exists {
						claimedEpochs[key] = prev.SourceEpoch
					}
				}
			}
		}

		for i := range input.InputAssets {
			ia := &input.InputAssets[i]
			if ia.ID == "" || ia.Revision == 0 {
				return errors.New("语义输入引用身份或版本无效")
			}
			if ia.Basis != "" {
				verifiedEp, bErr := s.verifyInputAssetBasis(ctx, ia.ID, ia.Revision, ia.Basis)
				if bErr != nil {
					return bErr
				}
				if ia.SourceEpoch != 0 && ia.SourceEpoch != verifiedEp {
					return errors.New("补充输入资产的来源纪元与读取依据（basis）不一致")
				}
				ia.SourceEpoch = verifiedEp
				ia.Basis = ""
				continue
			}
			claimedEp, ok := claimedEpochs[contract.AssetVersion{ID: ia.ID, Revision: ia.Revision}]
			if !ok || claimedEp == 0 {
				return errors.New("补充输入资产缺少可验证的读取依据（basis），请重新读取并携带 basis 提交")
			}
			if ia.SourceEpoch != 0 && ia.SourceEpoch != claimedEp {
				return errors.New("输入资产声明的来源纪元与工作领取时的纪元不一致")
			}
			ia.SourceEpoch = claimedEp
		}

		for _, refs := range [][]semantics.CandidateReference{ref.Candidates, record.InputAssets, input.InputAssets} {
			if e = s.Store.ReferencesCurrent(ctx, generation, refs); e != nil {
				return e
			}
		}
		if ref.SourceEpoch != 0 {
			curTargetEpoch, epErr := s.Store.SourceEpoch(ctx, m.ID)
			if epErr != nil {
				return epErr
			}
			if curTargetEpoch != ref.SourceEpoch {
				return errors.New("语义目标资产更正状态已变化，请接续当前语义工作")
			}
		}
		if record.SemanticReceipt == nil && v.Snapshot != ref.TargetSnapshot {
			return errors.New("目标组织已被替换，请接续当前语义工作")
		}
		refs := append(append([]semantics.CandidateReference(nil), ref.Candidates...), input.InputAssets...)
		normalized, e = semantics.NormalizeSubmissionFields(*ref, asset, input, time.Now().UTC(), refs)
		if e != nil {
			return e
		}
		if lease != "" && normalized.Status == semantics.SubmissionComplete && record.SemanticReceipt == nil {
			requiredRunes = ref.TargetRunes
			if requiredRunes == nil {
				src, er := s.Store.OpenContent(ctx, m.ID, m.Revision)
				if er != nil {
					return er
				}
				_, n, er := semantics.VisitPassages(ctx, src, func(semantics.Passage) error { return nil })
				if er = errors.Join(er, src.Close()); er != nil {
					return er
				}
				requiredRunes = &n
			}
			if er := s.Store.CheckOrganizationCoverage(boundedstore.WithRequiredOrganizationCoverage(ctx, *requiredRunes), m.ID, m.Revision, generation); er != nil {
				return er
			}
		}
		resolver := &semanticResolver{streamingTexts: &streamingTexts{ctx: ctx, s: s, bodies: map[string]*streamedBody{}, revisions: map[string]uint64{asset.ID: asset.Revision}}, generation: generation, references: map[string]semantics.CandidateReference{}, documents: map[string]*streamjson.Document{}}
		defer resourcebudget.CloseInto(&failure, resolver.close)
		for _, r := range refs {
			resolver.revisions[r.ID] = r.Revision
			old, ok := resolver.references[r.ID]
			if !ok || old.OrganizationSnapshot == "" {
				resolver.references[r.ID] = r
			}
		}
		org, e := semanticstream.ReadOrganization(orgNode)
		if e != nil {
			return e
		}
		org, e = semanticstream.Normalize(ctx, asset.ID, asset.Revision, org, resolver)
		if e != nil {
			return e
		}
		if org != nil {
			orgDocument, e = streamjson.Build(ctx, s.Scratch, resourcebudget.FromContext(ctx, s.Budget), s.DiskBytes, func(w io.Writer) error { return org.Write(ctx, w) })
			if e != nil {
				return e
			}
			normalized.Analysis.Organization = &semantics.Organization{Schema: org.Schema, Snapshot: org.Snapshot}
		}
		receipt, e = s.streamReceipt(ctx, normalized, writeOrg)
		if e != nil {
			return e
		}
		if record.SemanticReceipt != nil && (record.SemanticReceipt.Validate() != nil || record.SemanticReceipt.SHA256 != receipt.SHA256) {
			return ErrSemanticConflict
		}
		record.Embedding, e = s.Store.RawEmbedding(ctx, v)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		return nil
	})
	defer func() {
		if failure == nil && out.Error != "" {
			*retained = append(*retained, releaseInputs)
		} else {
			releaseInputs(&failure)
		}
	}()
	if orgDocument != nil {
		defer resourcebudget.CloseInto(&failure, orgDocument.Close)
	}
	if e != nil {
		return OrganizationState{}, e
	}
	if requiredRunes != nil {
		ctx = boundedstore.WithRequiredOrganizationCoverage(ctx, *requiredRunes)
	}
	if completedReplay && record.SemanticReceipt == nil {
		return OrganizationState{}, boundedstore.ErrOrganizationLease
	}
	if record.SemanticReceipt != nil {
		if len(record.Embedding) == 0 && s.Embedder != nil {
			if e := s.resumeOrganizationVector(ctx, v, record); e != nil {
				if ctx.Err() != nil {
					return OrganizationState{}, ctx.Err()
				}
				return organizationState(record), nil
			}
		}
		return s.organizationStatus(ctx, assetID)
	}
	// Model work never holds a SQLite read snapshot.
	var embeddingErr error
	if len(record.Embedding) == 0 && s.Embedder != nil {
		if normalized.Status == semantics.SubmissionUncertain {
			meta, e := s.Store.ReadAssetMeta(ctx, assetID, normalized.Revision)
			if e != nil {
				return OrganizationState{}, e
			}
			record.Embedding, embeddingErr = s.organizationBase(ctx, meta, v.Generation, v.ID)
			record.BodyVector = embeddingErr == nil
		} else {
			record.Embedding, embeddingErr = s.embedSemanticAnalysis(ctx, normalized.Analysis)
			record.BodyVector = false
		}
	}
	record.SemanticReceipt = &receipt
	record.GeneratedAt = receipt.AcceptedAt
	record.Provider = "semantic:" + normalized.Capability.ID + "/" + normalized.Capability.Version
	record.Analysis = normalized.Analysis
	record.InputAssets = append(record.InputAssets, normalized.InputAssets...)
	record.InputAssets = derived.Inputs(record)
	record.Status = "organized"
	record.Error = ""
	if normalized.Status == semantics.SubmissionUncertain {
		record.Status = "local_vector_ready"
		record.Error = normalized.Uncertainty
	}
	if len(record.Embedding) == 0 {
		record.Status = "indexing"
		record.Error = "向量仍待生成"
		if embeddingErr != nil {
			record.Error = embeddingErr.Error()
		}
		if normalized.Status == semantics.SubmissionUncertain {
			record.Error = normalized.Uncertainty
		}
	}
	// The staged version must still replace exactly the work normalized above.
	data, e := streamjson.Build(ctx, s.Scratch, resourcebudget.FromContext(ctx, s.Budget), s.DiskBytes, func(w io.Writer) error { return s.writeWithOrganization(ctx, w, record, writeOrg) })
	if e != nil {
		return OrganizationState{}, e
	}
	defer resourcebudget.CloseInto(&failure, data.Close)
	next, e := s.Store.StageOrganization(ctx, generation, streamjson.RawSource{Node: data.Root()})
	if e != nil {
		return OrganizationState{}, e
	}
	if next.Expected != v.ID {
		return OrganizationState{}, errors.Join(errors.New("语义工作已被并发结果替换"), s.Store.AbandonStagedOrganization(ctx, next))
	}
	if e = s.Store.PublishOrganization(ctx, next); e != nil {
		return OrganizationState{}, errors.Join(e, s.Store.AbandonStagedOrganization(ctx, next))
	}
	return organizationState(record), nil
}

func (s *StreamingAssets) semanticSubmitTool(ctx context.Context, operation string, args streamjson.Node) (response *contract.StreamResult, failure error) {
	// 只有开放的说明可能携带引用。保留它的真实来源，直到结果登记接管。
	var retained []func(*error)
	defer func() {
		for _, release := range retained {
			release(&failure)
		}
		if failure != nil && response != nil {
			resourcebudget.CloseInto(&failure, response.Close)
			response = nil
		}
	}()
	key := "submission"
	if operation == "ownward_semantic_submit_batch" {
		key = "submissions"
	}
	node, ok, e := args.Field(key)
	if e != nil {
		return nil, e
	}
	if !ok {
		return nil, errors.New("缺少语义提交")
	}
	nodes := []streamjson.Node{node}
	if key == "submissions" {
		if node.Kind != '[' || node.Count < 1 || node.Count > 20 {
			return nil, errors.New("批量语义结果数量必须介于一和二十之间")
		}
		nodes = nil
		c := node.Children()
		for {
			n, e := c.Next()
			if e == io.EOF {
				break
			}
			if e != nil {
				return nil, e
			}
			nodes = append(nodes, n)
		}
	}
	var peerEpochs map[contract.AssetVersion]uint64
	if len(nodes) > 1 {
		peerEpochs = s.collectBatchClaimedEpochs(ctx, nodes)
	}
	var reasons []string
	results := make([]SemanticSubmissionResult, 0, len(nodes))
	for _, n := range nodes {
		var workID string
		e = semanticOptional(n, "work_id", &workID, 4096)
		var state OrganizationState
		if e == nil {
			state, e = s.submitStreamingSemantic(ctx, n, peerEpochs, &retained)
		}
		if e != nil && key == "submission" {
			return nil, e
		}
		if e != nil {
			results = append(results, SemanticSubmissionResult{WorkID: workID, Error: e.Error()})
			continue
		}
		if state.Error != "" {
			var id string
			if err := semanticOptional(n, "asset_id", &id, 4096); err != nil {
				return nil, err
			}
			if reasons == nil {
				reasons = make([]string, len(nodes))
			}
			reasons[len(results)] = id
		}
		results = append(results, SemanticSubmissionResult{WorkID: workID, Organization: state})
	}
	payload := map[string]any{"results": results}
	if key == "submission" {
		payload = map[string]any{"organization": results[0].Organization}
	}
	if len(reasons) == 0 {
		return s.directJSONResult(ctx, payload)
	}
	return s.buildRetrieval(ctx, func(ctx context.Context, w io.Writer) error {
		for i, id := range reasons {
			if id == "" {
				continue
			}
			current, err := s.organizationStatus(ctx, id)
			if err != nil {
				return err
			}
			if current != results[i].Organization {
				return boundedstore.ErrSnapshotInterrupted
			}
		}
		return writeJSON(w, payload)
	})
}

func (s *StreamingAssets) collectBatchClaimedEpochs(ctx context.Context, nodes []streamjson.Node) map[contract.AssetVersion]uint64 {
	out := map[contract.AssetVersion]uint64{}
	_ = s.Store.WithSnapshot(ctx, func(ctx context.Context) error {
		gen, _, err := s.Store.Generation(ctx)
		if err != nil {
			return nil
		}
		for _, n := range nodes {
			var assetID, workID string
			if semanticOptional(n, "asset_id", &assetID, 4096) != nil || semanticOptional(n, "work_id", &workID, 4096) != nil || assetID == "" || workID == "" {
				continue
			}
			v, err := s.Store.CurrentOrganization(ctx, gen, assetID)
			if err != nil {
				continue
			}
			rec, err := s.Store.RecordHeader(ctx, v)
			if err != nil || rec.SemanticWorkReference == nil {
				continue
			}
			if _, err := s.unpackWorkID(ctx, rec.SemanticWorkReference, workID); err != nil {
				continue
			}
			ref := rec.SemanticWorkReference
			if ref.AssetID != "" && ref.Revision != 0 && ref.SourceEpoch != 0 {
				out[contract.AssetVersion{ID: ref.AssetID, Revision: ref.Revision}] = ref.SourceEpoch
			}
			for _, c := range ref.Candidates {
				if c.ID != "" && c.Revision != 0 && c.SourceEpoch != 0 {
					out[contract.AssetVersion{ID: c.ID, Revision: c.Revision}] = c.SourceEpoch
				}
			}
		}
		return nil
	})
	return out
}

func (s *StreamingAssets) embedSemanticAnalysis(ctx context.Context, analysis semantics.Analysis) ([]float32, error) {
	chunks := semanticEmbeddingChunks(analysis)
	vectors := make([][]float32, 0, len(chunks))
	for offset := 0; offset < len(chunks); {
		end := boundedEmbeddingBatchEnd(chunks, offset)
		out, err := embedDocumentsPriority(ctx, s.Embedder, chunks[offset:end], isOrganizationWorker(ctx))
		if err != nil {
			return nil, err
		}
		if len(out) != end-offset {
			return nil, errors.New("本地向量能力返回数量无效")
		}
		vectors = append(vectors, out...)
		offset = end
	}
	return aggregateSemanticVectors(vectors)
}
