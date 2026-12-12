package organization

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
	"path/filepath"
	"testing"
)

type fixtureExecutor struct{}

func (fixtureExecutor) Descriptor() contract.OrganizationExecutorDescriptor {
	return contract.OrganizationExecutorDescriptor{ID: "fixture", Version: "1", Kind: "test"}
}
func (fixtureExecutor) Policy() contract.OrganizationExecutionPolicy {
	return contract.OrganizationExecutionPolicy{TimeoutSeconds: 30, MaxAttempts: 2, MaxSubmissions: 2, MaxTokens: 65536}
}
func (fixtureExecutor) Validate(context.Context) error { return nil }
func (fixtureExecutor) Capacity(context.Context) error { return nil }
func (fixtureExecutor) Execute(ctx context.Context, t contract.OrganizationTask, submit contract.OrganizationSubmit, progress func(contract.OrganizationUsage) error) (contract.OrganizationUsage, error) {
	var pages struct {
		Pages []semantics.Work `json:"pages"`
	}
	src, e := t.Work.Open(ctx)
	if e != nil {
		return contract.OrganizationUsage{}, e
	}
	defer src.Close()
	if e := json.NewDecoder(src).Decode(&pages); e != nil {
		return contract.OrganizationUsage{}, e
	}
	usage := contract.OrganizationUsage{TotalTokens: 123}
	if e := progress(usage); e != nil {
		return usage, e
	}
	result := []byte(`{"status":"complete","analysis":{"summary":"fixture material","organization":{"schema":"ownward.organization/v2","units":[],"links":[],"inferred_contexts":[{"key":"project","value":"fixture","confidence":1,"evidence":"fixture material"}]}}}`)
	_, _, e = submit(ctx, result)
	return usage, e
}

func TestRuntimeOwnsBudgetInsideAssetStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.sqlite")
	b, e := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if e != nil {
		t.Fatal(e)
	}
	store, e := boundedstore.Open(ctx, path, boundedstore.Options{Budget: b})
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	cap := embedding.HashForTesting{Dimensions: 512}
	if e = store.PublishAccess(ctx, boundedstore.AccessHeader{System: "fixture", Revision: 1}, 0); e != nil {
		t.Fatal(e)
	}
	if _, e = store.InitializeGeneration(ctx, cap.Space().ID); e != nil {
		t.Fatal(e)
	}
	k := &core.StreamingAssets{Store: store, Embedder: cap, Budget: b, Scratch: dir, DiskBytes: 64 * resourcebudget.MiB}
	made, e := k.Create(ctx, contract.CreateInput{Content: "fixture material"})
	if e != nil {
		t.Fatal(e)
	}
	runtime := Runtime{Kernel: k, Executor: fixtureExecutor{}}
	if e = runtime.runOne(ctx); e != nil {
		t.Fatal(e)
	}
	state, e := k.Organization(made.ID)
	if e != nil || state.Status != "organized" {
		t.Fatal(state, e)
	}
	gen, _, e := store.Generation(ctx)
	if e != nil {
		t.Fatal(e)
	}
	v, e := store.CurrentOrganization(ctx, gen, made.ID)
	if e != nil {
		t.Fatal(e)
	}
	h, e := store.RecordHeader(ctx, v)
	if e != nil || len(h.Analysis.Contexts) != 1 || h.Analysis.Contexts[0].Value != "fixture" {
		t.Fatal("lost inferred context", h.Analysis.Contexts, e)
	}
	db, e := sql.Open("sqlite", path)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	var attempts, usage int
	if e = db.QueryRow("SELECT attempts,tokens_used FROM organization_execution WHERE asset=?", made.ID).Scan(&attempts, &usage); e != nil || attempts != 1 || usage != 123 {
		t.Fatal(attempts, usage, e)
	}
}
