package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

var _ contract.ProductCapability = (*StreamingAssets)(nil)
var _ contract.SearchPageCapability = (*StreamingAssets)(nil)
var _ contract.KernelLifecycle = (*StreamingAssets)(nil)

func readResultValue(ctx context.Context, r *contract.StreamResult, out any) (err error) {
	defer resourcebudget.CloseInto(&err, r.Close)
	reader, err := r.Value.Open(ctx)
	if err != nil {
		return err
	}
	err = errors.Join(json.NewDecoder(reader).Decode(out), reader.Close())
	if err == nil && r.Check != nil {
		err = r.Check(ctx)
	}
	return err
}

// The typed port is retained for small in-process callers. Protocol adapters
// use ExecuteStream directly so neither requests nor answers are materialized.
func streamValue[T any](ctx context.Context, s *StreamingAssets, operation string, input any) (out T, failure error) {
	doc, e := streamjson.Build(ctx, s.Scratch, s.Budget, s.DiskBytes, func(w io.Writer) error { return json.NewEncoder(w).Encode(input) })
	if e != nil {
		return out, e
	}
	if operation == "ownward_purge" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		closeInput, err := rpcstream.OwnInput(ctx, operation, doc, doc.Root(), s.VerifyDeliveryLease, s.Store.PinDelivery, cancel)
		if err != nil {
			return out, errors.Join(err, rpcstream.CloseInput(doc.Close))
		}
		defer func() { failure = errors.Join(failure, rpcstream.CloseInput(closeInput)) }()
	} else {
		defer resourcebudget.CloseInto(&failure, doc.Close)
	}
	result, e := s.ExecuteStream(ctx, contract.StreamRequest{Operation: operation, Arguments: rpcstream.OwnedArguments{RawSource: streamjson.RawSource{Node: doc.Root()}}})
	if e != nil {
		return out, e
	}
	e = readResultValue(ctx, result, &out)
	if e == nil && result.ConfirmPage != nil {
		e = result.ConfirmPage(ctx)
	}
	return out, e
}
func (s *StreamingAssets) Rules(context.Context) string { return CollaborationRules }
func createValue(v contract.CreateInput) map[string]any {
	out := map[string]any{"content": v.Content, "contexts": v.Contexts, "explicit_relations": v.Relations, "source": v.Source}
	if strings.TrimSpace(v.ClientOperationID) != "" {
		out["client_operation_id"] = strings.TrimSpace(v.ClientOperationID)
	}
	return out
}
func (s *StreamingAssets) Create(ctx context.Context, v contract.CreateInput) (contract.MutationResult, error) {
	return streamValue[contract.MutationResult](ctx, s, "ownward_create", createValue(v))
}
func (s *StreamingAssets) CreateBatch(ctx context.Context, v []contract.CreateInput) ([]contract.MutationBatchResult, error) {
	items := make([]map[string]any, len(v))
	for i, x := range v {
		x.ClientOperationID = ""
		items[i] = createValue(x)
	}
	out, e := streamValue[struct {
		Results []contract.MutationBatchResult `json:"results"`
	}](ctx, s, "ownward_create_batch", map[string]any{"items": items})
	return out.Results, e
}
func (s *StreamingAssets) Update(ctx context.Context, v contract.UpdateInput) (contract.MutationResult, error) {
	input := map[string]any{"id": v.ID, "expected_revision": v.ExpectedRevision}
	if v.Patches != nil {
		input["patches"] = v.Patches
	}
	if strings.TrimSpace(v.ClientOperationID) != "" {
		input["client_operation_id"] = strings.TrimSpace(v.ClientOperationID)
	}
	if v.KeepOriginal {
		input["keep_original"] = true
	}
	if v.Content != nil {
		input["content"] = *v.Content
	}
	if v.Contexts != nil {
		input["contexts"] = *v.Contexts
	}
	if v.Relations != nil {
		input["explicit_relations"] = *v.Relations
	}
	if v.Source != nil {
		input["source"] = *v.Source
	}
	return streamValue[contract.MutationResult](ctx, s, "ownward_update", input)
}
func (s *StreamingAssets) ReadInformation(ctx context.Context, id string, options ...contract.ReadOptions) (contract.InformationRead, error) {
	in := contract.ReadInput{ID: id}
	if len(options) > 0 {
		in.ReadOptions = options[0]
	}
	return streamValue[contract.InformationRead](ctx, s, "ownward_read", in)
}

// Read is the in-process whole-document convenience. It follows the same signed
// pages as a tool caller and only assembles unbounded content at that caller's request.
func (s *StreamingAssets) Read(ctx context.Context, id string) (domain.Information, error) {
	var result domain.Information
	var text, fragment strings.Builder
	var cursor string
	for {
		page, e := s.ReadInformation(ctx, id, contract.ReadOptions{Continuation: cursor})
		if e != nil {
			return domain.Information{}, e
		}
		if result.ID == "" {
			access, e := s.Store.BeginAccess(ctx, contract.AuthenticationDigest(ctx), contract.ReadPermission)
			if e != nil {
				return result, e
			}
			m, e := s.Store.ReadAssetMeta(access, id, page.Revision)
			if e != nil {
				return result, e
			}
			result = domain.Information{Schema: domain.AssetSchema, ID: page.ID, Revision: page.Revision, CreatedAt: page.CreatedAt, UpdatedAt: page.UpdatedAt, Kind: m.Kind}
		}
		result.Contexts = append(result.Contexts, page.Contexts...)
		result.Relations = append(result.Relations, page.Relations...)
		if page.Source != nil {
			result.Source = *page.Source
		}
		for _, f := range page.Fragments {
			if f.Field == "clarifications" {
				continue
			}
			fragment.WriteString(f.Text)
			if !f.Complete {
				continue
			}
			raw := []byte(fragment.String())
			fragment.Reset()
			switch f.Field {
			case "contexts":
				var c domain.Context
				e = json.Unmarshal(raw, &c)
				result.Contexts = append(result.Contexts, c)
			case "explicit_relations":
				var r domain.ExplicitRelation
				e = json.Unmarshal(raw, &r)
				result.Relations = append(result.Relations, r)
			case "source":
				e = json.Unmarshal(raw, &result.Source)
			}
			if e != nil {
				return domain.Information{}, e
			}
		}
		text.WriteString(page.Content)
		if !page.HasMore {
			break
		}
		if page.Continuation == "" || page.Continuation == cursor {
			return domain.Information{}, errors.New("读取没有有效后续位置")
		}
		cursor = page.Continuation
	}
	result.Content = text.String()
	return result, nil
}

func (s *StreamingAssets) ReadEvidenceWithBasis(ctx context.Context, id string) (contract.EvidenceRead, error) {
	page, err := streamValue[contract.EvidenceReadPage](ctx, s, "ownward_evidence_read", contract.EvidenceReadInput{ID: id})
	if err != nil {
		return contract.EvidenceRead{}, err
	}
	if len(page.Items) != 1 {
		return contract.EvidenceRead{}, errors.New("未返回请求的证据")
	}
	item := page.Items[0]
	if item.Error != "" {
		return item, errors.New(item.Error)
	}
	return item, nil
}
func (s *StreamingAssets) ReadEvidence(ctx context.Context, id string) (domain.Evidence, error) {
	v, e := s.ReadEvidenceWithBasis(ctx, id)
	return domain.Evidence{Schema: domain.EvidenceSchema, ID: v.ID, SourceID: v.SourceID, SourceRevision: v.SourceRevision, StartRune: v.StartRune, EndRune: v.EndRune, SourcePrelude: v.SourcePrelude, Content: v.Text}, e
}
func (s *StreamingAssets) SearchPage(ctx context.Context, v contract.SearchInput) (contract.SearchPage, error) {
	req := map[string]any{"query": v.Query, "contexts": v.Contexts, "limit": v.Limit, "scope": v.Scope, "disable_relation_expansion": v.DisableRelationExpansion}
	if strings.TrimSpace(v.Cursor) != "" {
		req["cursor"] = strings.TrimSpace(v.Cursor)
	}
	return streamValue[contract.SearchPage](ctx, s, "ownward_search", req)
}

func (s *StreamingAssets) Search(ctx context.Context, v contract.SearchInput) ([]contract.SearchResult, error) {
	page, err := s.SearchPage(ctx, v)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(v.Cursor) != "" || !page.Incomplete || page.NextCursor == "" {
		return page.Results, nil
	}
	targetLimit := v.Limit
	if targetLimit == 0 {
		targetLimit = 10
	}
	collected := append([]contract.SearchResult(nil), page.Results...)
	nextCursor := page.NextCursor
	for len(collected) < targetLimit && nextCursor != "" {
		nextIn := v
		nextIn.Cursor = nextCursor
		nextPage, nErr := s.SearchPage(ctx, nextIn)
		if nErr != nil {
			return nil, nErr
		}
		if len(nextPage.Results) == 0 {
			break
		}
		collected = append(collected, nextPage.Results...)
		if !nextPage.Incomplete {
			break
		}
		nextCursor = nextPage.NextCursor
	}
	if len(collected) > targetLimit {
		collected = collected[:targetLimit]
	}
	return collected, nil
}
func (s *StreamingAssets) SearchEvidence(ctx context.Context, v contract.EvidenceSearchInput) ([]domain.EvidenceReference, error) {
	page, e := s.SearchEvidencePage(ctx, v)
	return page.Evidence, e
}
func (s *StreamingAssets) SearchEvidencePage(ctx context.Context, v contract.EvidenceSearchInput) (contract.EvidenceSearchPage, error) {
	return streamValue[contract.EvidenceSearchPage](ctx, s, "ownward_evidence_search", v)
}
func (s *StreamingAssets) Navigate(ctx context.Context, ids, types []string, depth, limit int) (contract.NavigationResult, error) {
	args := map[string]any{"relation_types": types}
	if len(ids) == 1 && strings.HasPrefix(ids[0], "nav3:") {
		args["continuation"] = ids[0]
	} else {
		args["ids"] = ids
	}
	if depth > 0 {
		args["depth"] = depth
	}
	if limit > 0 {
		args["limit"] = limit
	}
	return streamValue[contract.NavigationResult](ctx, s, "ownward_navigate", args)
}
func (s *StreamingAssets) SemanticWork(ctx context.Context, limit int) ([]semantics.Work, error) {
	return s.typedSemanticWork(ctx, map[string]any{"limit": limit})
}
func (s *StreamingAssets) SemanticWorkFor(ctx context.Context, ids []string) ([]semantics.Work, error) {
	return s.typedSemanticWork(ctx, map[string]any{"asset_ids": ids})
}
func (s *StreamingAssets) typedSemanticWork(ctx context.Context, args any) ([]semantics.Work, error) {
	out, e := streamValue[struct {
		Work []semantics.Work `json:"work"`
	}](ctx, s, "ownward_semantic_work", args)
	for i := range out.Work {
		item := &out.Work[i]
		if item.PageStartRune == 0 && item.PageEndRune == item.TotalRunes && item.Asset.Content == "" {
			var body strings.Builder
			for _, p := range item.Passages {
				body.WriteString(p.Text)
			}
			item.Asset.Content = body.String()
		}
	}
	return out.Work, e
}
func (s *StreamingAssets) LeasedWorkPage(ctx context.Context, l contract.OrganizationLease, offset int) (semantics.Work, error) {
	page, _, _, e := s.semanticPageForExecutor(ctx, l, offset, false)
	return page, e
}

// RetainSemanticInput binds the first page and its full work-reference closure
// to the durable delivery registry before copying any material for model I/O.
// Subsequent pages of this work carry only slices of the same target.
func (s *StreamingAssets) RetainSemanticInput(ctx context.Context, l contract.OrganizationLease) (semantics.Work, string, io.Closer, error) {
	return s.semanticPageForExecutor(ctx, l, 0, true)
}
func (s *StreamingAssets) semanticPageForExecutor(ctx context.Context, l contract.OrganizationLease, offset int, retain bool) (page semantics.Work, id string, pin io.Closer, err error) {
	args, e := json.Marshal(map[string]any{"asset_ids": []string{l.AssetID}, "lease": l.Lease, "passage_offset": offset})
	if e != nil {
		return page, "", nil, e
	}
	result, e := s.ExecuteStream(ctx, contract.StreamRequest{Operation: "ownward_semantic_work", Arguments: boundedstore.StringSource(args)})
	if e != nil {
		return page, "", nil, e
	}
	if retain {
		lease, e := result.AcquireDelivery(ctx)
		if e != nil {
			resourcebudget.CloseInto(&e, result.Close)
			return page, "", nil, e
		}
		id = lease.LeaseID
		pin, e = s.PinDelivery(ctx, id)
		defer func(leaseID string, guard io.Closer) {
			if err != nil {
				if guard != nil {
					err = errors.Join(err, guard.Close())
				}
				_, ce := s.VerifyDeliveryLease(context.WithoutCancel(ctx), contract.DeliveryLeaseRequest{Action: "release", LeaseID: leaseID})
				err = errors.Join(err, ce)
				id = ""
			}
		}(id, pin)
		if e != nil {
			resourcebudget.CloseInto(&e, result.Close)
			return page, "", nil, e
		}
	}
	var envelope struct {
		Work []semantics.Work `json:"work"`
	}
	if e = readResultValue(ctx, result, &envelope); e != nil {
		return page, "", nil, e
	}
	if len(envelope.Work) != 1 {
		return page, "", nil, boundedstore.ErrOrganizationLease
	}
	if result.ConfirmPage != nil {
		if e = result.ConfirmPage(ctx); e != nil {
			return page, "", nil, e
		}
	}
	return envelope.Work[0], id, pin, nil
}
func (s *StreamingAssets) SubmitSemantic(ctx context.Context, value semantics.Submission) (contract.OrganizationState, error) {
	return s.submitSemanticValue(ctx, value)
}

// SubmitExecutorResult binds only kernel-owned identity fields. Keep the model
// payload opaque until the same streaming parser used by standard MCP reads it.
func (s *StreamingAssets) SubmitExecutorResult(ctx context.Context, l contract.OrganizationLease, workID string, capability semantics.Capability, raw []byte) (contract.OrganizationState, error) {
	var fields map[string]json.RawMessage
	if e := json.Unmarshal(raw, &fields); e != nil || fields == nil {
		return contract.OrganizationState{}, &semantics.ValidationError{Pointer: "", Message: "model result must be a JSON object", Hint: "submit status and analysis"}
	}
	for key, value := range map[string]any{"schema": semantics.SubmissionSchema, "work_id": workID, "asset_id": l.AssetID, "asset_revision": l.Revision, "execution_lease": l.Lease, "capability": capability} {
		v, e := json.Marshal(value)
		if e != nil {
			return contract.OrganizationState{}, e
		}
		fields[key] = v
	}
	return s.submitSemanticValue(ctx, fields)
}
func (s *StreamingAssets) submitSemanticValue(ctx context.Context, value any) (contract.OrganizationState, error) {
	out, e := streamValue[struct {
		Organization contract.OrganizationState `json:"organization"`
	}](ctx, s, "ownward_semantic_submit", map[string]any{"submission": value})
	return out.Organization, e
}
func (s *StreamingAssets) SubmitSemanticBatch(ctx context.Context, values []semantics.Submission) ([]contract.SemanticSubmissionResult, error) {
	out, e := streamValue[struct {
		Results []contract.SemanticSubmissionResult `json:"results"`
	}](ctx, s, "ownward_semantic_submit_batch", map[string]any{"submissions": values})
	return out.Results, e
}
func (s *StreamingAssets) CheckInformation(ctx context.Context, bases []string) ([]contract.InformationCheck, error) {
	out, e := streamValue[contract.CheckResult](ctx, s, "ownward_check", map[string]any{"bases": bases})
	if e != nil {
		return nil, e
	}
	for i := range out.Results {
		out.Results[i].Basis = bases[out.Results[i].Index]
	}
	for _, d := range out.Details {
		if d.Index >= 0 && d.Index < len(out.Results) {
			out.Results[d.Index].Clarifications = d.Clarifications
			out.Results[d.Index].HasUnshownClarifications = d.HasUnshownClarifications
		}
	}
	return out.Results, nil
}
func (s *StreamingAssets) Organization(id string) (state contract.OrganizationState, err error) {
	return s.organizationStatus(context.Background(), id)
}

func (s *StreamingAssets) organizationStatus(ctx context.Context, id string) (contract.OrganizationState, error) {
	meta, e := s.Store.ReadAssetMetaScope(ctx, id, 0, true)
	if e != nil {
		return contract.OrganizationState{}, e
	}
	state := contract.OrganizationState{Status: "indexing", Revision: meta.Revision}
	g, _, e := s.Store.Generation(ctx)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return state, e
	}
	if g != "" {
		v, e := s.Store.CurrentOrganizationScope(ctx, g, id, true)
		if e == nil {
			r, e := s.Store.RecordHeader(ctx, v)
			if e != nil {
				return state, e
			}
			state = organizationState(r)
		} else if !errors.Is(e, sql.ErrNoRows) && !errors.Is(e, boundedstore.ErrNotFound) {
			return state, e
		}
	}
	reason, e := s.Store.OrganizationBlockReason(ctx, id, meta.Revision, g)
	if e != nil {
		return state, e
	}
	if reason != "" {
		state.Error = reason
	}
	return state, nil
}
func (s *StreamingAssets) SemanticStatus() map[string]int {
	out, _ := s.Store.SemanticCounts(context.Background())
	return out
}
func (s *StreamingAssets) Maintain(ctx context.Context, rebuild bool) (map[string]int, error) {
	if e := s.Store.CheckAccess(ctx); e != nil {
		return nil, e
	}
	ctx = boundedstore.WithRebuildAccess(ctx)
	if rebuild {
		if !s.rebuildMu.TryLock() {
			return nil, errors.New("已有重建正在进行")
		}
		defer s.rebuildMu.Unlock()
		if e := s.Store.DrainMaintenance(ctx); e != nil {
			return nil, e
		}
		if e := s.rebuildStreaming(ctx); e != nil {
			return nil, e
		}
		if s.Embedder != nil {
			// 先退役旧世代及关联向量块，幸存成员回到增量后再合并尾块。
			if e := s.Store.DrainMaintenance(ctx); e != nil {
				return nil, e
			}
			if e := s.Store.PackAllVectors(ctx); e != nil {
				return nil, e
			}
		}
	} else {
		// A temporarily unavailable model must not prevent storage reclamation.
		vectorErr := s.DrainShortVectors(ctx)
		packErr := s.Store.PackAllVectors(ctx)
		if err := errors.Join(vectorErr, packErr); err != nil {
			return nil, errors.Join(err, s.Store.DrainMaintenance(ctx))
		}
	}
	if e := s.Store.DrainMaintenance(ctx); e != nil {
		return nil, e
	}
	return s.Store.SemanticCounts(ctx)
}
func (s *StreamingAssets) Close() error {
	s.StopShortVectorWorker()
	return errors.Join(s.cleanDeliveryMaterials(true), s.Store.Close())
}
