package organization

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"io"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/semantics"
)

var errExecutorResult = errors.New("organization execution could not complete")

type Runtime struct {
	Kernel   *core.StreamingAssets
	Executor contract.OrganizationExecutor
}

// Start runs one local executor per serving process. Store-level admission
// coordinates the slot with external semantic workers of the same directory.
func (r *Runtime) Start(parent context.Context) (func(), error) {
	if r.Executor == nil {
		return func() {}, nil
	}
	if r.Kernel == nil || r.Kernel.Embedder == nil {
		return nil, errors.New("组织执行器缺少内核")
	}
	if e := r.Executor.Policy().Validate(); e != nil {
		return nil, e
	}
	if e := r.Executor.Validate(parent); e != nil {
		return nil, e
	}
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			err := r.runOne(ctx)
			if err != nil && ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
		}
	}()
	return func() { cancel(); wg.Wait() }, nil
}
func (r *Runtime) runOne(ctx context.Context) error {
	if e := r.Executor.Capacity(ctx); e != nil {
		return e
	}
	if _, e := r.Kernel.Store.InitializeGeneration(ctx, r.Kernel.Embedder.Space().ID); e != nil {
		return e
	}
	var nonce [16]byte
	if _, e := rand.Read(nonce[:]); e != nil {
		return e
	}
	claim, e := r.Kernel.OrganizationJobs(ctx, contract.OrganizationJobRequest{Action: "claim", RequestID: hex.EncodeToString(nonce[:]), LeaseSeconds: 60, Background: true})
	if e != nil {
		return e
	}
	if claim.Claim == nil {
		_, e = r.Kernel.OrganizationJobs(ctx, contract.OrganizationJobRequest{Action: "wait", WaitSeconds: 5, Background: true})
		return e
	}
	l := *claim.Claim
	access, e := r.Kernel.Store.BeginAccess(ctx, "", contract.MaintainPermission)
	if e != nil {
		return e
	}
	defer func() {
		end, stop := context.WithTimeout(context.WithoutCancel(access), 3*time.Second)
		defer stop()
		_, _ = r.Kernel.Store.ChangeOrganizationLease(end, l.AssetID, l.Lease, 60, true)
	}()
	workCtx, cancel := context.WithTimeout(core.WithOrganizationWorker(access), r.Executor.Policy().Timeout())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTicker(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-workCtx.Done():
				return
			case <-timer.C:
				if _, err := r.Kernel.Store.ChangeOrganizationLease(workCtx, l.AssetID, l.Lease, 60, false); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-done }()
	result := r.execute(workCtx, l)
	if ctx.Err() == nil && (errors.Is(result, errExecutorResult) || errors.Is(result, boundedstore.ErrOrganizationBudget)) {
		return r.Kernel.Store.BlockOrganization(access, l, errors.Is(result, boundedstore.ErrOrganizationBudget))
	}
	return result
}

type executionMaterial struct {
	file   *resourcebudget.File
	length int64
}

func (m executionMaterial) Open(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return io.NopCloser(io.NewSectionReader(m.file, 0, m.length)), nil
}

func (r *Runtime) execute(ctx context.Context, l contract.OrganizationLease) (failure error) {
	policy := r.Executor.Policy()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	page, inputID, pin, e := r.Kernel.RetainSemanticInput(ctx, l)
	if e != nil {
		return e
	}
	var f *resourcebudget.File
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(5 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if _, e := r.Kernel.VerifyDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "renew", LeaseID: inputID}); e != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() {
		cancel()
		<-stopped
		failure = errors.Join(failure, rpcstream.CloseInput(func() error {
			if e := f.Close(); e != nil {
				return e
			}
			_ = pin.Close()
			clean, end := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer end()
			_, _ = r.Kernel.VerifyDeliveryLease(clean, contract.DeliveryLeaseRequest{Action: "release", LeaseID: inputID})
			return nil
		}))
	}()
	// OS-backed ephemeral material remains bounded by the per-job disk and token budgets.
	f, e = resourcebudget.TempFile(ctx, r.Kernel.Scratch, "semantic-source-", r.Kernel.DiskBytes)
	if e != nil {
		return e
	}
	n, e := f.WriteString(`{"pages":[`)
	if e != nil {
		return e
	}
	length := int64(n)
	workID := page.ID
	offset := 0
	for {
		if workID != page.ID {
			return boundedstore.ErrOrganizationLease
		}
		raw, e := json.Marshal(page)
		if e != nil {
			return e
		}
		if length+int64(len(raw))+3 > policy.MaxTokens {
			return boundedstore.ErrOrganizationBudget
		}
		if offset > 0 {
			if _, e = f.WriteString(","); e != nil {
				return e
			}
			length++
		}
		n, e = f.Write(raw)
		if e != nil {
			return e
		}
		length += int64(n)
		if page.TargetComplete {
			break
		}
		if page.NextPassageOffset == nil || *page.NextPassageOffset <= offset {
			return errors.New("组织工作无法连续接续")
		}
		offset = *page.NextPassageOffset
		page, e = r.Kernel.LeasedWorkPage(ctx, l, offset)
		if e != nil {
			return e
		}
	}
	if _, e = f.WriteString("]}"); e != nil {
		return e
	}
	length += 2
	page = semantics.Work{}
	task := contract.OrganizationTask{AssetID: l.AssetID, Revision: l.Revision, Generation: l.Generation, Work: executionMaterial{f, length}}
	var feedback []byte
	for attempt := 0; attempt < min(2, policy.MaxSubmissions); attempt++ {
		if _, e := r.Kernel.VerifyDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "reverify", LeaseID: inputID}); e != nil {
			return e
		}
		reserved, e := r.Kernel.Store.ReserveOrganizationCall(ctx, l, policy)
		if e != nil {
			return e
		}
		request := task
		request.Correction = string(feedback)
		request.TokenBudget = reserved.Limit
		request.MaxTokens = reserved.Limit - length - int64(len(request.Correction))
		if request.MaxTokens < 1 {
			if e := r.Kernel.Store.CancelUndispatchedOrganizationCall(context.WithoutCancel(ctx), l, reserved); e != nil {
				return e
			}
			return boundedstore.ErrOrganizationBudget
		}
		accepted := false
		feedback = nil
		usage, execErr := r.Executor.Execute(ctx, request, func(call context.Context, raw []byte) (bool, []byte, error) {
			desc := r.Executor.Descriptor()
			_, e := r.Kernel.SubmitExecutorResult(call, l, workID, semantics.Capability{ID: desc.ID, Version: desc.Version, Execution: desc.Kind}, raw)
			if e != nil {
				if call.Err() != nil || errors.Is(e, boundedstore.ErrOrganizationLease) || errors.Is(e, boundedstore.ErrSnapshotInterrupted) || errors.Is(e, boundedstore.ErrNotFound) {
					return false, nil, e
				}
				var ve *semantics.ValidationError
				if errors.As(e, &ve) {
					feedback, _ = json.Marshal(ve)
				} else {
					feedback = []byte("提交被拒绝，请核对原文定位、结构和工作版本")
				}
				return false, feedback, nil
			}
			accepted = true
			return true, []byte(`{"accepted":true}`), nil
		}, func(u contract.OrganizationUsage) error {
			if u.TotalTokens < 0 || u.TotalTokens > reserved.Limit {
				return boundedstore.ErrOrganizationBudget
			}
			return ctx.Err()
		})
		if execErr != nil && usage.ModelRequests == 0 && usage.TotalTokens == 0 && !usage.UsageIncomplete {
			if e := r.Kernel.Store.CancelUndispatchedOrganizationCall(context.WithoutCancel(ctx), l, reserved); e != nil {
				return e
			}
			return execErr
		}
		used := usage.TotalTokens
		if usage.UsageIncomplete || used <= 0 {
			used = reserved.Limit
		}
		if e := r.Kernel.Store.SettleOrganizationCall(context.WithoutCancel(ctx), l, reserved, used); e != nil {
			return e
		}
		if accepted {
			return nil
		}
		if execErr != nil {
			if errors.Is(execErr, context.Canceled) || errors.Is(execErr, boundedstore.ErrOrganizationLease) || errors.Is(execErr, boundedstore.ErrSnapshotInterrupted) {
				return execErr
			}
			return errors.Join(errExecutorResult, execErr)
		}
		if len(feedback) == 0 {
			break
		}
	}
	return errExecutorResult
}
