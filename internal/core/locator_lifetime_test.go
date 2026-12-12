package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/embedding"
)

type retainedWindowModel struct {
	embedding.HashForTesting
	entered, cancelled, release chan struct{}
	once                        sync.Once
}

func (m *retainedWindowModel) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	m.once.Do(func() { close(m.entered); <-ctx.Done(); close(m.cancelled); <-m.release })
	return nil, ctx.Err()
}
func TestPurgeWaitsForLocatorStillHoldingSource(t *testing.T) {
	ctx, s, db := openAuthenticatedStreaming(t)
	s.BindRelatedCleanup()
	model := &retainedWindowModel{HashForTesting: embedding.HashForTesting{Dimensions: 512}, entered: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{})}
	s.Embedder = model
	var once sync.Once
	release := func() { once.Do(func() { close(model.release) }) }
	defer release()
	m, e := s.Create(ctx, contract.CreateInput{Content: strings.Repeat("这是一条需要严格核对的合成检索资料。", 32)})
	if e != nil {
		t.Fatal(e)
	}
	other, e := s.Create(ctx, contract.CreateInput{Content: "unrelated"})
	if e != nil {
		t.Fatal(e)
	}
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, e := s.SearchEvidencePage(call, contract.EvidenceSearchInput{SourceID: m.ID, Query: "which arrangement kept goods chilled?"})
		finished <- e
	}()
	select {
	case <-model.entered:
	case <-call.Done():
		t.Fatal("source not acquired", call.Err())
	}
	access, e := db.BeginAccess(ctx, "", contract.MaintainPermission)
	if e != nil {
		t.Fatal(e)
	}
	second, e := db.Purge(access, contract.PurgeRequest{Action: "execute", Scope: "asset", Targets: []contract.PurgeTarget{{ID: other.ID, ExpectedRevision: 1}}})
	if e != nil {
		t.Fatal(e)
	}
	receipt, e := db.Purge(access, contract.PurgeRequest{Action: "execute", Scope: "asset", Targets: []contract.PurgeTarget{{ID: m.ID, ExpectedRevision: 1}}})
	if e != nil {
		t.Fatal(e)
	}
	if receipt.State != "cleaning" {
		t.Fatal("purge completed while model held source")
	}
	drained := make(chan error, 1)
	go func() { drained <- db.DrainMaintenance(ctx) }()
	select {
	case <-model.cancelled:
	case <-call.Done():
		t.Fatal("inflight source was not cancelled", call.Err())
	}
	if e = db.DrainMaintenance(call); e != nil {
		t.Fatal(e)
	}
	independent, e := db.Purge(ctx, contract.PurgeRequest{Action: "status", OperationID: second.OperationID})
	if e != nil || independent.State != "completed" {
		t.Fatal("unrelated purge blocked", independent, e)
	}
	state, e := db.Purge(context.Background(), contract.PurgeRequest{Action: "status", OperationID: receipt.OperationID})
	if e != nil || state.State != "cleaning" {
		t.Fatal("held input released too early", state, e)
	}
	release()
	if e = <-finished; e == nil {
		t.Fatal("late source result delivered")
	}
	select {
	case e = <-drained:
		if e != nil && !errors.Is(e, context.Canceled) {
			t.Fatal(e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("maintenance did not drain")
	}
	if e = db.DrainMaintenance(call); e != nil {
		t.Fatal(e)
	}
	state, e = db.Purge(context.Background(), contract.PurgeRequest{Action: "status", OperationID: receipt.OperationID})
	if e != nil || state.State != "completed" {
		t.Fatal(state, e)
	}
	s.locators.mu.Lock()
	defer s.locators.mu.Unlock()
	if s.locators.active != nil || s.locators.ready != nil || s.locators.spare != nil {
		t.Fatal("old locator outlived completed purge")
	}
}

func TestLocatorEvictsHeldVectorsAfterSourceRemoval(t *testing.T) {
	ctx, s, db := openAuthenticatedStreaming(t)
	s.BindRelatedCleanup()
	s.Embedder = embedding.HashForTesting{Dimensions: 512}
	a, e := s.Create(ctx, contract.CreateInput{Content: strings.Repeat("one short note\n", 80)})
	if e != nil {
		t.Fatal(e)
	}
	b, e := s.Create(ctx, contract.CreateInput{Content: strings.Repeat("two other notes\n", 80)})
	if e != nil {
		t.Fatal(e)
	}
	for _, id := range []string{a.ID, b.ID} {
		if _, e = s.SearchEvidencePage(ctx, contract.EvidenceSearchInput{SourceID: id, Query: "short note"}); e != nil {
			t.Fatal(e)
		}
	}
	s.locators.mu.Lock()
	ok := s.locators.spare != nil && s.locators.spare.key.id == a.ID && len(s.locators.spare.spans) == 0 && s.locators.spare.release == nil
	s.locators.mu.Unlock()
	if !ok {
		t.Fatal("previous source retained geometry or duplicated reservation")
	}
	r, e := s.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "asset", Targets: []contract.PurgeTarget{{ID: a.ID, ExpectedRevision: 1}}})
	if e != nil {
		t.Fatal(e)
	}
	if e = db.DrainMaintenance(ctx); e != nil {
		t.Fatal(e)
	}
	st, e := s.Purge(ctx, contract.PurgeRequest{Action: "status", OperationID: r.OperationID})
	if e != nil || st.State != "completed" {
		t.Fatal(st, e)
	}
	s.locators.mu.Lock()
	defer s.locators.mu.Unlock()
	if s.locators.spare != nil {
		t.Fatal("erased source still retained")
	}
}
