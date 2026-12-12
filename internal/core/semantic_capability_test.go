package core

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func TestSemanticSubmissionBindingRejectsEveryUntrustedIdentity(t *testing.T) {
	identity := semantics.Capability{ID: "declared-semantic", Version: "v1", Execution: "in-process"}
	work := semantics.Work{
		ID: "work-current", Asset: domain.Information{ID: "asset-current", Revision: 3},
		Candidates: []semantics.Candidate{{ID: "candidate-current", Revision: 7}},
	}
	valid := semantics.Submission{
		Schema: semantics.SubmissionSchema, WorkID: work.ID, AssetID: work.Asset.ID,
		Revision: work.Asset.Revision, Capability: identity, Status: semantics.SubmissionComplete,
		Analysis: semantics.Analysis{Summary: "looks valid"},
	}
	mutations := map[string]func(*semantics.Submission){
		"schema":     func(value *semantics.Submission) { value.Schema = "forged" },
		"work":       func(value *semantics.Submission) { value.WorkID = "work-other" },
		"asset":      func(value *semantics.Submission) { value.AssetID = "asset-other" },
		"revision":   func(value *semantics.Submission) { value.Revision++ },
		"status":     func(value *semantics.Submission) { value.Status = semantics.SubmissionUncertain },
		"capability": func(value *semantics.Submission) { value.Capability.Version = "forged" },
		"non-candidate": func(value *semantics.Submission) {
			value.Analysis.Relations = []semantics.Relation{{Type: "supports", TargetID: "asset-other", Confidence: 1, Evidence: "looks valid"}}
		},
		"wrong-candidate": func(value *semantics.Submission) {
			value.Analysis.Relations = []semantics.Relation{{Type: "supports", TargetID: "candidate-current", TargetRevision: 8, Confidence: 1, Evidence: "looks valid"}}
		},
		"missing-evidence": func(value *semantics.Submission) {
			value.Analysis.Relations = []semantics.Relation{{Type: "supports", TargetID: "candidate-current", Confidence: 1}}
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			actual := valid
			mutate(&actual)
			if err := validateSemanticSubmissionBinding(work, identity, actual); err == nil {
				t.Fatal("unbound semantic submission was accepted")
			}
		})
	}
}

func TestSemanticSubmissionBindingUsesPublishedCapability(t *testing.T) {
	work := semantics.Work{ID: "work-current", Asset: domain.Information{ID: "asset-current", Revision: 1}, Candidates: []semantics.Candidate{{ID: "candidate-current", Revision: 2}}}
	identity := semantics.Capability{ID: "local-test", Version: "1"}
	submission := semantics.Submission{Schema: semantics.SubmissionSchema, WorkID: work.ID, AssetID: work.Asset.ID, Revision: work.Asset.Revision, Capability: identity, Status: semantics.SubmissionComplete, Analysis: semantics.Analysis{Summary: "test evidence"}}
	if err := validateSemanticSubmissionBinding(work, identity, submission); err != nil {
		t.Fatal(err)
	}
}
func openAuthenticatedStreaming(t *testing.T) (context.Context, *StreamingAssets, *boundedstore.Store) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	store, err := boundedstore.Open(ctx, filepath.Join(root, "test.sqlite"), boundedstore.Options{Budget: budget})
	if err != nil {
		t.Fatal(err)
	}
	embedder := embedding.HashForTesting{Dimensions: 512}
	if _, err := store.InitializeGeneration(ctx, embedder.Space().ID); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.PublishAccess(ctx, boundedstore.AccessHeader{System: "test-system", Revision: 1}, 0); err != nil {
		store.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return ctx, &StreamingAssets{
		Store: store, Budget: budget, Scratch: root, DiskBytes: 128 * resourcebudget.MiB, Embedder: embedder,
	}, store
}

func TestTargetedOrganizationWaitUsesGlobalHolderExpiry(t *testing.T) {
	ctx, assets, store := openAuthenticatedStreaming(t)
	create := func(body string) string {
		t.Helper()
		m, err := assets.Create(ctx, contract.CreateInput{Content: body})
		if err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	holder, target := create("occupied asset"), create("available asset")
	auth, err := store.BeginAccess(ctx, "", contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.ClaimOrganizationAfter(auth, holder, "holder", 1, "", true)
	if err != nil || lease == nil {
		t.Fatalf("missing background lease: %v, %v", lease, err)
	}
	if available, err := store.WaitOrganizationSlot(auth, target, 0, true); err != nil || available {
		t.Fatalf("target while slot is occupied: %v, %v", available, err)
	}
	if available, err := store.WaitOrganizationSlot(auth, target, 0, false); err != nil || !available {
		t.Fatalf("foreground target: %v, %v", available, err)
	}
	waitCtx, cancel := context.WithDeadline(auth, lease.ExpiresAt.Add(2*time.Second))
	defer cancel()
	if available, err := store.WaitOrganizationSlot(waitCtx, target, 8, true); err != nil || !available {
		t.Fatalf("target after holder expired: %v, %v", available, err)
	}
}

func TestVectorWorkerLeaseDeadlineNotifications(t *testing.T) {
	ctx, assets, store := openAuthenticatedStreaming(t)
	created, err := assets.Create(ctx, contract.CreateInput{Content: "sample"})
	if err != nil {
		t.Fatal(err)
	}
	auth, err := store.BeginAccess(ctx, "", contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.ClaimOrganization(auth, created.ID, "deadline", 60)
	if err != nil || lease == nil {
		t.Fatalf("claim: %v, %v", lease, err)
	}
	expectSignal := func(want bool) {
		t.Helper()
		got := false
		select {
		case <-store.BaseVectorWake():
			got = true
		default:
		}
		if got != want {
			t.Fatalf("vector work notification = %v, want %v", got, want)
		}
	}
	expectSignal(true) // init and publication coalesced
	if _, err = store.ChangeOrganizationLease(auth, lease.AssetID, lease.Lease, 300, false); err != nil {
		t.Fatal(err)
	}
	expectSignal(false) // the worker already has an earlier timer
	if _, err = store.ChangeOrganizationLease(auth, lease.AssetID, lease.Lease, 10, false); err != nil {
		t.Fatal(err)
	}
	expectSignal(true)
	if _, err = store.ChangeOrganizationLease(auth, lease.AssetID, "wrong", 0, true); err == nil {
		t.Fatal("release accepted the wrong lease")
	}
	expectSignal(false)
	if _, err = store.ChangeOrganizationLease(auth, lease.AssetID, lease.Lease, 0, true); err != nil {
		t.Fatal(err)
	}
	expectSignal(true)
}

func withOp(t *testing.T, ctx context.Context, store *boundedstore.Store, id string) context.Context {
	t.Helper()
	gen, err := store.OperationGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return contract.WithOperation(ctx, contract.OperationIdentity{
		ID: id, System: "test-system", Principal: contract.LocalPrincipal, Generation: gen,
	})
}

func TestRejectedSemanticSubmissionCannotWriteDerivedOrganization(t *testing.T) {
	ctx, service, store := openAuthenticatedStreaming(t)
	target, err := service.Create(withOp(t, ctx, store, "op-target"), CreateInput{Content: "trusted target"})
	if err != nil {
		t.Fatal(err)
	}
	source, err := service.Create(withOp(t, ctx, store, "op-source"), CreateInput{
		Content:   "trusted source",
		Relations: []domain.ExplicitRelation{{Type: "related_to", TargetID: target.ID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	works, err := service.SemanticWorkFor(ctx, []string{source.ID})
	if err != nil || len(works) != 1 {
		t.Fatalf("expected pending semantic work, got %#v err=%v", works, err)
	}
	work := works[0]
	forged := semantics.Submission{
		Schema: semantics.SubmissionSchema, WorkID: work.ID, AssetID: work.Asset.ID,
		Revision:   work.Asset.Revision,
		Capability: semantics.Capability{ID: "adversarial", Version: "v1", Execution: "external"},
		Status:     semantics.SubmissionComplete,
		Analysis: semantics.Analysis{
			Summary: "looks valid",
			Relations: []semantics.Relation{{
				Type: "supports", TargetID: "forged-target", Confidence: 1, Evidence: "looks valid",
			}},
		},
	}
	if _, err := service.SubmitSemantic(ctx, forged); err == nil {
		t.Fatal("forged non-candidate target relation was accepted")
	}
	orgState, err := service.Organization(source.ID)
	if err != nil || orgState.Status != "local_vector_ready" {
		t.Fatalf("rejected semantic submission altered pending organization state: %#v err=%v", orgState, err)
	}
	authoritative, err := service.Read(ctx, source.ID)
	if err != nil || authoritative.Content != "trusted source" || len(authoritative.Relations) != 1 || authoritative.Relations[0].TargetID != target.ID {
		t.Fatalf("semantic submission changed authoritative asset: %#v %v", authoritative, err)
	}
	if _, err := service.Read(ctx, "forged-target"); err == nil {
		t.Fatal("semantic submission created an authoritative target")
	}
}
