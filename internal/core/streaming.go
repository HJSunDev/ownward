package core

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/productrules"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func marshalDerivedRecordBytes(rec derived.Record) ([]byte, error) {
	return json.Marshal(rec)
}

// StreamingAssets 是新存储格式的资产执行端口；存储格式交付前不切换旧用户资料。
type StreamingAssets struct {
	locators         locatorPool
	pageStartsMu     sync.Mutex
	pageStarts       [32]semanticPageAnchor
	pageStartNext    int
	Store            *boundedstore.Store
	Budget           *resourcebudget.Budget
	Scratch          string
	DiskBytes        int64
	Embedder         contract.VectorCapability
	KernelGeneration string
	deliveryMu       sync.RWMutex
	rebuildMu        sync.Mutex
	materialMu       sync.Mutex
	materials        map[*deliveryMaterials]struct{}
	calculating      map[*boundedstore.DeliveryBlock]struct{}
	shortVecMu       sync.Mutex
	computingBody    *bodyVectorWork
	shortVecGateOnce sync.Once
	shortVecGate     chan struct{}
	shortVecCancel   context.CancelFunc

	shortVecDone        chan struct{}
	shortVecStopped     bool
	fgSearchActive      atomic.Int32
	lastFgSearchEndMono atomic.Int64
	lastBgProgressMono  atomic.Int64
	bgFairnessClaimMu   sync.Mutex
}

var monotonicOrigin = time.Now()

func monoNowNano() int64 {
	return int64(time.Since(monotonicOrigin))
}

const (
	// 留出连续查询之间一次短写入或读取、导航的往返时间。
	fgSearchBurstGrace       = 250 * time.Millisecond
	maxBackgroundSearchYield = 6000 * time.Millisecond
)

func (s *StreamingAssets) acquireShortVecGate(ctx context.Context) (func(), error) {
	s.shortVecGateOnce.Do(func() {
		s.shortVecGate = make(chan struct{}, 1)
	})
	select {
	case s.shortVecGate <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-s.shortVecGate })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *StreamingAssets) beginForegroundSearch() func() {
	s.fgSearchActive.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			end := monoNowNano()
			for {
				prev := s.lastFgSearchEndMono.Load()
				if end <= prev || s.lastFgSearchEndMono.CompareAndSwap(prev, end) {
					break
				}
			}
			s.fgSearchActive.Add(-1)
		})
	}
}

func (s *StreamingAssets) recordBackgroundProgress() {
	if s == nil {
		return
	}
	now := monoNowNano()
	for {
		prev := s.lastBgProgressMono.Load()
		if now <= prev || s.lastBgProgressMono.CompareAndSwap(prev, now) {
			break
		}
	}
}

func (s *StreamingAssets) shouldYieldBackgroundToSearch() bool {
	if s == nil {
		return false
	}
	now := monoNowNano()
	active := s.fgSearchActive.Load() > 0
	end := s.lastFgSearchEndMono.Load()
	inTail := end > 0 && now-end < int64(fgSearchBurstGrace)
	if !active && !inTail {
		return false
	}
	s.bgFairnessClaimMu.Lock()
	defer s.bgFairnessClaimMu.Unlock()
	last := s.lastBgProgressMono.Load()
	if last == 0 {
		s.lastBgProgressMono.Store(now)
		return true
	}
	if now-last >= int64(maxBackgroundSearchYield) {
		s.lastBgProgressMono.Store(now)
		return false
	}
	return true
}

var _ contract.StreamingProduct = (*StreamingAssets)(nil)

func (s *StreamingAssets) ExecuteStream(ctx context.Context, request contract.StreamRequest) (*contract.StreamResult, error) {
	if request.Operation == "ownward_evidence_search" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, contract.EvidenceSearchTimeout)
		defer cancel()
	}
	if !isOrganizationWorker(ctx) || (request.Operation != "ownward_semantic_work" && request.Operation != "ownward_semantic_submit") {
		return s.executeStream(ctx, request)
	}
	var result *contract.StreamResult
	err := s.Store.WithVectorPublicationRoom(ctx, true, func(phase context.Context) error {
		var err error
		result, err = s.executeStream(phase, request)
		return err
	})
	return result, err
}

func (s *StreamingAssets) streamArguments(ctx context.Context, src contract.ContentSource) (streamjson.Node, *streamjson.Document, error) {
	if prepared, ok := src.(rpcstream.OwnedArguments); ok {
		return prepared.Node.WithContext(ctx), nil, nil
	}
	r, err := src.Open(ctx)
	if err != nil {
		return streamjson.Node{}, nil, err
	}
	doc, err := streamjson.Parse(ctx, s.Scratch, r, s.currentBudget(ctx), s.DiskBytes)
	if err = errors.Join(err, r.Close()); err != nil {
		if doc != nil {
			resourcebudget.CloseInto(&err, doc.Close)
		}
		return streamjson.Node{}, nil, err
	}
	return doc.Root(), doc, nil
}

func (s *StreamingAssets) executeStream(ctx context.Context, request contract.StreamRequest) (result *contract.StreamResult, failure error) {
	if request.Operation == "ownward_semantic_jobs" {
		return s.organizationJobsTool(ctx, request)
	}
	needCleanMaterials := false
	defer func() {
		if needCleanMaterials {
			go func() { _ = s.cleanDeliveryMaterials(false) }()
		}
	}()
	var err error
	// 模型等待期间按实际来源保护计算输入。普通写入仍与重建切换互斥。
	switch request.Operation {
	case "ownward_evidence_search", "ownward_search", "ownward_semantic_work", "ownward_semantic_submit", "ownward_semantic_submit_batch":
	default:
		var leave func()
		ctx, leave, err = s.Store.BeginForeground(ctx)
		if err != nil {
			return nil, err
		}
		defer leave()
	}
	// 一次任务先取得完整工作区，内部阶段再使用子预算，避免多个任务各占一部分后互相等待。
	workspace := int64(4 * resourcebudget.MiB)
	// 篇内定位不再暂存整篇。512 KiB 定位、两份 448 KiB 结果缓冲和 128 KiB 输入
	// 可以在 2 MiB 内同时存活，避免多个等候者耗尽普通配额并驱逐正在复用的向量。
	if request.Operation == "ownward_evidence_search" {
		workspace = 2 * resourcebudget.MiB
	}
	var done func()
	if isOrganizationWorker(ctx) && (request.Operation == "ownward_semantic_work" || request.Operation == "ownward_semantic_submit") {
		// Vector search reserves 2 MiB while the request and source fields are live.
		workspace = 3 * resourcebudget.MiB
		done, err = s.Budget.AcquireBackground(ctx, workspace)
	} else {
		if ready, ok := s.Budget.TryAcquire(workspace); ok {
			done = ready
		} else {
			s.dropIdleLocator()
			done, err = s.Budget.Acquire(ctx, workspace, false)
		}
	}
	if err != nil {
		return nil, err
	}
	defer done()
	work, _ := resourcebudget.New(workspace, 0)
	ctx = resourcebudget.WithContext(ctx, work)
	permission := contract.MaintainPermission
	if request.Operation == "ownward_status" || request.Operation == "ownward_check" || request.Operation == "ownward_rules" || request.Operation == "ownward_read" || request.Operation == "ownward_evidence_search" || request.Operation == "ownward_evidence_read" || request.Operation == "ownward_search" || request.Operation == "ownward_navigate" || request.Operation == "ownward_purge" {
		permission = contract.ReadPermission
	}
	ctx, err = s.Store.BeginAccess(ctx, contract.AuthenticationDigest(ctx), permission)
	if err != nil {
		return nil, err
	}
	args, doc, err := s.streamArguments(ctx, request.Arguments)
	if err != nil {
		return nil, err
	}
	if doc != nil {
		closeInput := doc.Close
		if request.Operation == "ownward_purge" {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			closeInput, err = rpcstream.OwnInput(ctx, request.Operation, doc, args, s.VerifyDeliveryLease, s.Store.PinDelivery, cancel)
			if err != nil {
				return nil, errors.Join(err, rpcstream.CloseInput(doc.Close))
			}
		}
		defer func() {
			if e := rpcstream.CloseInput(closeInput); e != nil {
				if result != nil {
					resourcebudget.CloseInto(&e, result.Close)
					result = nil
				}
				failure = errors.Join(failure, e)
			}
		}()
	}
	if request.Operation == "ownward_check" {
		return s.checkTool(ctx, args)
	}
	if request.Operation == "ownward_rules" {
		return s.directJSONResult(ctx, map[string]any{"version": productrules.Version, "rules": CollaborationRules})
	}
	if request.Operation == "ownward_status" {
		id, e := fieldString(args, "id", 256)
		if e != nil {
			return nil, e
		}
		state, e := s.Organization(id)
		if e != nil {
			return nil, e
		}
		return s.directJSONResult(ctx, map[string]any{"organization": state})
	}
	if request.Operation == "ownward_search" {
		defer s.beginForegroundSearch()()
		return s.searchTool(ctx, args)
	}
	if request.Operation == "ownward_navigate" {
		return s.navigateTool(ctx, args)
	}
	if request.Operation == "ownward_evidence_search" || request.Operation == "ownward_evidence_read" {
		return s.evidenceTool(ctx, request.Operation, args)
	}
	if request.Operation == "ownward_semantic_work" {
		return s.semanticWorkTool(ctx, args)
	}
	if request.Operation == "ownward_semantic_submit" || request.Operation == "ownward_semantic_submit_batch" {
		return s.semanticSubmitTool(ctx, request.Operation, args)
	}
	if request.Operation == "ownward_curate" {
		res, clean, cErr := s.curateTool(ctx, args)
		needCleanMaterials = clean
		return res, cErr
	}
	if request.Operation == "ownward_purge" {
		res, clean, pErr := s.purgeTool(ctx, args)
		needCleanMaterials = clean
		return res, pErr
	}
	if request.Operation == "ownward_read" {
		return s.readTool(ctx, args)
	}
	if request.Operation != "ownward_create" && request.Operation != "ownward_create_batch" && request.Operation != "ownward_update" {
		return nil, errors.New("该流式端口不承担此操作")
	}
	ctx, op, err := s.bindWriteOperation(ctx, request.Operation, args)
	if err != nil {
		return nil, err
	}
	if s.Embedder != nil {
		if _, _, gErr := s.Store.Generation(ctx); errors.Is(gErr, sql.ErrNoRows) {
			if _, err = s.Store.InitializeGeneration(ctx, s.Embedder.Space().ID); err != nil {
				return nil, err
			}
		} else if gErr != nil {
			return nil, gErr
		}
	}
	if receipt, found, err := s.Store.MutationReceipt(ctx, op); err != nil {
		return nil, err
	} else if found {
		return s.mutationResult(ctx, op, request.Operation, args, receipt.Results)
	}
	var inputs []streamjson.Node
	if request.Operation == "ownward_create_batch" {
		items, found, err := args.Field("items")
		if err != nil || !found || items.Kind != '[' || items.Count < 1 || items.Count > 20 {
			return nil, errors.New("每批必须包含一到二十条信息")
		}
		cursor := items.Children()
		for {
			item, e := cursor.Next()
			if e == io.EOF {
				break
			}
			if e != nil {
				return nil, e
			}
			inputs = append(inputs, item)
		}
	} else {
		inputs = []streamjson.Node{args}
	}
	receipt := contract.MutationReceipt{Operation: op}
	var writes []boundedstore.AssetWrite
	defer func() {
		for _, write := range writes {
			_ = s.Store.Abandon(context.WithoutCancel(ctx), write.Payload)
		}
	}()
	for _, input := range inputs {
		write, e := s.prepare(ctx, op, input, request.Operation == "ownward_update")
		if e != nil {
			if request.Operation != "ownward_create_batch" {
				return nil, e
			}
			receipt.Results = append(receipt.Results, contract.MutationOutcome{Error: e.Error()})
			continue
		}
		writes = append(writes, write)
		receipt.Results = append(receipt.Results, contract.MutationOutcome{Asset: contract.AssetVersion{ID: write.Meta.ID, Revision: write.Meta.Revision}})
	}
	if err = s.Store.Publish(ctx, receipt, writes); err != nil {
		return nil, err
	}
	// 并发同操作只有一个回执获准发布，返回真正已经提交的结果。
	actual, found, err := s.Store.MutationReceipt(ctx, op)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("提交后缺少操作回执")
	}
	return s.mutationResult(ctx, op, request.Operation, args, actual.Results)
}

func (s *StreamingAssets) bindWriteOperation(ctx context.Context, operation string, root streamjson.Node) (context.Context, contract.OperationIdentity, error) {
	fieldOpID, hasFieldOpID, err := extractClientOperationID(root)
	if err != nil {
		return ctx, contract.OperationIdentity{}, err
	}
	op, hasOp := contract.Operation(ctx)
	if hasFieldOpID {
		if hasOp && op.ID != "" && op.ID != fieldOpID {
			return ctx, contract.OperationIdentity{}, errors.New("client_operation_id 与传输操作身份不一致")
		}
		op.ID = fieldOpID
	} else if !hasOp || strings.TrimSpace(op.ID) == "" {
		var randomOp [24]byte
		if _, err = rand.Read(randomOp[:]); err != nil {
			return ctx, contract.OperationIdentity{}, err
		}
		op.ID = hex.EncodeToString(randomOp[:])
	}
	if op.System == "" {
		op.System = contract.InformationSystem(ctx)
	}
	if op.Principal == "" {
		op.Principal = contract.LocalPrincipal
	}
	if op.Generation == 0 {
		op.Generation, err = s.Store.OperationGeneration(ctx)
		if err != nil {
			return ctx, contract.OperationIdentity{}, err
		}
	}
	canonicalDigest, err := rpcstream.CanonicalCallDigest(ctx, operation, root)
	if err != nil {
		return ctx, contract.OperationIdentity{}, err
	}
	if hasOp && op.Kind != "" && op.Kind != operation {
		return ctx, contract.OperationIdentity{}, errors.New("操作身份与真实参数不一致")
	}
	if hasOp && op.Digest != "" && op.Digest != canonicalDigest {
		return ctx, contract.OperationIdentity{}, errors.New("操作身份与真实参数不一致")
	}
	op.Kind = operation
	op.Digest = canonicalDigest
	return contract.WithOperation(ctx, op), op, nil
}

func extractClientOperationID(root streamjson.Node) (string, bool, error) {
	v, ok, err := root.Field("client_operation_id")
	if err != nil || !ok {
		return "", false, err
	}
	if v.Kind == 'n' {
		return "", false, errors.New("client_operation_id 不能为空")
	}
	if v.Kind != '"' {
		return "", false, errors.New("client_operation_id 必须为字符串")
	}
	raw, err := v.String(256)
	if err != nil {
		return "", false, errors.New("client_operation_id 长度无效")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, errors.New("client_operation_id 不能为空")
	}
	return trimmed, true, nil
}

func fieldString(n streamjson.Node, key string, maximum int64) (string, error) {
	v, ok, err := n.Field(key)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("缺少字段 " + key)
	}
	return v.String(maximum)
}

type currentPart struct {
	store    *boundedstore.Store
	id       string
	revision uint64
	details  bool
}

func (p currentPart) Open(ctx context.Context) (io.ReadCloser, error) {
	if p.details {
		return p.store.OpenDetails(ctx, p.id, p.revision)
	}
	return p.store.OpenContent(ctx, p.id, p.revision)
}

func (s *StreamingAssets) prepare(ctx context.Context, op contract.OperationIdentity, input streamjson.Node, update bool) (out boundedstore.AssetWrite, failure error) {
	defer func() {
		if failure != nil && out.Payload.ID != "" {
			failure = errors.Join(failure, s.Store.Abandon(context.WithoutCancel(ctx), out.Payload))
		}
	}()
	out.DeferOrganization = true
	now := time.Now().UTC()
	id, err := newID(now)
	if err != nil {
		return out, err
	}
	out.Meta = contract.AssetMeta{ID: id, Revision: 1, CreatedAt: now, UpdatedAt: now, Kind: domain.KindGeneral}
	var old *streamjson.Document
	var stagedSourceEpoch uint64

	if update {
		id, err = fieldString(input, "id", 256)
		if err != nil {
			return out, err
		}
		id = strings.TrimSpace(id)
		v, ok, e := input.Field("expected_revision")
		if e != nil || !ok {
			return out, errors.New("缺少预期版本")
		}
		if err = v.DecodeSmall(&out.ExpectedRevision, 32); err != nil || out.ExpectedRevision == 0 {
			return out, errors.New("预期版本无效")
		}
		out.Meta, err = s.Store.ReadAssetMeta(ctx, id, out.ExpectedRevision)
		if err != nil {
			return out, err
		}
		stagedSourceEpoch, err = s.Store.SourceEpoch(ctx, id)
		if err != nil {
			return out, err
		}
		out.Meta.Revision++
		out.Meta.UpdatedAt = now
		if ko, present, e := input.Field("keep_original"); e != nil {
			return out, e
		} else if present && ko.Kind != 'n' {
			if err = ko.DecodeSmall(&out.KeepOriginal, 8); err != nil {
				return out, errors.New("keep_original 必须是布尔值")
			}
		}
		r, err := s.Store.OpenDetails(ctx, id, out.ExpectedRevision)
		if err != nil {
			return out, err
		}
		old, err = streamjson.Parse(ctx, s.Scratch, r, resourcebudget.FromContext(ctx, s.Budget), s.DiskBytes)
		r.Close()
		if err != nil {
			return out, err
		}
		defer resourcebudget.CloseInto(&failure, old.Close)

	}
	changed := false
	patches, hasPatches, err := input.Field("patches")
	if err != nil {
		return out, err
	}
	var patched *boundedstore.PatchedText
	var content contract.ContentSource
	if n, ok, e := input.Field("content"); e != nil {
		return out, e
	} else if ok && n.Kind != 'n' {
		if n.Kind != '"' {
			return out, errors.New("正文必须为字符串")
		}
		if hasPatches {
			return out, errors.New("content 与 patches 互斥")
		}
		content = n
		changed = true
	} else if hasPatches {
		if !update {
			return out, errors.New("只有更新可使用 patches")
		}
		patched, err = boundedstore.PreparePatches(ctx, s.Scratch, resourcebudget.FromContext(ctx, s.Budget), s.DiskBytes, s.Store.RetainedContent(id, out.ExpectedRevision), patches)
		if err != nil {
			return out, err
		}
		defer resourcebudget.CloseInto(&failure, patched.Close)
		content, changed, out.Submitted = patched, true, patched.Ranges
	} else if update {
		content = s.Store.RetainedContent(id, out.ExpectedRevision)
	} else {
		return out, errors.New("缺少正文")
	}
	fields := map[string]streamjson.Node{}
	for _, key := range []string{"contexts", "explicit_relations", "source"} {
		if v, ok, e := input.Field(key); e != nil {
			return out, e
		} else if ok && v.Kind != 'n' {
			fields[key] = v
			changed = true
		} else if old != nil {
			if v, ok, e := old.Root().Field(key); e != nil {
				return out, e
			} else if ok {
				fields[key] = v
			}
		}
	}
	if update && !changed {
		return out, errors.New("更新内容不能为空")
	}
	var links *boundedstore.ExplicitLinkStream
	defer func() { resourcebudget.CloseInto(&failure, links.Close) }()
	if patched != nil {
		replacementList, replaced, e := input.Field("explicit_relations")
		if e != nil {
			return out, e
		}
		if (!replaced || replacementList.Kind == 'n') && fields["explicit_relations"].Count > 0 {
			rewritten, records, e := patched.RewriteRelations(ctx, s.Scratch, resourcebudget.FromContext(ctx, s.Budget), id, old.Root().Raw())
			if e != nil {
				return out, e
			}
			defer resourcebudget.CloseInto(&failure, rewritten.Close)
			links = records

			relations, _, e := rewritten.Root().Field("explicit_relations")
			if e != nil {
				return out, e
			}
			fields["explicit_relations"] = relations
		}
	}
	if links == nil && fields["explicit_relations"].Count > 0 {
		links, err = boundedstore.NewExplicitLinkStream(ctx, s.Scratch, resourcebudget.FromContext(ctx, s.Budget))
		if err != nil {
			return out, err
		}
	}
	details, err := s.details(ctx, fields, id, content, !update, links)
	if err != nil {
		return out, err
	}
	defer resourcebudget.CloseInto(&failure, details.Close)
	key, err := boundedstore.OperationKey(op)
	if err != nil {
		return out, err
	}
	out.Payload, err = s.Store.StageForAsset(ctx, key, id, stagedSourceEpoch, content, streamjson.RawSource{Node: details.Root()})
	if err != nil {
		return out, err
	}
	if err := s.Store.StageLinksStream(ctx, out.Payload, links); err != nil {
		return out, err
	}
	return out, nil
}

type organizationWorkerKey struct{}

func WithOrganizationWorker(ctx context.Context) context.Context {
	return context.WithValue(ctx, organizationWorkerKey{}, true)
}
func isOrganizationWorker(ctx context.Context) bool {
	ok, _ := ctx.Value(organizationWorkerKey{}).(bool)
	return ok
}
