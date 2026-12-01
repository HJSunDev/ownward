package assembly

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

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
		if v.Inspection.LegacyRetired || (v.Inspection.HasControl && v.Inspection.ControlState.Access != nil && v.Inspection.ControlState.Access.Handoff != nil && v.Inspection.ControlState.Access.Handoff.Phase == "retired") {
			return informationcontrol.ErrInactive
		}
		return &CompatibilityError{Err: ErrIncompatibleStore, Verdict: v}
	}
}

func openBoundedWith(request Request, manifest composition.Manifest, resource resources) (*Runtime, error) {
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
	budget, e := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)
	if e != nil {
		return nil, e
	}
	options := boundedstore.Options{
		Budget:             budget,
		AllowFormatUpgrade: false,
	}
	if request.AllowDerivedRebuild {
		options.PauseMaintenance = true
	}
	checkVerdict := func(verdict CompatibilityVerdict) error {
		if request.AllowDerivedRebuild && verdict.Action == ActionUpgradeRequired && !verdict.ChangesFormat {
			return nil
		}
		return compatibilityCheckError(verdict)
	}

	var vector contract.VectorCapability
	owned := false
	defer func() {
		if !owned && request.ProductSemantics == Collaborative && vector != nil {
			vector.Close()
		}
	}()

	useDefaultProd := isDefaultProductionVector(resource)
	openVec := func(root string, m composition.Manifest) (contract.VectorCapability, error) {
		if useDefaultProd {
			return openProductionVectorWithWarm(root, m, request.WarmVector)
		}
		return resource.openVector(root, m)
	}

	parallelVec := false
	space := ""
	var ins boundedstore.DeploymentInspection
	var iErr error
	var vecWg sync.WaitGroup
	var vecErr error
	if request.ProductSemantics == Collaborative && (useDefaultProd || resource.parallelVecOverride) && request.RestoreBackup == "" {
		inspectedVec, pErr := inspectProductionVector(request.VectorBundleDir, manifest)
		if pErr != nil {
			return nil, pErr
		}
		parallelVec = true
		space = inspectedVec.Manifest.Space.ID
		vecWg.Add(1)
		go func() {
			defer vecWg.Done()
			vector, vecErr = openVec(request.VectorBundleDir, manifest)
			if vecErr == nil && vector == nil {
				vecErr = errors.New("缺少已声明的向量能力")
			}
		}()
		ins, iErr = boundedstore.InspectDeployment(context.Background(), request.DataDir)
		var compatErr error
		if iErr != nil {
			if !errors.Is(iErr, boundedstore.ErrNeedsExclusiveRecovery) {
				compatErr = iErr
			}
		} else if !ins.HasUnfinishedInit && !(ins.HasMigrationJournal && ins.StoreID != "") {
			compatErr = checkVerdict(AssessCompatibility(ins, targetContract))
		}
		vecWg.Wait()
		if vecErr != nil {
			return nil, vecErr
		}
		if compatErr != nil {
			return nil, compatErr
		}
	} else {
		if request.ProductSemantics == Collaborative {
			vector, e = openVec(request.VectorBundleDir, manifest)
			if e != nil {
				return nil, e
			}
			if vector == nil {
				return nil, errors.New("缺少已声明的向量能力")
			}
		} else if request.OrganizedVector != nil {
			vector = request.OrganizedVector
		}
		if vector != nil {
			space = vector.Space().ID
		}
	}
	if request.RestoreBackup != "" {
		native, e := boundedstore.IsDeploymentArchive(request.RestoreBackup)
		if e != nil {
			return nil, e
		}
		if !native {
			return nil, errors.New("不支持的备份格式")
		}
		if _, e = boundedstore.RestoreArchiveWithOptions(context.Background(), request.RestoreBackup, request.DataDir, boundedstore.RestoreOptions{
			Options:             options,
			NewSystemID:         request.RestoreNewSystemID,
			DropDrafts:          request.RestoreDropDrafts,
			DraftExportManifest: request.RestoreDraftExport,
			DataContract:        &targetContract,
			InitialControl:      &initial,
		}); e != nil {
			return nil, e
		}
	}

	if !parallelVec {
		// Layer 1: Read-only pre-admission check BEFORE touching request.DataDir RW!
		// Note: If .init.json exists without storage.json, OpenDeployment cleans it under exclusive .ownward.lock!
		ins, iErr = boundedstore.InspectDeployment(context.Background(), request.DataDir)
		if iErr != nil {
			if !errors.Is(iErr, boundedstore.ErrNeedsExclusiveRecovery) {
				return nil, iErr
			}
		} else if !ins.HasUnfinishedInit && !(ins.HasMigrationJournal && ins.StoreID != "") {
			verdict := AssessCompatibility(ins, targetContract)
			if err := checkVerdict(verdict); err != nil {
				return nil, err
			}
		}
	}

	policy := boundedstore.ControlOpenPolicy{AcceptCompatible: true, DataContract: &targetContract}
	initialize := func(ctx context.Context, s *boundedstore.Store, _ string) error {
		if _, e := s.OpenControlAuthority(ctx, initial, policy); e != nil {
			return e
		}
		if space != "" {
			return s.InitializeDeploymentSpace(ctx, space)
		}
		return nil
	}
	depOpts := boundedstore.DeploymentOptions{
		Options:      options,
		VectorSpace:  space,
		DataContract: &targetContract,
		Initialize:   initialize,
		Assess: func(ins boundedstore.DeploymentInspection) error {
			return checkVerdict(AssessCompatibility(ins, targetContract))
		},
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
	kernel.BindRelatedCleanup()
	c := informationcontrol.New(a)
	product := informationcontrol.NewProduct(kernel, c)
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
