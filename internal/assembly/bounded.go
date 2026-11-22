package assembly

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/composition"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

func compatibilityCheckError(v CompatibilityVerdict) error {
	switch v.Action {
	case ActionFresh, ActionDirectOpen:
		return nil
	case ActionUpgradeRequired:
		return &CompatibilityError{Err: ErrUpgradeRequired, Verdict: v}
	default:
		if v.Inspection.HasControl && v.Inspection.ControlState.Access != nil && v.Inspection.ControlState.Access.Handoff != nil && v.Inspection.ControlState.Access.Handoff.Phase == "retired" {
			return informationcontrol.ErrInactive
		}
		return &CompatibilityError{Err: ErrIncompatibleStore, Verdict: v}
	}
}

func openBoundedWith(request Request, manifest composition.Manifest, resource resources) (*Runtime, error) {
	return openBoundedInternal(request, manifest, resource, nil, "", false)
}

// OpenForVerification opens a staged target store during UpgradePhaseVerifying
// while borrowing the caller's assets/.ownward.lock and keeping
// assets/manifest.json isolated as upgrading-v1 (zero exposure to ordinary openers).
func OpenForVerification(request Request, lease io.Closer, targetStoreID string) (*Runtime, error) {
	manifest, err := currentManifest()
	if err != nil {
		return nil, err
	}
	return openBoundedInternal(request, manifest, productionResources, lease, targetStoreID, true)
}

func openBoundedInternal(request Request, manifest composition.Manifest, resource resources, lease io.Closer, verifyTargetID string, pauseMaintenance bool) (*Runtime, error) {
	request, e := validateRequest(request, resource)
	if e != nil {
		return nil, e
	}
	verification, e := verifyComposition(manifest, request.ProductSemantics)
	if e != nil {
		return nil, e
	}
	if e = validateDeclaredCapabilities(manifest, request); e != nil {
		return nil, e
	}
	targetContract, e := BuildDataContract(manifest, request.ProductSemantics)
	if e != nil {
		return nil, e
	}
	initial, e := authorityInitial(manifest)
	if e != nil {
		return nil, e
	}
	resourcebudget.LimitRuntime(20 * resourcebudget.MiB)
	budget, e := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if e != nil {
		return nil, e
	}
	options := boundedstore.Options{
		Budget:                budget,
		AllowFormatUpgrade:    false,
		PauseMaintenance:      verifyTargetID != "" || pauseMaintenance,
		DeferForgetCompletion: verifyTargetID != "" || request.AllowProbingOpen || pauseMaintenance,
		DeferProbingMutations: request.AllowProbingOpen,
	}
	var vector contract.VectorCapability
	if request.ProductSemantics == Collaborative {
		vector, e = resource.openVector(request.VectorBundleDir, manifest)
		if e != nil {
			return nil, e
		}
		if vector == nil {
			return nil, errors.New("缺少已声明的向量能力")
		}
	} else if request.OrganizedVector != nil {
		vector = request.OrganizedVector
	}
	owned := false
	defer func() {
		if !owned && request.ProductSemantics == Collaborative && vector != nil {
			vector.Close()
		}
	}()
	if request.RestoreBackup != "" {
		native, e := boundedstore.IsDeploymentArchive(request.RestoreBackup)
		if e != nil {
			return nil, e
		}
		if !native {
			return nil, errors.New("不支持的备份格式")
		}
		if _, e = boundedstore.RestoreArchive(context.Background(), request.RestoreBackup, request.DataDir, options); e != nil {
			return nil, e
		}
	}

	// Layer 1: Read-only pre-admission check BEFORE touching request.DataDir RW!
	if verifyTargetID == "" {
		ins, iErr := boundedstore.InspectDeployment(context.Background(), request.DataDir, boundedstore.InspectOptions{LockHeld: lease != nil})
		if iErr != nil {
			if !errors.Is(iErr, boundedstore.ErrNeedsExclusiveRecovery) {
				return nil, iErr
			}
			// Exclusive WAL recovery will happen under assets/.ownward.lock only if
			// format & contract remain compatible (AllowFormatUpgrade stays false).
		} else {
			verdict := AssessCompatibilityForOpen(ins, targetContract, request.AllowProbingOpen)
			if err := compatibilityCheckError(verdict); err != nil {
				return nil, err
			}
		}
	}

	policy := boundedstore.ControlOpenPolicy{AcceptCompatible: true, DataContract: &targetContract}
	initialize := func(ctx context.Context, s *boundedstore.Store, _ string) error {
		if _, e := s.OpenControlAuthority(ctx, initial, policy); e != nil {
			return e
		}
		if vector != nil {
			return s.InitializeDeploymentSpace(ctx, vector.Space().ID)
		}
		return nil
	}
	space := ""
	if vector != nil {
		space = vector.Space().ID
	}
	depOpts := boundedstore.DeploymentOptions{
		Options:                options,
		VectorSpace:            space,
		Initialize:             initialize,
		Lease:                  lease,
		AllowVerifyingTargetID: verifyTargetID,
	}
	if verifyTargetID == "" {
		// Layer 2: Lock-held secondary read-only admission inside OpenDeployment BEFORE boundedstore.Open!
		depOpts.Assess = func(ins boundedstore.DeploymentInspection) error {
			return compatibilityCheckError(AssessCompatibilityForOpen(ins, targetContract, request.AllowProbingOpen))
		}
	}
	store, e := boundedstore.OpenDeployment(context.Background(), request.DataDir, depOpts)
	if e != nil {
		return nil, e
	}
	defer func() {
		if !owned {
			store.Close()
		}
	}()
	a, e := store.OpenControlAuthority(context.Background(), initial, policy)
	if e != nil {
		return nil, e
	}
	state := a.ReadControl()
	if state.ReadError != nil {
		return nil, state.ReadError
	}
	if state.Access != nil && state.Access.Handoff != nil && state.Access.Handoff.Phase == "retired" {
		return nil, informationcontrol.ErrInactive
	}
	scratch := filepath.Join(request.DataDir, "scratch")
	if e = os.MkdirAll(scratch, 0700); e != nil {
		return nil, e
	}
	if e = resourcebudget.RecoverScratch(scratch); e != nil {
		return nil, e
	}
	kernel := &core.StreamingAssets{
		Store:            store,
		Budget:           budget,
		Scratch:          scratch,
		DiskBytes:        256 * resourcebudget.MiB,
		Embedder:         vector,
		KernelGeneration: initial.ActiveKernelGeneration,
	}
	c := informationcontrol.New(a)
	var product *informationcontrol.Product
	if verifyTargetID != "" || request.AllowProbingOpen || pauseMaintenance {
		product = informationcontrol.NewProductPaused(kernel, c)
		if request.AllowProbingOpen {
			store.SetOnAdmitted(product.ResumeCleanup)
		}
	} else {
		product = informationcontrol.NewProduct(kernel, c)
	}
	var ownedVector contract.VectorCapability
	if request.ProductSemantics == Collaborative {
		ownedVector = vector
	}
	r := &Runtime{
		streaming:    kernel,
		product:      product,
		userControl:  c,
		verification: verification,
		dataContract: targetContract,
		semantics:    request.ProductSemantics,
		vector:       ownedVector,
	}
	r.backup = func(path string) error { return store.ExportArchive(context.Background(), path) }
	owned = true
	return r, nil
}

func (r *Runtime) Streaming() *core.StreamingAssets { return r.streaming }
func (r *Runtime) UnderlyingKernel() contract.ProductCapability {
	if r == nil {
		return nil
	}
	return r.streaming
}
