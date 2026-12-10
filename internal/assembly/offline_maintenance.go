package assembly

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

// OfflineMaintenance services authority-only exports and physical changes to the
// derived layout. Compatible stores use the ordinary online-capable rebuild path.
func OfflineMaintenance(ctx context.Context, root, vectorRoot, operation, action, destination string) (bool, any, error) {
	ins, err := boundedstore.InspectDeployment(ctx, root)
	if err != nil && !errors.Is(err, boundedstore.ErrNeedsExclusiveRecovery) {
		return false, nil, err
	}
	if err == nil && (ins.Kind != boundedstore.DeploymentSQLite || (operation == "rebuild" && ins.DerivedShapeIssue == "")) {
		return false, nil, nil
	}
	manifest, err := currentManifest()
	if err != nil {
		return true, nil, err
	}
	if _, err = verifyComposition(manifest, Collaborative); err != nil {
		return true, nil, err
	}
	target, err := BuildDataContract(manifest, Collaborative)
	if err != nil {
		return true, nil, err
	}
	budget, err := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)
	if err != nil {
		return true, nil, err
	}
	var result any
	handled := true
	err = boundedstore.WithOfflineAuthority(ctx, root, target, budget, func(source *boundedstore.Store, locked boundedstore.DeploymentInspection) error {
		if operation == "backup" {
			if err := source.ExportArchive(ctx, destination); err != nil {
				return err
			}
			result = map[string]string{"backup": destination}
			return nil
		}
		if locked.DerivedShapeIssue == "" {
			handled = false
			return nil
		}
		var e error
		result, e = source.OfflineDerivedRebuild(ctx, action, target, func(candidate *boundedstore.Store) error {
			vector, e := openProductionVector(vectorRoot, manifest)
			if e != nil {
				return e
			}
			initial, e := authorityInitial(manifest)
			if e != nil {
				_ = vector.Close()
				return e
			}
			kernel := core.StreamingAssets{Store: candidate, Budget: budget, Scratch: filepath.Join(root, "scratch"), DiskBytes: 256 * resourcebudget.MiB, Embedder: vector, KernelGeneration: initial.ActiveKernelGeneration}
			_, e = kernel.Maintain(ctx, true)
			return errors.Join(e, vector.Close())
		})
		return e
	})
	return handled, result, err
}
