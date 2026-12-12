package boundedstore

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func mustOpKeyB1(t *testing.T, op contract.OperationIdentity) string {
	t.Helper()
	k, err := OperationKey(op)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func runeBoundsForSubstrB1(t *testing.T, body, sub string) (int64, int64) {
	t.Helper()
	idx := strings.Index(body, sub)
	if idx < 0 {
		t.Fatalf("substring %q not found in %q", sub, body)
	}
	start := int64(utf8.RuneCountInString(body[:idx]))
	return start, start + int64(utf8.RuneCountInString(sub))
}

func TestB1BatchReceiptTombstonePreventsPurgedReplay(t *testing.T) {
	s := retrievalStore(t)
	ctx := context.Background()

	batchOp := contract.OperationIdentity{
		System:     "sys",
		Principal:  contract.LocalPrincipal,
		ID:         "batch-ab-op",
		Generation: 1,
		Kind:       "ownward_create_batch",
		Digest:     "digest-batch-ab",
	}
	wA := stageTest(t, s, batchOp, "asset-a", "batch target A secret", 1)
	wB := stageTest(t, s, batchOp, "asset-b", "batch survivor B", 1)
	batchReceipt := contract.MutationReceipt{
		Operation: batchOp,
		Results: []contract.MutationOutcome{
			{Asset: contract.AssetVersion{ID: wA.Meta.ID, Revision: wA.Meta.Revision}},
			{Asset: contract.AssetVersion{ID: wB.Meta.ID, Revision: wB.Meta.Revision}},
		},
	}
	if err := s.Publish(ctx, batchReceipt, []AssetWrite{wA, wB}); err != nil {
		t.Fatal(err)
	}

	singleOp := contract.OperationIdentity{
		System:     "sys",
		Principal:  contract.LocalPrincipal,
		ID:         "single-s1-op",
		Generation: 1,
		Kind:       "ownward_create",
		Digest:     "digest-single-s1",
	}
	wS1 := stageTest(t, s, singleOp, "asset-s1", "single target S1 secret", 1)
	if err := s.Publish(ctx, receipt(singleOp, wS1), []AssetWrite{wS1}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Purge(ctx, contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{
			{ID: "asset-a", ExpectedRevision: 1},
			{ID: "asset-s1", ExpectedRevision: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}

	savedBatch, found, err := s.MutationReceipt(ctx, batchOp)
	if err != nil || !found || len(savedBatch.Results) != 2 {
		t.Fatalf("expected batch receipt lookup with 2 outcomes, got found=%v len=%d err=%v", found, len(savedBatch.Results), err)
	}
	if !savedBatch.Results[0].Purged || savedBatch.Results[0].Error != ErrPurgedReplayMessage {
		t.Fatalf("expected purged tombstone on item 0 (asset-a), got %+v", savedBatch.Results[0])
	}
	if savedBatch.Results[1].Purged || savedBatch.Results[1].Asset.ID != "asset-b" {
		t.Fatalf("expected survivor item 1 (asset-b) intact on replay, got %+v", savedBatch.Results[1])
	}
	if _, err := s.ReadAssetMeta(ctx, "asset-a", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected asset-a to remain purged, got %v", err)
	}

	savedSingle, foundSingle, err := s.MutationReceipt(ctx, singleOp)
	if err != nil || !foundSingle || len(savedSingle.Results) != 1 || !savedSingle.Results[0].Purged {
		t.Fatalf("expected single-item receipt tombstone Purged=true, got found=%v outcomes=%+v err=%v", foundSingle, savedSingle.Results, err)
	}
}

func TestB1ArchivedLifecyclePreservesLexicalVectorAndDeliveryGate(t *testing.T) {
	s := retrievalStore(t)
	stopMaintenance(s)
	ctx := context.Background()
	if err := s.CreateGeneration(ctx, "g", "space"); err != nil {
		t.Fatal(err)
	}

	putRetrievalAsset(t, s, domain.Information{ID: "arc-a", Revision: 1, Content: "archived rarekeyword8811 alpha"})
	putRetrievalAsset(t, s, domain.Information{ID: "act-b", Revision: 1, Content: "active rarekeyword8811 beta"})

	vecA := make([]float32, 512)
	vecA[0] = 1
	vecB := make([]float32, 512)
	vecB[1] = 1
	putRecord(t, s, derived.Record{
		AssetID: "arc-a", AssetRevision: 1, Status: "ready", InputsKnown: true,
		EmbeddingSpace:  "space",
		Embedding:       vecA,
		SemanticReceipt: &semantics.SubmissionReceipt{WorkID: "w-arc-a", Capability: semantics.Capability{ID: "test", Version: "1"}},
		Analysis:        semantics.Analysis{Summary: "archived summary A"},
	})
	putRecord(t, s, derived.Record{
		AssetID: "act-b", AssetRevision: 1, Status: "ready", InputsKnown: true,
		EmbeddingSpace: "space",
		Embedding:      vecB,
		InputAssets:    []semantics.CandidateReference{{ID: "arc-a", Revision: 1, SourceEpoch: 0}},
		Analysis:       semantics.Analysis{Summary: "active summary B depending on A"},
	})
	if err := s.ActivateGeneration(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}

	curRes, err := s.Curate(ctx, contract.CurateRequest{
		Action:  contract.CurateActionRemove,
		Targets: []contract.CurateTarget{{ID: "arc-a", ExpectedRevision: 1}},
	})
	if err != nil || curRes.ArchiveOp == "" {
		t.Fatalf("Curate(remove) failed: %+v %v", curRes, err)
	}

	// Before DrainMaintenance runs invalidation_jobs, act-b's active organization still exists in organizations,
	// yet AuthorizeDeliveryBasis MUST immediately reject it because cross-asset dependencies strictly require live_assets!
	var idB int64
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT id FROM organizations WHERE asset='act-b' AND state='active'").Scan(&idB)
	}); err != nil {
		t.Fatal(err)
	}
	var epochB uint64
	_ = s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id='act-b'),0)").Scan(&epochB)
	})
	if err := s.AuthorizeDeliveryBasis(ctx, DeliveryBasis{
		AllowArchived: true,
		Epochs:        map[string]uint64{"act-b": epochB},
		UsedOrgIDs:    []int64{idB},
	}); err == nil {
		t.Fatal("AuthorizeDeliveryBasis admitted active organization whose cross-asset dependency is archived")
	}

	// Default active-only LexicalSearch excludes archived arc-a, while postings & vectors survive maintenance & online lexical repair!
	activeHits, err := s.LexicalSearch(ctx, "rarekeyword8811", nil, 10)
	if err != nil || len(activeHits) != 1 || activeHits[0].ID != "act-b" {
		t.Fatalf("expected active-only LexicalSearch to return only act-b, got %+v err=%v", activeHits, err)
	}
	if _, err := s.PackVectors(ctx, "space", true); err != nil {
		t.Fatal(err)
	}
	drainTest(t, s)
	sess, err := s.NewLexicalRebuildSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.VerifyAndRepairOnline(ctx); err != nil {
		_ = sess.Close()
		t.Fatal(err)
	}
	_ = sess.Close()

	if n := countTest(t, s, "SELECT count(*) FROM postings p JOIN lexical_payload_ids i ON i.id=p.payload JOIN assets a ON a.payload=i.payload WHERE a.id='arc-a'"); n == 0 {
		t.Fatal("archived asset postings were deleted by maintenance or online lexical repair")
	}
	if _, err := s.CurrentOrganization(ctx, "g", "arc-a"); err == nil {
		t.Fatal("expected default active-only CurrentOrganization to exclude archived arc-a")
	}
	orgA, err := s.CurrentOrganizationScope(ctx, "g", "arc-a", true)
	if err != nil {
		t.Fatalf("expected archived asset organization to remain loadable via searchable_assets: %v", err)
	}
	rawVecA, err := s.RawEmbedding(ctx, orgA)
	if err != nil || len(rawVecA) == 0 {
		t.Fatalf("expected archived asset vector to survive PackVectors + DrainMaintenance: len=%d err=%v", len(rawVecA), err)
	}
	if jobs := countTest(t, s, "SELECT count(*) FROM semantic_jobs WHERE asset='arc-a'"); jobs != 0 {
		t.Fatalf("archived asset must have 0 semantic_jobs, got %d", jobs)
	}

	// Delivery gate: AllowArchived=false rejects arc-a; AllowArchived=true admits arc-a!
	var epochA uint64
	_ = s.view(ctx, func(q queryer) error {
		_ = q.QueryRowContext(ctx, "SELECT coalesce((SELECT revision FROM source_epochs WHERE id='arc-a'),0)").Scan(&epochA)
		return nil
	})
	orgAID, err := strconv.ParseInt(orgA.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AuthorizeDeliveryBasis(ctx, DeliveryBasis{
		AllowArchived: false,
		Epochs:        map[string]uint64{"arc-a": epochA},
		UsedOrgIDs:    []int64{orgAID},
	}); err == nil {
		t.Fatal("AuthorizeDeliveryBasis(AllowArchived=false) admitted archived asset")
	}
	if err := s.AuthorizeDeliveryBasis(ctx, DeliveryBasis{
		AllowArchived: true,
		Epochs:        map[string]uint64{"arc-a": epochA},
		UsedOrgIDs:    []int64{orgAID},
	}); err != nil {
		t.Fatalf("AuthorizeDeliveryBasis(AllowArchived=true) rejected archived asset: %v", err)
	}

	// Wrong archive_op MUST reject restore; matching archive_op restores to active without queuing semantic_jobs (already has semantic result)!
	if _, err := s.Curate(ctx, contract.CurateRequest{
		Action:    contract.CurateActionRestore,
		ArchiveOp: "arc_wrong_batch",
	}); !errors.Is(err, contract.ErrPurgeScopeChanged) {
		t.Fatalf("expected wrong archive_op restore to fail with ErrPurgeScopeChanged, got %v", err)
	}
	if _, err := s.Curate(ctx, contract.CurateRequest{
		Action:    contract.CurateActionRestore,
		ArchiveOp: curRes.ArchiveOp,
	}); err != nil {
		t.Fatalf("Curate(restore) with matching archive_op failed: %v", err)
	}
	if jobs := countTest(t, s, "SELECT count(*) FROM semantic_jobs WHERE asset='arc-a'"); jobs != 0 {
		t.Fatalf("expected restored already-organized asset not to enqueue redundant semantic_jobs, got %d", jobs)
	}
}

func TestB1PurgeHistoryEpochCarryForwardGuardsRetiredAndStaleOrgs(t *testing.T) {
	s := retrievalStore(t)
	stopMaintenance(s)
	ctx := context.Background()
	if err := s.CreateGeneration(ctx, "g", "space"); err != nil {
		t.Fatal(err)
	}

	// --- Part 1: Retired o_ret (state='retired') + externally invalidated o_stale (source_epoch < old_source_epoch) ---
	putRetrievalAsset(t, s, domain.Information{ID: "c-stale", Revision: 1, Content: "c-stale rev1 old secret"})
	putRecord(t, s, derived.Record{
		AssetID: "c-stale", AssetRevision: 1, Status: "ready", InputsKnown: true,
		Analysis: semantics.Analysis{Summary: "retired rev1 summary"},
	})
	if err := s.ActivateGeneration(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}

	// Update c-stale to rev 2 with KeepOriginal=true; pause maintenance so rev 1 org stays state='retired' (or un-reclaimed)!
	opU := operation("upd-c-stale")
	stU, err := s.StageForAsset(ctx, mustOpKeyB1(t, opU), "c-stale", 0, StringSource("c-stale rev2 current"), StringSource(`{"source":{"actor":"user"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, stU, "c-stale"); err != nil {
		t.Fatal(err)
	}
	metaStale1, err := s.ReadAssetMeta(ctx, "c-stale", 0)
	if err != nil {
		t.Fatal(err)
	}
	wU := AssetWrite{
		Meta: contract.AssetMeta{
			ID: "c-stale", Revision: 2, CreatedAt: metaStale1.CreatedAt, UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral,
		},
		ExpectedRevision: 1,
		KeepOriginal:     true,
		Payload:          stU,
	}
	if err := s.Publish(ctx, receipt(opU, wU), []AssetWrite{wU}); err != nil {
		t.Fatal(err)
	}
	// Mark rev 1 org explicitly state='retired', insert a second retired rev 2 org whose source_epoch will match old_source_epoch (3)
	// so `state<>'retired'` is tested independently of `source_epoch=old_source_epoch`, and publish active rev 2 org at source_epoch=2.
	putRecord(t, s, derived.Record{
		AssetID: "c-stale", AssetRevision: 2, Status: "ready", InputsKnown: true,
		Analysis: semantics.Analysis{Summary: "rev2 retired candidate at epoch 3"},
	})
	var retiredSameRevOrgID int64
	if err := s.write(workContext(ctx, controlWork), func(tx *sql.Tx) error {
		if e := tx.QueryRowContext(ctx, "SELECT id FROM organizations WHERE asset='c-stale' AND revision=2 AND state='active'").Scan(&retiredSameRevOrgID); e != nil {
			return e
		}
		_, e := tx.ExecContext(ctx, "UPDATE organizations SET state='retired', source_epoch=3 WHERE id=?", retiredSameRevOrgID)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	putRecord(t, s, derived.Record{
		AssetID: "c-stale", AssetRevision: 2, Status: "ready", InputsKnown: true,
		SourceEpoch: 2,
		Analysis:    semantics.Analysis{Summary: "rev2 active summary before external qualification"},
	})

	// Now publish external qualifier Q -> c-stale (bumping c-stale's source_epoch from 0 to 1 while maintenance is paused!).
	opQ := operation("create-q")
	stQ, err := s.StageForAsset(ctx, mustOpKeyB1(t, opQ), "q-ext", 0, StringSource("external correction on c-stale"), StringSource(`{"explicit_relations":[{"type":"qualifies","target_id":"c-stale"}],"source":{"actor":"user"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, stQ, ExplicitLink{Ordinal: 0, Target: "c-stale", Type: "qualifies", Qualifies: true, StartRune: 0, EndRune: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, stQ, "q-ext"); err != nil {
		t.Fatal(err)
	}
	wQ := AssetWrite{
		Meta:    contract.AssetMeta{ID: "q-ext", Revision: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral},
		Payload: stQ,
	}
	if err := s.Publish(ctx, receipt(opQ, wQ), []AssetWrite{wQ}); err != nil {
		t.Fatal(err)
	}

	// Execute Purge(history) on c-stale@2 (source_epoch advances 3 -> 4):
	// NEITHER retired rev 1 org (epoch=1), retired rev 2 org (epoch=3 == old_source_epoch, state='retired'),
	// NOR stale active rev 2 org (epoch=2 < old_source_epoch=3) may advance to 4!
	if _, err := s.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeHistory,
		Targets: []contract.PurgeTarget{{ID: "c-stale", ExpectedRevision: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	var retiredRev1Epoch, retiredRev2Epoch, staleActiveEpoch uint64
	if err := s.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT source_epoch FROM organizations WHERE asset='c-stale' AND revision=1 AND state='retired'").Scan(&retiredRev1Epoch); e != nil {
			return e
		}
		if e := q.QueryRowContext(ctx, "SELECT source_epoch FROM organizations WHERE id=? AND state='retired'", retiredSameRevOrgID).Scan(&retiredRev2Epoch); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, "SELECT source_epoch FROM organizations WHERE asset='c-stale' AND revision=2 AND state='active'").Scan(&staleActiveEpoch)
	}); err != nil {
		t.Fatal(err)
	}
	if retiredRev1Epoch != 1 || retiredRev2Epoch != 3 {
		t.Fatalf("Purge(history) mutated retired organization source_epoch: rev1=%d (want 1), rev2_retired=%d (want 3)", retiredRev1Epoch, retiredRev2Epoch)
	}
	if staleActiveEpoch != 2 {
		t.Fatalf("Purge(history) resurrected externally invalidated organization (source_epoch=%d, want 2)", staleActiveEpoch)
	}
	if _, err := s.CurrentOrganization(ctx, "g", "c-stale"); err == nil {
		t.Fatal("Purge(history) resurrected stale organization in CurrentOrganization")
	}

	// --- Part 2: Valid current C2@2 + dependent D@1 carry forward cleanly and pass AuthorizeDeliveryBasis immediately! ---
	putRetrievalAsset(t, s, domain.Information{ID: "c-clean", Revision: 1, Content: "clean rev1 history to scrub HISTORY_ONLY_9911"})
	opU2 := operation("upd-c-clean")
	stU2, err := s.StageForAsset(ctx, mustOpKeyB1(t, opU2), "c-clean", 0, StringSource("clean rev2 current text"), StringSource(`{"source":{"actor":"user"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, stU2, "c-clean"); err != nil {
		t.Fatal(err)
	}
	metaClean1, err := s.ReadAssetMeta(ctx, "c-clean", 0)
	if err != nil {
		t.Fatal(err)
	}
	wU2 := AssetWrite{
		Meta:             contract.AssetMeta{ID: "c-clean", Revision: 2, CreatedAt: metaClean1.CreatedAt, UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral},
		ExpectedRevision: 1,
		KeepOriginal:     true,
		Payload:          stU2,
	}
	if err := s.Publish(ctx, receipt(opU2, wU2), []AssetWrite{wU2}); err != nil {
		t.Fatal(err)
	}
	epochClean2, err := s.SourceEpoch(ctx, "c-clean")
	if err != nil {
		t.Fatal(err)
	}
	putRecord(t, s, derived.Record{
		AssetID: "c-clean", AssetRevision: 2, Status: "ready", InputsKnown: true,
		SourceEpoch: epochClean2,
		Analysis:    semantics.Analysis{Summary: "clean rev2 valid summary"},
	})
	putRetrievalAsset(t, s, domain.Information{ID: "d-dep", Revision: 1, Content: "dependent on c-clean@2"})
	epochDep1, err := s.SourceEpoch(ctx, "d-dep")
	if err != nil {
		t.Fatal(err)
	}
	putRecord(t, s, derived.Record{
		AssetID: "d-dep", AssetRevision: 1, Status: "ready", InputsKnown: true,
		SourceEpoch: epochDep1,
		InputAssets: []semantics.CandidateReference{{ID: "c-clean", Revision: 2, SourceEpoch: epochClean2}},
		Analysis:    semantics.Analysis{Summary: "dependent D valid summary"},
	})

	if _, err := s.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeHistory,
		Targets: []contract.PurgeTarget{{ID: "c-clean", ExpectedRevision: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	orgClean, err := s.CurrentOrganization(ctx, "g", "c-clean")
	if err != nil {
		t.Fatalf("valid current organization lost across Purge(history): %v", err)
	}
	orgDep, err := s.CurrentOrganization(ctx, "g", "d-dep")
	if err != nil {
		t.Fatalf("dependent organization on current revision lost across Purge(history): %v", err)
	}
	// Rebuild and semantic continuation must consume the same effective dependency as delivery.
	hdr, err := s.RecordHeader(ctx, orgDep)
	if err != nil || len(hdr.InputAssets) != 1 || hdr.InputAssets[0].SourceEpoch != epochClean2+1 {
		t.Fatalf("rebuilt header did not carry current C epoch: %+v %v", hdr.InputAssets, err)
	}
	reader, err := s.OpenOrganization(ctx, orgDep)
	if err != nil {
		t.Fatal(err)
	}
	var streamHeader struct {
		InputAssets []semantics.CandidateReference `json:"input_assets"`
	}
	decodeErr := json.NewDecoder(reader).Decode(&streamHeader)
	closeErr := reader.Close()
	if decodeErr != nil || closeErr != nil || len(streamHeader.InputAssets) != 1 || streamHeader.InputAssets[0].SourceEpoch != epochClean2+1 {
		t.Fatalf("reassembled record differs: %+v %v %v", streamHeader, decodeErr, closeErr)
	}
	orgCleanID, _ := strconv.ParseInt(orgClean.ID, 10, 64)
	orgDepID, _ := strconv.ParseInt(orgDep.ID, 10, 64)
	if err := s.AuthorizeDeliveryBasis(ctx, DeliveryBasis{
		Epochs:     map[string]uint64{"c-clean": epochClean2 + 1, "d-dep": epochDep1},
		UsedOrgIDs: []int64{orgCleanID, orgDepID},
	}); err != nil {
		t.Fatalf("AuthorizeDeliveryBasis rejected carried-forward clean C2/D organizations: %v", err)
	}
	drainTest(t, s)
	if n := countTest(t, s, "SELECT count(*) FROM asset_originals WHERE asset='c-clean'"); n != 0 {
		t.Fatalf("expected asset_originals deleted after Purge(history), got %d", n)
	}
}

func TestB1PurgeSpanRedactOriginalNeighborDriftGateAndExactScrub(t *testing.T) {
	s := retrievalStore(t)
	stopMaintenance(s)
	ctx := context.Background()
	if err := s.CreateGeneration(ctx, "g", "space"); err != nil {
		t.Fatal(err)
	}

	putRetrievalAsset(t, s, domain.Information{ID: "target-rel", Revision: 1, Content: "relation target"})

	origBody := "门禁码 9527 与 订单号 9527，旧前缀 ALPHA_SECRET_7788 旧后缀，关联锚点说明文字。"
	origDetails := `{"explicit_relations":[{"type":"related_to","target_id":"target-rel","selector":{"exact":"关联锚点说明文字"}}],"source":{"actor":"user"}}`
	op1 := operation("create-redact")
	st1, err := s.StageForAsset(ctx, mustOpKeyB1(t, op1), "doc-r", 0, StringSource(origBody), StringSource(origDetails))
	if err != nil {
		t.Fatal(err)
	}
	s1Start, s1End := runeBoundsForSubstrB1(t, origBody, "关联锚点说明文字")
	if err := s.StageLink(ctx, st1, ExplicitLink{Ordinal: 0, Target: "target-rel", Type: "related_to", StartRune: s1Start, EndRune: s1End}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, st1, "doc-r"); err != nil {
		t.Fatal(err)
	}
	w1 := AssetWrite{
		Meta:    contract.AssetMeta{ID: "doc-r", Revision: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral},
		Payload: st1,
	}
	if err := s.Publish(ctx, receipt(op1, w1), []AssetWrite{w1}); err != nil {
		t.Fatal(err)
	}

	// Update to rev 2 with KeepOriginal=true: neighbor text around ALPHA_SECRET_7788 drifted, while "门禁码 9527 与 订单号 9527" stayed stable
	// and a rev2-only secret "NEW_REV2_ONLY_5566" was added!
	rev2Body := "门禁码 9527 与 订单号 9527，新改写前缀 ALPHA_SECRET_7788 新改写后缀，新增口令 NEW_REV2_ONLY_5566，关联锚点说明文字。"
	op2 := operation("upd-redact")
	st2, err := s.StageForAsset(ctx, mustOpKeyB1(t, op2), "doc-r", 0, StringSource(rev2Body), StringSource(origDetails))
	if err != nil {
		t.Fatal(err)
	}
	s2Start, s2End := runeBoundsForSubstrB1(t, rev2Body, "关联锚点说明文字")
	if err := s.StageLink(ctx, st2, ExplicitLink{Ordinal: 0, Target: "target-rel", Type: "related_to", StartRune: s2Start, EndRune: s2End}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, st2, "doc-r"); err != nil {
		t.Fatal(err)
	}
	w2 := AssetWrite{
		Meta:             contract.AssetMeta{ID: "doc-r", Revision: 2, CreatedAt: w1.Meta.CreatedAt, UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral},
		ExpectedRevision: 1,
		KeepOriginal:     true,
		Payload:          st2,
	}
	if err := s.Publish(ctx, receipt(op2, w2), []AssetWrite{w2}); err != nil {
		t.Fatal(err)
	}
	putRecord(t, s, derived.Record{
		AssetID: "target-rel", AssetRevision: 1, Status: "ready", InputsKnown: true,
		Analysis: semantics.Analysis{Summary: "target summary"},
	})
	putRecord(t, s, derived.Record{
		AssetID: "doc-r", AssetRevision: 2, Status: "ready", InputsKnown: true,
		Analysis: semantics.Analysis{Summary: "pre-redact summary NEW_REV2_ONLY_5566"},
	})
	if err := s.ActivateGeneration(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}

	// 1. Neighbor-drift hard gate: bare "ALPHA_SECRET_7788" exists in asset_originals, but current (prefix, S, suffix) does NOT match original -> MUST reject with zero mutation!
	if _, err := s.Purge(ctx, contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               "doc-r",
			ExpectedRevision: 2,
			Spans: []contract.PurgeSpan{{
				Selector:    &domain.TextSelector{Prefix: "新改写前缀 ", Exact: "ALPHA_SECRET_7788", Suffix: " 新改写后缀"},
				Replacement: "[REDACTED]",
			}},
		}},
	}); err == nil || !strings.Contains(err.Error(), "counterpart_matches") {
		t.Fatalf("expected neighbor-drifted original secret to be rejected with counterpart resolution guidance, got %v", err)
	}
	metaAfterReject, err := s.ReadAssetMeta(ctx, "doc-r", 0)
	if err != nil || metaAfterReject.Revision != 2 {
		t.Fatalf("rejected span_redact mutated doc-r: %+v %v", metaAfterReject, err)
	}

	// 2. Disambiguated unique anchor ("门禁码 ", "9527", " 与") + rev2-only secret ("NEW_REV2_ONLY_5566", 0x in original):
	//    MUST redact "门禁码 9527" -> "门禁码 [PIN]" in BOTH current and original while preserving "订单号 9527" in BOTH!
	recOK, err := s.Purge(ctx, contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               "doc-r",
			ExpectedRevision: 2,
			Spans: []contract.PurgeSpan{
				{
					Selector:    &domain.TextSelector{Prefix: "门禁码 ", Exact: "9527", Suffix: " 与"},
					Replacement: "[PIN]",
				},
				{
					Selector:    &domain.TextSelector{Exact: "NEW_REV2_ONLY_5566"},
					Replacement: "[KEY]",
				},
			},
		}},
	})
	if err != nil || len(recOK.Targets) != 1 || recOK.Targets[0].Revision != 3 {
		t.Fatalf("valid disambiguated span_redact failed: %+v %v", recOK, err)
	}
	// Publish a brand-new post-redaction organization for doc-r@rev3 BEFORE DrainMaintenance runs invalidation_jobs:
	// DrainMaintenance MUST scrub the old pre-redact rev2 organization while preserving the clean post-redact rev3 organization!
	epochRev3, err := s.SourceEpoch(ctx, "doc-r")
	if err != nil {
		t.Fatal(err)
	}
	freshOrg := putRecord(t, s, derived.Record{
		AssetID: "doc-r", AssetRevision: 3, Status: "ready", InputsKnown: true,
		SourceEpoch: epochRev3,
		Analysis:    semantics.Analysis{Summary: "clean post-redact rev3 summary"},
	})
	drainTest(t, s)
	curOrg, err := s.CurrentOrganization(ctx, "g", "doc-r")
	if err != nil || curOrg.ID != freshOrg.ID {
		t.Fatalf("async invalidation_jobs destroyed post-redaction fresh organization: got %+v (want %s) err=%v", curOrg, freshOrg.ID, err)
	}
	stDone, err := s.Purge(ctx, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: recOK.OperationID})
	if err != nil || stDone.State != "completed" {
		t.Fatalf("expected span_redact completed after drain, got %+v %v", stDone, err)
	}

	gotCur := readTest(t, s, "doc-r")
	if !strings.Contains(gotCur, "门禁码 [PIN] 与 订单号 9527") || strings.Contains(gotCur, "NEW_REV2_ONLY_5566") {
		t.Fatalf("unexpected redacted current body: %s", gotCur)
	}
	_, origRC, err := s.OpenOriginalScope(ctx, "doc-r", false, true)
	if err != nil {
		t.Fatal(err)
	}
	origBytes, _ := io.ReadAll(origRC)
	_ = origRC.Close()
	gotOrig := string(origBytes)
	if !strings.Contains(gotOrig, "门禁码 [PIN] 与 订单号 9527") {
		t.Fatalf("unexpected redacted original body: %s", gotOrig)
	}

	// Physical byte check: "NEW_REV2_ONLY_5566" MUST NOT remain anywhere in SQLite main DB or WAL!
	dbPath := s.path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{"", "-wal"} {
		b, rErr := os.ReadFile(dbPath + ext)
		if rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
			t.Fatal(rErr)
		}
		if bytes.Contains(b, []byte("NEW_REV2_ONLY_5566")) {
			t.Fatalf("redacted secret NEW_REV2_ONLY_5566 survived physical scrub in %s%s", dbPath, ext)
		}
	}
}

func TestB1ArchivedOwnerCanRebuildStructuredUnits(t *testing.T) {
	s := retrievalStore(t)
	ctx := context.Background()
	if err := s.CreateGeneration(ctx, "g", "space"); err != nil {
		t.Fatal(err)
	}
	asset := domain.Information{ID: "arch-owner", Revision: 1, Kind: domain.KindKnowledge, Content: "local evidence"}
	putRetrievalAsset(t, s, asset)
	org := &semantics.Organization{Schema: semantics.OrganizationSchema, Units: []semantics.SemanticUnit{{ID: "u", Statement: "evidence", Selector: domain.TextSelector{Exact: "evidence"}}}}
	rec := derived.Record{AssetID: asset.ID, AssetRevision: 1, Status: "ready", InputsKnown: true, Analysis: semantics.Analysis{Summary: "summary", Organization: org}}
	putRecord(t, s, rec)
	if err := s.ActivateGeneration(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Curate(ctx, contract.CurateRequest{Action: "remove", Targets: []contract.CurateTarget{{ID: asset.ID, ExpectedRevision: 1}}}); err != nil {
		t.Fatal(err)
	}
	generation, err := s.BeginRebuild(ctx, "space")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.StageOrganization(ctx, generation, StringSource(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertRebuildOrganization(ctx, next, rebuildSourceForTest(t, s, next.Asset)); err != nil {
		t.Fatal(err)
	}
	if n := countTest(t, s, "SELECT count(*) FROM graph_units WHERE organization="+next.ID); n != 1 {
		t.Fatalf("expected archived unit in candidate, got %d", n)
	}
}

func TestB1TwoLayerBackupWhiteBoxAndDestinationPreservation(t *testing.T) {
	ctx := context.Background()
	srcRoot := t.TempDir()
	o := deploymentOptions()
	o.VectorSpace = "space-b1"
	o.Initialize = func(ctx context.Context, s *Store, _ string) error {
		if _, err := s.OpenControlAuthority(ctx, testControlInitial("comp-b1", "kern-b1")); err != nil {
			return err
		}
		return s.InitializeDeploymentSpace(ctx, "space-b1")
	}
	s, err := OpenDeployment(ctx, srcRoot, o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	putRetrievalAsset(t, s, domain.Information{ID: "x-old-target", Revision: 1, Content: "target X"})
	putRetrievalAsset(t, s, domain.Information{ID: "y-cur-target", Revision: 1, Content: "target Y"})

	// Active A rev 1 -> rev 2 (KeepOriginal=true), where rev 1 has explicit_link -> x-old-target and context oldctx=1,
	// while rev 2 has explicit_link -> y-cur-target!
	opA1 := operation("a-rev1")
	stA1, err := s.StageForAsset(ctx, mustOpKeyB1(t, opA1), "asset-a", 0, StringSource("origonlytoken111 historical content"), StringSource(`{"contexts":[{"key":"oldctx","value":"1"}],"explicit_relations":[{"type":"related_to","target_id":"x-old-target"}],"source":{"actor":"user"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, stA1, ExplicitLink{Ordinal: 0, Target: "x-old-target", Type: "related_to", StartRune: 0, EndRune: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, stA1, "asset-a"); err != nil {
		t.Fatal(err)
	}
	wA1 := AssetWrite{Meta: contract.AssetMeta{ID: "asset-a", Revision: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral}, Payload: stA1}
	if err := s.Publish(ctx, receipt(opA1, wA1), []AssetWrite{wA1}); err != nil {
		t.Fatal(err)
	}

	opA2 := operation("a-rev2")
	stA2, err := s.StageForAsset(ctx, mustOpKeyB1(t, opA2), "asset-a", 0, StringSource("curtoken222 active content"), StringSource(`{"contexts":[{"key":"curctx","value":"2"}],"explicit_relations":[{"type":"supports","target_id":"y-cur-target"}],"source":{"actor":"user"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, stA2, ExplicitLink{Ordinal: 0, Target: "y-cur-target", Type: "supports", StartRune: 0, EndRune: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, stA2, "asset-a"); err != nil {
		t.Fatal(err)
	}
	wA2 := AssetWrite{
		Meta:             contract.AssetMeta{ID: "asset-a", Revision: 2, CreatedAt: wA1.Meta.CreatedAt, UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral},
		ExpectedRevision: 1,
		KeepOriginal:     true,
		Payload:          stA2,
	}
	if err := s.Publish(ctx, receipt(opA2, wA2), []AssetWrite{wA2}); err != nil {
		t.Fatal(err)
	}

	// Archived B + Purged P!
	putRetrievalAsset(t, s, domain.Information{ID: "asset-b-arch", Revision: 1, Content: "archivetoken333 archived content"})
	if _, err := s.Curate(ctx, contract.CurateRequest{
		Action:  contract.CurateActionRemove,
		Targets: []contract.CurateTarget{{ID: "asset-b-arch", ExpectedRevision: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	putRetrievalAsset(t, s, domain.Information{ID: "asset-p-purged", Revision: 1, Content: "purgedtoken444 secret"})
	tombstoneRec, err := s.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "asset-p-purged", ExpectedRevision: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	drainTest(t, s)

	// Cancelled ExportArchive MUST preserve pre-existing destination_path 100% untouched!
	existingDest := filepath.Join(t.TempDir(), "existing-user-backup.zip")
	if err := os.WriteFile(existingDest, []byte("PRE_EXISTING_USER_ZIP_BYTES"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.ExportArchive(cancelledCtx, existingDest); err == nil {
		t.Fatal("expected cancelled ExportArchive to fail")
	}
	preserved, err := os.ReadFile(existingDest)
	if err != nil || string(preserved) != "PRE_EXISTING_USER_ZIP_BYTES" {
		t.Fatalf("failed/cancelled ExportArchive clobbered or deleted destination_path: err=%v bytes=%q", err, preserved)
	}

	// Valid ExportArchive -> white-box inspect inner SQLite!
	backupZip := filepath.Join(t.TempDir(), "two-layer.zip")
	if err := s.ExportArchive(ctx, backupZip); err != nil {
		t.Fatalf("ExportArchive failed: %v", err)
	}

	zr, err := zip.OpenReader(backupZip)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	extractedDB := filepath.Join(t.TempDir(), "extracted.sqlite")
	foundSQLite := false
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, "ownward.sqlite") {
			rc, oErr := f.Open()
			if oErr != nil {
				t.Fatal(oErr)
			}
			raw, rErr := io.ReadAll(rc)
			_ = rc.Close()
			if rErr != nil {
				t.Fatal(rErr)
			}
			if bytes.Contains(raw, []byte("purgedtoken444")) {
				t.Fatal("purged asset text leaked into backup SQLite")
			}
			if err := os.WriteFile(extractedDB, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			foundSQLite = true
		}
	}
	if !foundSQLite {
		t.Fatal("backup zip missing ownward.sqlite")
	}

	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(extractedDB)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var totalPayloads, unionPayloads, origLexDocs, origLexIDs, origLexCtx, origLinks, orphanPostings, tombstoneOps, orgRows int
	if err := db.QueryRow("SELECT count(*) FROM payloads").Scan(&totalPayloads); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM (SELECT payload FROM searchable_assets UNION SELECT payload FROM asset_originals)").Scan(&unionPayloads); err != nil {
		t.Fatal(err)
	}
	if totalPayloads != 5 || totalPayloads != unionPayloads {
		t.Fatalf("backup payloads mismatch: total=%d union=%d (want 5 = 4 searchable + 1 original)", totalPayloads, unionPayloads)
	}
	for _, q := range []struct {
		sql string
		dst *int
	}{
		{"SELECT count(*) FROM lexical_documents WHERE payload NOT IN (SELECT payload FROM searchable_assets)", &origLexDocs},
		{"SELECT count(*) FROM lexical_payload_ids WHERE payload NOT IN (SELECT payload FROM searchable_assets)", &origLexIDs},
		{"SELECT count(*) FROM lexical_contexts WHERE payload NOT IN (SELECT payload FROM searchable_assets)", &origLexCtx},
		{"SELECT count(*) FROM explicit_links WHERE payload NOT IN (SELECT payload FROM searchable_assets)", &origLinks},
		{"SELECT count(*) FROM postings WHERE payload NOT IN (SELECT id FROM lexical_payload_ids)", &orphanPostings},
		{"SELECT count(*) FROM purge_operations WHERE id='" + tombstoneRec.OperationID + "' AND scope='asset' AND state='completed'", &tombstoneOps},
		{"SELECT count(*) FROM organizations", &orgRows},
	} {
		if err := db.QueryRow(q.sql).Scan(q.dst); err != nil {
			t.Fatal(err)
		}
	}
	if origLexDocs != 0 || origLexIDs != 0 || origLexCtx != 0 || origLinks != 0 || orphanPostings != 0 {
		t.Fatalf("two-layer backup leaked original/orphan lexical or link rows: docs=%d ids=%d ctx=%d links=%d orphanPostings=%d",
			origLexDocs, origLexIDs, origLexCtx, origLinks, orphanPostings)
	}
	if tombstoneOps != 1 || orgRows != 0 {
		t.Fatalf("expected tombstoneOps=1 and orgRows=0 in backup, got tombstones=%d orgs=%d", tombstoneOps, orgRows)
	}
}

type packBudgetWait struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (w *packBudgetWait) Done() <-chan struct{} {
	w.once.Do(func() { close(w.waiting) })
	return w.Context.Done()
}

func TestB1PackingBudgetPrecedesVectorLock(t *testing.T) {
	s := retrievalStore(t)
	stopMaintenance(s)
	parent, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	budget, err := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := budget.AcquireBackground(parent, 3584*1024)
	if err != nil {
		t.Fatal(err)
	}
	defer reserved()
	wait := &packBudgetWait{Context: parent, waiting: make(chan struct{})}
	finished := make(chan error, 1)
	go func() {
		_, err := s.PackVectors(workContext(resourcebudget.WithContext(wait, budget), maintenanceWork), "space", true)
		finished <- err
	}()
	select {
	case <-wait.waiting:
	case <-parent.Done():
		t.Fatal(parent.Err())
	}
	// A candidate that already owns a workspace must still be able to pack.
	candidate, err := resourcebudget.New(3584*1024, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.PackVectors(resourcebudget.WithContext(parent, candidate), "space", true)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-parent.Done():
		t.Fatal("packing held vector lock while waiting for budget")
	}
	reserved()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func acquireTestDelivery(ctx context.Context, s *Store, ids ...string) (contract.DeliveryLeaseResponse, error) {
	b := DeliveryBasis{Epochs: map[string]uint64{}}
	for _, id := range ids {
		epoch, err := s.SourceEpoch(ctx, id)
		if err != nil {
			return contract.DeliveryLeaseResponse{}, err
		}
		b.Epochs[id] = epoch
	}
	return s.AcquireDelivery(ctx, b)
}
func TestB1StartupObservationWindowAndFourActionDeliveryLease(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "lease-window.sqlite")
	budget := testCompatBudget(t)

	// 1. Create store with 2 assets and 0 pending purges, then close cleanly.
	s1, err := Open(ctx, dbPath, Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.PublishAccess(ctx, AccessHeader{System: "sys-lease", Revision: 1, DeletionEpoch: 1}, 0); err != nil {
		_ = s1.Close()
		t.Fatal(err)
	}
	publishTestAsset(t, s1, "asset-target", "sensitive target text")
	publishTestAsset(t, s1, "asset-other", "unrelated other text")
	original, err := acquireTestDelivery(ctx, s1, "asset-other", "asset-target")
	if err != nil {
		t.Fatal(err)
	}
	expanded, err := s1.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: contract.DeliveryLeaseReverify, LeaseID: original.LeaseID})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(expanded)
	if err != nil {
		t.Fatal(err)
	}
	var saved contract.DeliveryLeaseResponse
	if err := json.Unmarshal(wire, &saved); err != nil {
		t.Fatal(err)
	}
	if len(wire) > 256 || saved.LeaseID != original.LeaseID || saved.GrantedDelEpoch != original.GrantedDelEpoch {
		t.Fatalf("incomplete restart state: %+v", saved)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Reopen non-empty store (0 pending purges at startup) -> unconditional 15s observation window MUST hold!
	s2, err := Open(ctx, dbPath, Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.DeliveryEndpointReady()

	// Acquire an unrelated lease on asset-other via "acquire".
	acqOther, err := acquireTestDelivery(ctx, s2, "asset-other")
	if err != nil || !acqOther.OK || acqOther.LeaseID == "" {
		t.Fatalf("acquire lease on asset-other failed: %+v %v", acqOther, err)
	}

	// Immediately execute Purge(asset, asset-target) at t < 15s -> DrainMaintenance MUST keep state == 'cleaning'!
	purgeRec, err := s2.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "asset-target", ExpectedRevision: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if purgeRec.BarrierDeletionEpoch < 2 {
		t.Fatalf("expected BarrierDeletionEpoch >= 2, got %d", purgeRec.BarrierDeletionEpoch)
	}
	if err := s2.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	stEarly, err := s2.Purge(ctx, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: purgeRec.OperationID})
	if err != nil || stEarly.State != "cleaning" {
		t.Fatalf("expected 15s startup observation window to hold state='cleaning', got %+v err=%v", stEarly, err)
	}

	// Connector with pre-restart blocked stdio writer re-registers its lease at t=+10s via "renew"!
	s2.advanceClockForTest(10 * time.Second)
	renewResp, err := s2.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{
		Action:  contract.DeliveryLeaseRenew,
		LeaseID: saved.LeaseID,
	})
	if err != nil || !renewResp.OK || renewResp.LeaseID != saved.LeaseID || renewResp.GrantedDelEpoch != saved.GrantedDelEpoch {
		t.Fatalf("renew surviving connector lease failed: %+v %v", renewResp, err)
	}

	// Advance clock another +6s (total +16s > 15s startup window, while renewed lease expires at +25s):
	// DrainMaintenance MUST STILL hold state == 'cleaning' because surviving-connector-lease-1 covers asset-target!
	s2.advanceClockForTest(6 * time.Second)
	if purgeRec.BarrierDeletionEpoch < 2 {
		t.Fatalf("expected BarrierDeletionEpoch >= 2, got %d", purgeRec.BarrierDeletionEpoch)
	}
	if err := s2.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	stBlocked, err := s2.Purge(ctx, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: purgeRec.OperationID})
	if err != nil || stBlocked.State != "cleaning" {
		t.Fatalf("expected renewed pre-barrier lease to block completion past 15s window, got %+v err=%v", stBlocked, err)
	}

	// Connector unblocks and calls "reverify" before first write. Rejection must preserve the lease until the owner releases its material.
	if _, err := s2.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{
		Action:  contract.DeliveryLeaseReverify,
		LeaseID: saved.LeaseID,
	}); err == nil {
		t.Fatal("expected reverify on purged asset-target to fail")
	}

	if err := s2.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	between, err := s2.Purge(ctx, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: purgeRec.OperationID})
	if err != nil || between.State != "cleaning" {
		t.Fatalf("reverify released held material: %+v, %v", between, err)
	}

	// Also explicitly call "release" (idempotent) while unrelated lease on asset-other is still active -> purge MUST now complete!
	_, _ = s2.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{
		Action:  contract.DeliveryLeaseRelease,
		LeaseID: saved.LeaseID,
	})
	if purgeRec.BarrierDeletionEpoch < 2 {
		t.Fatalf("expected BarrierDeletionEpoch >= 2, got %d", purgeRec.BarrierDeletionEpoch)
	}
	if err := s2.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	stFinal, err := s2.Purge(ctx, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: purgeRec.OperationID})
	if err != nil || stFinal.State != "completed" {
		t.Fatalf("expected purge to reach 'completed' once blocking lease released (unrelated lease still held), got %+v err=%v", stFinal, err)
	}
}

func TestB1UpdateCarriedForwardRelationsExemptArchivedAndPurgedTargets(t *testing.T) {
	s := retrievalStore(t)
	ctx := context.Background()

	putRetrievalAsset(t, s, domain.Information{ID: "rem-arch", Revision: 1, Content: "will be archived"})
	putRetrievalAsset(t, s, domain.Information{ID: "rem-purg", Revision: 1, Content: "will be purged"})

	detailsJSON := `{"explicit_relations":[{"type":"related_to","target_id":"rem-arch"},{"type":"supports","target_id":"rem-purg"}],"source":{"actor":"user"}}`
	op1 := operation("holder-r1")
	st1, err := s.StageForAsset(ctx, mustOpKeyB1(t, op1), "holder", 0, StringSource("holder rev 1"), StringSource(detailsJSON))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, st1, ExplicitLink{Ordinal: 0, Target: "rem-arch", Type: "related_to", StartRune: 0, EndRune: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, st1, ExplicitLink{Ordinal: 1, Target: "rem-purg", Type: "supports", StartRune: 0, EndRune: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, st1, "holder"); err != nil {
		t.Fatal(err)
	}
	w1 := AssetWrite{Meta: contract.AssetMeta{ID: "holder", Revision: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral}, Payload: st1}
	if err := s.Publish(ctx, receipt(op1, w1), []AssetWrite{w1}); err != nil {
		t.Fatal(err)
	}

	// Archive rem-arch and purge rem-purg!
	if _, err := s.Curate(ctx, contract.CurateRequest{
		Action:  contract.CurateActionRemove,
		Targets: []contract.CurateTarget{{ID: "rem-arch", ExpectedRevision: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "rem-purg", ExpectedRevision: 1}},
	}); err != nil {
		t.Fatal(err)
	}

	// Updating holder while carrying forward existing explicit_relations MUST succeed!
	op2 := operation("holder-r2")
	st2, err := s.StageForAsset(ctx, mustOpKeyB1(t, op2), "holder", 0, StringSource("holder rev 2 updated text"), StringSource(detailsJSON))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, st2, ExplicitLink{Ordinal: 0, Target: "rem-arch", Type: "related_to", StartRune: 0, EndRune: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, st2, ExplicitLink{Ordinal: 1, Target: "rem-purg", Type: "supports", StartRune: 0, EndRune: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, st2, "holder"); err != nil {
		t.Fatal(err)
	}
	w2 := AssetWrite{
		Meta:             contract.AssetMeta{ID: "holder", Revision: 2, CreatedAt: w1.Meta.CreatedAt, UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral},
		ExpectedRevision: 1,
		Payload:          st2,
	}
	if err := s.Publish(ctx, receipt(op2, w2), []AssetWrite{w2}); err != nil {
		t.Fatalf("update with carried-forward relations to archived/purged targets was blocked: %v", err)
	}

	// Adding a NEW relation targeting archived rem-arch or purged rem-purg MUST be rejected on BOTH create AND update!
	putRetrievalAsset(t, s, domain.Information{ID: "rem-arch-extra", Revision: 1, Content: "second archived target"})
	if _, err := s.Curate(ctx, contract.CurateRequest{
		Action:  contract.CurateActionRemove,
		Targets: []contract.CurateTarget{{ID: "rem-arch-extra", ExpectedRevision: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, badTarget := range []string{"rem-arch", "rem-purg"} {
		opBad := operation("bad-" + badTarget)
		stBad, err := s.StageForAsset(ctx, mustOpKeyB1(t, opBad), "new-doc-"+badTarget, 0, StringSource("bad link"), StringSource(`{"source":{"actor":"user"}}`))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.StageLink(ctx, stBad, ExplicitLink{Ordinal: 0, Target: badTarget, Type: "related_to", StartRune: 0, EndRune: 0}); err != nil {
			t.Fatal(err)
		}
		if err := s.prepareLexical(ctx, stBad, "new-doc-"+badTarget); err != nil {
			t.Fatal(err)
		}
		wBad := AssetWrite{Meta: contract.AssetMeta{ID: "new-doc-" + badTarget, Revision: 1, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral}, Payload: stBad}
		if err := s.Publish(ctx, receipt(opBad, wBad), []AssetWrite{wBad}); err == nil {
			t.Fatalf("expected newly created relation to non-active target %s to be rejected", badTarget)
		}
		_ = s.Abandon(ctx, stBad)
	}
	opUpdBad := operation("holder-r3-bad")
	stUpdBad, err := s.StageForAsset(ctx, mustOpKeyB1(t, opUpdBad), "holder", 0, StringSource("holder rev 3 bad new link"), StringSource(`{"source":{"actor":"user"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, stUpdBad, ExplicitLink{Ordinal: 0, Target: "rem-arch", Type: "related_to", StartRune: 0, EndRune: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, stUpdBad, ExplicitLink{Ordinal: 1, Target: "rem-arch-extra", Type: "related_to", StartRune: 0, EndRune: 0}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, stUpdBad, "holder"); err != nil {
		t.Fatal(err)
	}
	wUpdBad := AssetWrite{
		Meta:             contract.AssetMeta{ID: "holder", Revision: 3, CreatedAt: w1.Meta.CreatedAt, UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral},
		ExpectedRevision: 2,
		Payload:          stUpdBad,
	}
	if err := s.Publish(ctx, receipt(opUpdBad, wUpdBad), []AssetWrite{wUpdBad}); err == nil {
		t.Fatal("expected update adding a NEW relation to archived rem-arch-extra to be rejected")
	}
	_ = s.Abandon(ctx, stUpdBad)
}

type tinyChunkSource struct {
	data      []byte
	chunkSize int
}

func (ts tinyChunkSource) Open(context.Context) (io.ReadCloser, error) {
	return &tinyChunkReader{data: ts.data, chunkSize: ts.chunkSize}, nil
}

type tinyChunkReader struct {
	data      []byte
	pos       int
	chunkSize int
}

func (tr *tinyChunkReader) Read(p []byte) (int, error) {
	if tr.pos >= len(tr.data) {
		return 0, io.EOF
	}
	n := min(len(p), min(tr.chunkSize, len(tr.data)-tr.pos))
	copy(p, tr.data[tr.pos:tr.pos+n])
	tr.pos += n
	if tr.pos >= len(tr.data) {
		return n, io.EOF
	}
	return n, nil
}

func (tr *tinyChunkReader) Close() error { return nil }

func TestB1R2SingleByteAndSplitUTF8ChunkPatternMatching(t *testing.T) {
	ctx := context.Background()
	text := "前导中文说明一二三四五六七八九十 7 尾部段落"
	wantStartRune := int64(len([]rune("前导中文说明一二三四五六七八九十 ")))
	wantStartByte := int64(len("前导中文说明一二三四五六七八九十 "))

	// 1-byte reads force every 3-byte UTF-8 rune to split across chunk boundaries while overlap==0!
	for _, chunkSz := range []int{1, 2, 5, 16, ChunkBytes} {
		src := tinyChunkSource{data: []byte(text), chunkSize: chunkSz}
		gotHit, err := streamMatchPattern(ctx, src, "", "7", "")
		if err != nil {
			t.Fatalf("chunk=%d match '7': %v", chunkSz, err)
		}
		if gotHit.count != 1 || gotHit.startRune != wantStartRune || gotHit.endRune != wantStartRune+1 || gotHit.startByte != wantStartByte {
			t.Fatalf("chunk=%d unexpected match: got=%+v wantRune=%d wantByte=%d", chunkSz, gotHit, wantStartRune, wantStartByte)
		}
		gotMiss, err := streamMatchPattern(ctx, src, "", "z", "")
		if err != nil || gotMiss.count != 0 {
			t.Fatalf("chunk=%d miss 'z': got=%+v err=%v", chunkSz, gotMiss, err)
		}
	}
}

func TestB1R2SpanRedactUnder4MiBRequestSubBudgetAndSingleByteOriginal(t *testing.T) {
	s := retrievalStore(t)
	stopMaintenance(s)
	baseCtx := context.Background()

	op1 := operation("subbudget-c1")
	st1, err := s.StageForAsset(baseCtx, mustOpKeyB1(t, op1), "subbudget-item", 0, StringSource("项目记录编号 9 初始版本"), StringSource(`{"source":{"actor":"user"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(baseCtx, st1, "subbudget-item"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	w1 := AssetWrite{Meta: contract.AssetMeta{ID: "subbudget-item", Revision: 1, CreatedAt: now, UpdatedAt: now, Kind: domain.KindGeneral}, Payload: st1}
	if err := s.Publish(baseCtx, receipt(op1, w1), []AssetWrite{w1}); err != nil {
		t.Fatal(err)
	}

	op2 := operation("subbudget-u2")
	st2, err := s.StageForAsset(baseCtx, mustOpKeyB1(t, op2), "subbudget-item", 0, StringSource("项目记录编号 9 修订版本，附加标签 X"), StringSource(`{"source":{"actor":"user"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(baseCtx, st2, "subbudget-item"); err != nil {
		t.Fatal(err)
	}
	w2 := AssetWrite{Meta: contract.AssetMeta{ID: "subbudget-item", Revision: 2, CreatedAt: now, UpdatedAt: now, Kind: domain.KindGeneral}, ExpectedRevision: 1, KeepOriginal: true, Payload: st2}
	if err := s.Publish(baseCtx, receipt(op2, w2), []AssetWrite{w2}); err != nil {
		t.Fatal(err)
	}

	// Simulate ExecuteStream's exact 4 MiB sub-budget WITH 128 KiB already held by parsed request JSON!
	reqBudget, err := s.budget.Acquire(baseCtx, 4*1024*1024, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reqBudget()
	subWork, err := resourcebudget.New(4*1024*1024, 0)
	if err != nil {
		t.Fatal(err)
	}
	parsedHold, err := subWork.Acquire(baseCtx, 2*ChunkBytes, false)
	if err != nil {
		t.Fatal(err)
	}
	defer parsedHold()

	callCtx, cancel := context.WithTimeout(resourcebudget.WithContext(baseCtx, subWork), 2*time.Second)
	defer cancel()

	// Redact single-byte '9' (present 1x in original and 1x in current) and single-byte 'X' (0x in original)!
	rec, err := s.Purge(callCtx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "subbudget-span-op",
		Scope:             contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               "subbudget-item",
			ExpectedRevision: 2,
			Spans: []contract.PurgeSpan{
				{Selector: &domain.TextSelector{Prefix: "编号 ", Exact: "9", Suffix: " "}, Replacement: "[N]"},
				{Selector: &domain.TextSelector{Prefix: "标签 ", Exact: "X"}, Replacement: ""},
			},
		}},
	})
	if err != nil {
		t.Fatalf("span_redact under 4 MiB request sub-budget failed: %v", err)
	}
	// Exact client_operation_id replay returns same OperationID; conflicting spans return ErrPurgeConflict; execute+operation_id is rejected!
	replay, err := s.Purge(callCtx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "subbudget-span-op",
		Scope:             contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               "subbudget-item",
			ExpectedRevision: 2,
			Spans: []contract.PurgeSpan{
				{Selector: &domain.TextSelector{Prefix: "编号 ", Exact: "9", Suffix: " "}, Replacement: "[N]"},
				{Selector: &domain.TextSelector{Prefix: "标签 ", Exact: "X"}, Replacement: ""},
			},
		}},
	})
	if err != nil || replay.OperationID != rec.OperationID {
		t.Fatalf("expected direct Store.Purge client_operation_id replay, got %+v err=%v", replay, err)
	}
	if _, err := s.Purge(callCtx, contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "subbudget-span-op",
		Scope:             contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               "subbudget-item",
			ExpectedRevision: 3,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "修订版本"}, Replacement: "[M]"}},
		}},
	}); !errors.Is(err, contract.ErrPurgeConflict) {
		t.Fatalf("expected ErrPurgeConflict on mismatched spans, got %v", err)
	}
	if _, err := s.Purge(callCtx, contract.PurgeRequest{
		Action:      contract.PurgeActionExecute,
		OperationID: "disallowed-on-execute",
		Scope:       contract.PurgeScopeHistory,
		Targets:     []contract.PurgeTarget{{ID: "subbudget-item", ExpectedRevision: 3}},
	}); err == nil {
		t.Fatal("expected execute with operation_id to fail")
	}
}

func TestB1R2UnrelatedReceiptsRestoreInterruptedStageShapeGateMultiPurgeAndLeaseIsolation(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)

	if err := s.PublishAccess(ctx, AccessHeader{System: "sys-r2", Revision: 1}, 0); err != nil {
		t.Fatal(err)
	}
	authCtx, err := s.BeginAccess(ctx, "", contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.InitializeGeneration(authCtx, "space"); err != nil {
		t.Fatal(err)
	}

	// Create 3 assets: item-a, item-b, item-org
	for _, id := range []string{"item-a", "item-b", "item-org"} {
		op := operation("mk-" + id)
		st, sErr := s.StageForAsset(authCtx, mustOpKeyB1(t, op), id, 0, StringSource("content for "+id), StringSource(`{"source":{"actor":"user"}}`))
		if sErr != nil {
			t.Fatal(sErr)
		}
		if sErr := s.prepareLexical(authCtx, st, id); sErr != nil {
			t.Fatal(sErr)
		}
		now := time.Now().UTC()
		w := AssetWrite{Meta: contract.AssetMeta{ID: id, Revision: 1, CreatedAt: now, UpdatedAt: now, Kind: domain.KindGeneral}, DeferOrganization: true, Payload: st}
		if sErr := s.Publish(authCtx, receipt(op, w), []AssetWrite{w}); sErr != nil {
			t.Fatal(sErr)
		}
	}

	// Claim an organization lease on item-org BEFORE purging item-a / item-b!
	orgLease, err := s.ClaimOrganization(authCtx, "item-org", "req-org-1", 120)
	if err != nil || orgLease == nil {
		t.Fatalf("ClaimOrganization(item-org): %v %+v", err, orgLease)
	}

	// Record an unrelated failed batch receipt (Asset.ID == "")!
	failedOp := operation("unrelated-failed-batch")
	failedOp.Kind = "ownward_create_batch"
	if err := s.Publish(authCtx, contract.MutationReceipt{
		Operation: failedOp,
		Results:   []contract.MutationOutcome{{Error: "validation error on empty item"}},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Hold a delivery lease ONLY on item-a, then issue Purge(asset, item-a) followed by Purge(asset, item-b)!
	leaseA, err := acquireTestDelivery(authCtx, s, "item-a")
	if err != nil || !leaseA.OK {
		t.Fatalf("acquire delivery lease on item-a: %+v %v", leaseA, err)
	}

	recA, err := s.Purge(authCtx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "item-a", ExpectedRevision: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	recB, err := s.Purge(authCtx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "item-b", ExpectedRevision: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Unrelated failed batch receipt MUST NOT be marked Purged!
	gotFailed, found, err := s.MutationReceipt(authCtx, failedOp)
	if err != nil || !found || gotFailed.Results[0].Purged || gotFailed.Results[0].Error != "validation error on empty item" {
		t.Fatalf("unrelated failed receipt was corrupted by Purge: %+v found=%v err=%v", gotFailed, found, err)
	}

	// 2. Unrelated item-org organization lease MUST remain valid across Purge(item-a) & Purge(item-b) deletion_epoch advances!
	if err := s.CheckOrganizationExecution(WithOrganizationExecution(authCtx, "item-org", orgLease.Lease), "item-org"); err != nil {
		t.Fatalf("unrelated item-org organization lease was broken by deletion_epoch bump: %v", err)
	}

	// 3. Multi-operation head-of-line isolation: DrainMaintenance MUST complete recB even while recA is held by leaseA!
	drainTest(t, s)
	stA, err := s.Purge(authCtx, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: recA.OperationID})
	if err != nil || stA.State != "cleaning" {
		t.Fatalf("expected recA held in cleaning by leaseA, got %+v err=%v", stA, err)
	}
	stB, err := s.Purge(authCtx, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: recB.OperationID})
	if err != nil || stB.State != "completed" {
		t.Fatalf("recB was head-of-line blocked by recA's lease: got %+v err=%v", stB, err)
	}

	// 4. TryBeginShutdown MUST refuse while recA is still cleaning, then succeed once leaseA releases and recA completes!
	if ok, sErr := s.TryBeginShutdown(ctx); ok || !errors.Is(sErr, contract.ErrPurgeCleanupDeferred) {
		t.Fatalf("expected TryBeginShutdown to refuse while recA cleaning, got ok=%v err=%v", ok, sErr)
	}
	_, _ = s.HandleDeliveryLease(authCtx, contract.DeliveryLeaseRequest{Action: contract.DeliveryLeaseRelease, LeaseID: leaseA.LeaseID})
	drainTest(t, s)
	if ok, sErr := s.TryBeginShutdown(ctx); !ok || sErr != nil {
		t.Fatalf("expected TryBeginShutdown to succeed after recA completed, got ok=%v err=%v", ok, sErr)
	}
	if _, pErr := s.Purge(authCtx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeHistory,
		Targets: []contract.PurgeTarget{{ID: "item-org", ExpectedRevision: 1}},
	}); !errors.Is(pErr, ErrStoreShuttingDown) {
		t.Fatalf("expected new Purge after TryBeginShutdown to fail with ErrStoreShuttingDown, got %v", pErr)
	}

	// 5. F6: RestoreArchive resumes after early interrupted .restore-staging-* directory while still rejecting user files!
	srcOpts := deploymentOptions()
	srcOpts.Initialize = func(ctx context.Context, ds *Store, _ string) error {
		_, iErr := ds.OpenControlAuthority(ctx, testControlInitial("comp-r2", "kern-r2"))
		return iErr
	}
	srcDep, err := OpenDeployment(ctx, t.TempDir(), srcOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer srcDep.Close()
	putRetrievalAsset(t, srcDep, domain.Information{ID: "rest-1", Revision: 1, Content: "restore body"})
	req := contract.PurgeRequest{Action: contract.PurgeActionExecute, Scope: contract.PurgeScopeHistory, ClientOperationID: "before-backup", Targets: []contract.PurgeTarget{{ID: "rest-1", ExpectedRevision: 1}}}
	missingAction := req
	missingAction.Action = ""
	if _, err := srcDep.Purge(ctx, missingAction); err == nil {
		t.Fatal("missing action accepted")
	}
	prior, err := srcDep.Purge(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	drainTest(t, srcDep)
	zipPath := filepath.Join(t.TempDir(), "r2-backup.zip")
	if err := srcDep.ExportArchive(ctx, zipPath); err != nil {
		t.Fatal(err)
	}

	invalid := t.TempDir()
	_, invalidErr := RestoreArchiveWithOptions(ctx, zipPath, invalid, RestoreOptions{Options: Options{Budget: testCompatBudget(t)}, afterStagePrepared: func(_, dbpath string) error {
		db, err := sql.Open("sqlite", dbpath)
		if err != nil {
			return err
		}
		defer db.Close()
		_, err = db.Exec("DELETE FROM authority_header")
		return err
	}})
	if invalidErr == nil || !strings.Contains(invalidErr.Error(), "权威控制头") {
		t.Fatalf("missing authority accepted or wrong rejection: %v", invalidErr)
	}
	destWithStage := t.TempDir()
	var interruptedStageDir string
	_, crashErr := RestoreArchiveWithOptions(ctx, zipPath, destWithStage, RestoreOptions{
		Options: Options{Budget: testCompatBudget(t)},
		afterStagePrepared: func(stage, dbpath string) error {
			interruptedStageDir = stage
			if wErr := os.WriteFile(dbpath, []byte("partial"), 0o600); wErr != nil {
				return wErr
			}
			return errSimulatedRestoreCrash
		},
	})
	if !errors.Is(crashErr, errSimulatedRestoreCrash) || interruptedStageDir == "" {
		t.Fatalf("expected simulated early stage crash, got stage=%q err=%v", interruptedStageDir, crashErr)
	}
	if _, statErr := os.Stat(filepath.Join(destWithStage, "restore.json")); statErr != nil {
		t.Fatalf("expected restore.json committed before stage creation, got %v", statErr)
	}
	if _, err := RestoreArchive(ctx, zipPath, destWithStage, Options{Budget: testCompatBudget(t)}); err != nil {
		t.Fatalf("RestoreArchive failed to recover from journal-owned interrupted stage: %v", err)
	}
	if matches, _ := filepath.Glob(filepath.Join(destWithStage, ".restore-staging-*")); len(matches) != 0 {
		t.Fatalf("leftover .restore-staging-* survived successful RestoreArchive: %v", matches)
	}

	restored, err := OpenDeployment(ctx, destWithStage, srcOpts)
	if err != nil {
		t.Fatal(err)
	}
	again, err := restored.Purge(ctx, req)
	closeErr := restored.Close()
	if err != nil || closeErr != nil || !again.Terminal() || again.OperationID != prior.OperationID || len(again.Targets) != 1 || again.Targets[0].Status != "completed" {
		t.Fatalf("restored purge replay: %+v %v %v", again, err, closeErr)
	}
	destWithUserFile := t.TempDir()
	if err := os.WriteFile(filepath.Join(destWithUserFile, "notes.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreArchive(ctx, zipPath, destWithUserFile, Options{Budget: testCompatBudget(t)}); err == nil {
		t.Fatal("expected RestoreArchive to reject directory containing user file notes.txt")
	}
	if _, statErr := os.Stat(filepath.Join(destWithUserFile, "assets")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("rejected RestoreArchive polluted user directory with assets/: %v", statErr)
	}

	// 6. F7: Full table/column/PK/view shape gate rejects missing required column with zero disk mutation!
	shapeStore := retrievalStore(t)
	stopMaintenance(shapeStore)
	shapePath := shapeStore.path
	if _, err := shapeStore.writer.ExecContext(ctx, "ALTER TABLE purge_targets DROP COLUMN revision; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		t.Fatal(err)
	}
	if err := shapeStore.Close(); err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(shapePath)
	if err != nil {
		t.Fatal(err)
	}
	if reopened, rErr := Open(ctx, shapePath, Options{Budget: testCompatBudget(t), PauseMaintenance: true}); rErr == nil {
		_ = reopened.Close()
		t.Fatal("expected Open to reject store missing purge_targets.revision")
	}
	afterBytes, err := os.ReadFile(shapePath)
	if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("rejected Open modified database bytes on disk (before=%d after=%d)", len(beforeBytes), len(afterBytes))
	}
}

func TestB1R3BoundedStreamingSpanRedactOwnedRestoreAndPaginatedFinishPurge(t *testing.T) {
	ctx := context.Background()

	// 1. R2-1: 32 x 256 KiB (8 MiB > 4 MiB request budget) rune-range span_redact + asset_originals
	// runs strictly inside a 4 MiB budget with zero retained plaintext on byteSplice!
	const spanCount = 32
	const spanWidth = 256 * 1024
	var bodyBuilder strings.Builder
	bodyBuilder.Grow(spanCount*(spanWidth+16) + 32)
	spans := make([]contract.PurgeSpan, spanCount)
	curOffset := 0
	for i := 0; i < spanCount; i++ {
		anchor := "|anchor-" + strconv.Itoa(i+10) + "|"
		bodyBuilder.WriteString(anchor)
		curOffset += len(anchor)
		start := curOffset
		end := start + spanWidth
		ch := byte('a' + (i % 26))
		bodyBuilder.WriteString(strings.Repeat(string(ch), spanWidth))
		curOffset = end
		sCopy, eCopy := start, end
		spans[i] = contract.PurgeSpan{StartRune: &sCopy, EndRune: &eCopy, Replacement: "[REDACTED]"}
	}
	bodyBuilder.WriteString("|tail-marker|")
	largeBody := bodyBuilder.String()

	reqBudget, err := resourcebudget.New(4*resourcebudget.MiB, 0)
	if err != nil {
		t.Fatal(err)
	}
	bCtx := resourcebudget.WithContext(ctx, reqBudget)
	resolved, err := resolveSpanRedactSplices(bCtx, StringSource(largeBody), spans)
	if err != nil {
		t.Fatalf("resolveSpanRedactSplices failed on 32x256KiB spans under 4MiB budget: %v", err)
	}
	if len(resolved) != spanCount {
		t.Fatalf("expected %d splices, got %d", spanCount, len(resolved))
	}
	if used := reqBudget.Used(); used != 0 {
		t.Fatalf("expected all working buffers released after resolveSpanRedactSplices, used=%d", used)
	}

	// Store-level Purge(span_redact) with retained asset_originals (> 8 MiB original & current + 1.1 MiB metadata) under 4 MiB request sub-budget!
	s4 := retrievalStore(t)
	stopMaintenance(s4)
	auth4 := ctx
	now4 := time.Now().UTC()
	opCreate4 := operation("create-large-orig-1")
	stagedCreate4, err := s4.StageForAsset(auth4, mustOpKeyB1(t, opCreate4), "large-orig-1", 0, StringSource(largeBody), StringSource(`{"source":{"actor":"tester"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s4.prepareLexical(auth4, stagedCreate4, "large-orig-1"); err != nil {
		t.Fatal(err)
	}
	wCreate4 := AssetWrite{Meta: contract.AssetMeta{ID: "large-orig-1", Revision: 1, CreatedAt: now4, UpdatedAt: now4, Kind: domain.KindGeneral}, Payload: stagedCreate4}
	if err := s4.Publish(auth4, receipt(opCreate4, wCreate4), []AssetWrite{wCreate4}); err != nil {
		t.Fatal(err)
	}

	// Publish rev 2 keeping original (with identical 8-rune anchors around all 32 x 256 KiB spans, plus updated tail).
	updatedLargeBody := strings.TrimSuffix(largeBody, "|tail-marker|") + "|tail-marker-v2|"
	opUpd := operation("upd-large-orig-1")
	stagedUpd, err := s4.StageForAsset(auth4, mustOpKeyB1(t, opUpd), "large-orig-1", 0, StringSource(updatedLargeBody), StringSource(`{"contexts":[{"key":"topic","value":"`+strings.Repeat("m", 1100*1024)+`"}],"source":{"actor":"tester"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s4.prepareLexical(auth4, stagedUpd, "large-orig-1"); err != nil {
		t.Fatal(err)
	}
	wUpd4 := AssetWrite{
		Meta:             contract.AssetMeta{ID: "large-orig-1", Revision: 2, CreatedAt: now4, UpdatedAt: now4, Kind: domain.KindGeneral},
		Payload:          stagedUpd,
		ExpectedRevision: 1,
		KeepOriginal:     true,
	}
	if err := s4.Publish(auth4, receipt(opUpd, wUpd4), []AssetWrite{wUpd4}); err != nil {
		t.Fatal(err)
	}

	subBudget4, err := resourcebudget.New(4*resourcebudget.MiB, 0)
	if err != nil {
		t.Fatal(err)
	}
	purgeCtx4 := resourcebudget.WithContext(auth4, subBudget4)
	redactRec, err := s4.Purge(purgeCtx4, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{ID: "large-orig-1", ExpectedRevision: 2, Spans: spans}},
	})
	if err != nil {
		t.Fatalf("Purge(span_redact) on 8MiB body + 8MiB original + 1.1MiB metadata under 4MiB request budget failed: %v", err)
	}
	if redactRec.State != "cleaning" {
		t.Fatalf("expected cleaning state, got %+v", redactRec)
	}
	curRC, err := s4.OpenContentScope(ctx, "large-orig-1", 3, true)
	if err != nil {
		t.Fatal(err)
	}
	curAfter, err := io.ReadAll(curRC)
	_ = curRC.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(curAfter), "[REDACTED]") != spanCount || !strings.HasSuffix(string(curAfter), "|tail-marker-v2|") {
		t.Fatalf("unexpected redacted current body len=%d count=%d", len(curAfter), strings.Count(string(curAfter), "[REDACTED]"))
	}
	_, origRC, err := s4.OpenOriginalScope(ctx, "large-orig-1", false, true)
	if err != nil {
		t.Fatal(err)
	}
	origAfter, err := io.ReadAll(origRC)
	_ = origRC.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(origAfter), "[REDACTED]") != spanCount || !strings.HasSuffix(string(origAfter), "|tail-marker|") {
		t.Fatalf("unexpected redacted original body len=%d count=%d", len(origAfter), strings.Count(string(origAfter), "[REDACTED]"))
	}
	if used := subBudget4.Used(); used != 0 {
		t.Fatalf("expected 0 bytes retained in 4MiB request budget after Purge(span_redact), got %d", used)
	}

	// 2. R2-2: RestoreArchive ownership verification — never deletes unowned .restore-staging-* or unknown files!
	srcOpts := deploymentOptions()
	srcOpts.Initialize = func(ctx context.Context, ds *Store, _ string) error {
		_, iErr := ds.OpenControlAuthority(ctx, testControlInitial("comp-r3", "kern-r3"))
		return iErr
	}
	srcA, err := OpenDeployment(ctx, t.TempDir(), srcOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer srcA.Close()
	putRetrievalAsset(t, srcA, domain.Information{ID: "archive-a", Revision: 1, Content: "archive alpha"})
	zipA := filepath.Join(t.TempDir(), "backup-a.zip")
	if err := srcA.ExportArchive(ctx, zipA); err != nil {
		t.Fatal(err)
	}

	srcB, err := OpenDeployment(ctx, t.TempDir(), srcOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer srcB.Close()
	putRetrievalAsset(t, srcB, domain.Information{ID: "archive-b", Revision: 1, Content: "archive beta"})
	zipB := filepath.Join(t.TempDir(), "backup-b.zip")
	if err := srcB.ExportArchive(ctx, zipB); err != nil {
		t.Fatal(err)
	}

	for _, fileName := range []string{"notes.txt", "ownward.sqlite"} {
		destUnowned := t.TempDir()
		unownedDir := filepath.Join(destUnowned, ".restore-staging-not-owned")
		if err := os.Mkdir(unownedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		filePath := filepath.Join(unownedDir, fileName)
		if err := os.WriteFile(filePath, []byte("keep user content"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, rErr := RestoreArchive(ctx, zipA, destUnowned, Options{Budget: testCompatBudget(t)}); rErr == nil {
			t.Fatalf("expected RestoreArchive to reject unowned .restore-staging-not-owned/%s without restore.json", fileName)
		}
		gotBytes, rErr := os.ReadFile(filePath)
		if rErr != nil || string(gotBytes) != "keep user content" {
			t.Fatalf("unowned file %s was damaged or removed: err=%v content=%q", fileName, rErr, string(gotBytes))
		}
	}

	// Genuine crashed restore leaves restore.json + owned stage; wrong archive & injected unknown file are both rejected without deleting unknown file!
	destCrash := t.TempDir()
	var ownedStage string
	_, simErr := RestoreArchiveWithOptions(ctx, zipA, destCrash, RestoreOptions{
		Options: Options{Budget: testCompatBudget(t)},
		afterStagePrepared: func(stage, dbpath string) error {
			ownedStage = stage
			_ = os.WriteFile(dbpath, []byte("interrupted sqlite bytes"), 0o600)
			return errSimulatedRestoreCrash
		},
	})
	if !errors.Is(simErr, errSimulatedRestoreCrash) {
		t.Fatalf("expected simulated crash, got %v", simErr)
	}
	if _, mismatchErr := RestoreArchive(ctx, zipB, destCrash, Options{Budget: testCompatBudget(t)}); mismatchErr == nil {
		t.Fatal("expected RestoreArchive with mismatched archive zipB to fail")
	}
	injectedNote := filepath.Join(ownedStage, "notes.txt")
	if err := os.WriteFile(injectedNote, []byte("unexpected note inside stage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, unknownErr := RestoreArchive(ctx, zipA, destCrash, Options{Budget: testCompatBudget(t)}); unknownErr == nil {
		t.Fatal("expected RestoreArchive to refuse cleaning owned stage containing unknown file notes.txt")
	}
	if gotBytes, rErr := os.ReadFile(injectedNote); rErr != nil || string(gotBytes) != "unexpected note inside stage" {
		t.Fatalf("unknown file inside stage was removed: err=%v got=%q", rErr, string(gotBytes))
	}
	if err := os.Remove(injectedNote); err != nil {
		t.Fatal(err)
	}
	if _, resumeErr := RestoreArchive(ctx, zipA, destCrash, Options{Budget: testCompatBudget(t)}); resumeErr != nil {
		t.Fatalf("expected clean same-archive resume after removing unknown file, got %v", resumeErr)
	}

	// 3. R2-4 + paginated receipts: 40 lease-blocked cleaning operations + 50 ready cleaning operations (> 2 x 32 pages)
	// plus 200 operation_receipts (> 3 x 64 pages)!
	sPage := retrievalStore(t)
	stopMaintenance(sPage)
	authPage := ctx
	putRetrievalAsset(t, sPage, domain.Information{ID: "item-blocked", Revision: 1, Content: "blocked body"})
	putRetrievalAsset(t, sPage, domain.Information{ID: "item-ready", Revision: 1, Content: "ready body"})

	// Seed 200 operation_receipts across >3 keyset pages of 64.
	if err := sPage.write(authPage, func(tx *sql.Tx) error {
		for i := 0; i < 200; i++ {
			targetID := "item-other"
			errText := "keep unrelated error"
			if i == 150 {
				targetID = "item-ready"
				errText = "redact target error text"
			}
			enc, mErr := json.Marshal([]contract.MutationOutcome{{Asset: contract.AssetVersion{ID: targetID, Revision: 0}, Error: errText}})
			if mErr != nil {
				return mErr
			}
			opID := "rcpt-" + strconv.Itoa(1000+i)
			if _, e := tx.ExecContext(ctx, "INSERT INTO operation_receipts VALUES('local',?,?,1,'create',?,?)", contract.LocalPrincipal, opID, strings.Repeat("d", 64), enc); e != nil {
				return e
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	leaseBlocked, err := acquireTestDelivery(authPage, sPage, "item-blocked")
	if err != nil || !leaseBlocked.OK {
		t.Fatalf("acquire delivery lease on item-blocked: %+v %v", leaseBlocked, err)
	}

	blockedIDs := make([]string, 40)
	for i := 0; i < 40; i++ {
		rec, pErr := sPage.Purge(authPage, contract.PurgeRequest{
			Action:  contract.PurgeActionExecute,
			Scope:   contract.PurgeScopeHistory,
			Targets: []contract.PurgeTarget{{ID: "item-blocked", ExpectedRevision: 1}},
		})
		if pErr != nil {
			t.Fatal(pErr)
		}
		blockedIDs[i] = rec.OperationID
	}
	readyIDs := make([]string, 50)
	for i := 0; i < 50; i++ {
		rec, pErr := sPage.Purge(authPage, contract.PurgeRequest{
			Action:  contract.PurgeActionExecute,
			Scope:   contract.PurgeScopeHistory,
			Targets: []contract.PurgeTarget{{ID: "item-ready", ExpectedRevision: 1}},
		})
		if pErr != nil {
			t.Fatal(pErr)
		}
		readyIDs[i] = rec.OperationID
	}

	if err := sPage.DrainMaintenance(ctx); err != nil {
		t.Fatalf("DrainMaintenance failed across 90 paginated cleaning operations: %v", err)
	}

	var completedReady, stillCleaningBlocked int
	var targetRcptRaw, otherRcptRaw []byte
	if err := sPage.view(ctx, func(q queryer) error {
		if e := q.QueryRowContext(ctx, "SELECT count(*) FROM purge_operations o JOIN purge_targets t ON t.operation=o.id WHERE t.asset='item-ready' AND o.state='completed'").Scan(&completedReady); e != nil {
			return e
		}
		if e := q.QueryRowContext(ctx, "SELECT count(*) FROM purge_operations o JOIN purge_targets t ON t.operation=o.id WHERE t.asset='item-blocked' AND o.state='cleaning'").Scan(&stillCleaningBlocked); e != nil {
			return e
		}
		if e := q.QueryRowContext(ctx, "SELECT results FROM operation_receipts WHERE id='rcpt-1150'").Scan(&targetRcptRaw); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, "SELECT results FROM operation_receipts WHERE id='rcpt-1199'").Scan(&otherRcptRaw)
	}); err != nil {
		t.Fatal(err)
	}
	if completedReady != 50 || stillCleaningBlocked != 40 {
		t.Fatalf("expected 50 ready completed and 40 blocked still cleaning across keyset pages, got ready=%d blocked=%d", completedReady, stillCleaningBlocked)
	}
	if strings.Contains(string(targetRcptRaw), "redact target error text") || !strings.Contains(string(otherRcptRaw), "keep unrelated error") {
		t.Fatalf("paginated receipt tombstone mismatch: target=%s other=%s", string(targetRcptRaw), string(otherRcptRaw))
	}

	// Release lease and verify remaining 40 blocked operations complete cleanly across keyset batches!
	_, _ = sPage.HandleDeliveryLease(authPage, contract.DeliveryLeaseRequest{
		Action:  contract.DeliveryLeaseRelease,
		LeaseID: leaseBlocked.LeaseID,
	})
	if err := sPage.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	var remainingCleaning int
	if err := sPage.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT count(*) FROM purge_operations WHERE state='completed'").Scan(&completedReady)
	}); err != nil {
		t.Fatal(err)
	}
	if err := sPage.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT count(*) FROM purge_operations WHERE state='cleaning'").Scan(&remainingCleaning)
	}); err != nil {
		t.Fatal(err)
	}
	if remainingCleaning != 0 {
		t.Fatalf("expected 0 cleaning operations after lease release, got %d", remainingCleaning)
	}
}

func TestB1R4BoundedExplicitLinkStreamLongSelectorAndPaginatedQualifierCascade(t *testing.T) {
	// 1. R3-1: 70,000 explicit_relations rewritten and batch-staged into SQLite strictly under a 4 MiB request budget
	// with zero in-memory []ExplicitLink slice retention and budget.Used() == 0 on close.
	const linkCount = 70000
	const relJSON = `{"type":"related_to","target_id":"01a24ef5-c2be-7057-8622-ce7ef6392a7f"}`
	largeRelDetails := `{"explicit_relations":[` + strings.Repeat(relJSON+",", linkCount-1) + relJSON + `],"source":{"actor":"tester"}}`

	linkBudget, err := resourcebudget.New(4*resourcebudget.MiB, 0)
	if err != nil {
		t.Fatal(err)
	}
	linkCtx, linkCancel := context.WithTimeout(resourcebudget.WithContext(context.Background(), linkBudget), 120*time.Second)
	defer linkCancel()

	sLinks := retrievalStore(t)
	stopMaintenance(sLinks)
	doc, linkStream, err := RewriteDetailsStreamForSplices(
		linkCtx,
		sLinks.directory,
		linkBudget,
		"item-70k",
		StringSource("alpha omega"),
		StringSource("alpha omega"),
		strings.NewReader(largeRelDetails),
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("RewriteDetailsStreamForSplices on 70,000 relations under 4 MiB budget failed: %v", err)
	}
	if linkStream.Count() != linkCount {
		_ = doc.Close()
		_ = linkStream.Close()
		t.Fatalf("expected %d streamed links, got %d", linkCount, linkStream.Count())
	}
	if linkBudget.Used() > 4*resourcebudget.MiB {
		_ = doc.Close()
		_ = linkStream.Close()
		t.Fatalf("admitted budget exceeded 4 MiB: %d", linkBudget.Used())
	}

	opStage := operation("stage-70k")
	staged70k, err := sLinks.StageForAsset(linkCtx, mustOpKeyB1(t, opStage), "item-70k", 0, StringSource("alpha omega"), StringSource(`{"source":{}}`))
	if err != nil {
		_ = doc.Close()
		_ = linkStream.Close()
		t.Fatal(err)
	}
	if err := sLinks.StageLinksStream(linkCtx, staged70k, linkStream); err != nil {
		_ = doc.Close()
		_ = linkStream.Close()
		t.Fatalf("StageLinksStream on 70,000 links failed: %v", err)
	}
	if err := doc.Close(); err != nil {
		_ = linkStream.Close()
		t.Fatal(err)
	}
	if err := linkStream.Close(); err != nil {
		t.Fatal(err)
	}
	if used := linkBudget.Used(); used != 0 {
		t.Fatalf("expected 0 bytes retained in 4 MiB budget after closing doc and linkStream, got %d", used)
	}
	var stagedCount int
	var minOrd, maxOrd int64
	if err := sLinks.view(context.Background(), func(q queryer) error {
		return q.QueryRowContext(context.Background(), "SELECT count(*), min(ordinal), max(ordinal) FROM explicit_links WHERE payload=?", staged70k.ID).Scan(&stagedCount, &minOrd, &maxOrd)
	}); err != nil {
		t.Fatal(err)
	}
	if stagedCount != linkCount || minOrd != 0 || maxOrd != linkCount-1 {
		t.Fatalf("unexpected staged explicit_links rows: count=%d min=%d max=%d", stagedCount, minOrd, maxOrd)
	}
	_ = sLinks.Abandon(context.Background(), staged70k)

	// 2. R3-1 + R3-2 combined: Store.Purge(span_redact) under 4 MiB request budget on an asset with:
	//    - retained asset_originals,
	//    - 2,500 spilled explicit_relations (> 8 KiB buffer -> disk spill on BOTH current and original), AND
	//    - a >256 KiB (307,200-byte UTF-8) $self qualifies selector appearing TWICE in the body so minimal
	//      prefix/suffix disambiguation (k > 0) AND rune-offset shift both run without any 256 KiB cap!
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)
	putRetrievalAsset(t, s, domain.Information{ID: "peer-target", Revision: 1, Content: "peer target body"})

	longExact := strings.Repeat("说a", 102400) // 409,600 bytes (> 256 KiB), 204,800 runes!
	origBody := "前导 1234 标记 <first>" + longExact + "</first> 分隔 <second>" + longExact + "</second> 尾v1"
	curBody := "前导 1234 标记 <first>" + longExact + "</first> 分隔 <second>" + longExact + "</second> 尾v2"
	secondMarker := "<second>"
	secByteIdx := strings.Index(origBody, secondMarker) + len(secondMarker)
	secStartRune := int64(utf8.RuneCountInString(origBody[:secByteIdx]))
	secEndRune := secStartRune + int64(utf8.RuneCountInString(longExact))

	// Direct check: ExtractMinimalSelector and streamMatchPattern handle >256 KiB exact cleanly.
	checkBudget, err := resourcebudget.New(4*resourcebudget.MiB, 0)
	if err != nil {
		t.Fatal(err)
	}
	checkCtx := resourcebudget.WithContext(ctx, checkBudget)
	extractedSel, err := ExtractMinimalSelector(checkCtx, StringSource(curBody), secStartRune, secEndRune)
	if err != nil {
		t.Fatalf("ExtractMinimalSelector failed on >256 KiB selector: %v", err)
	}
	if extractedSel.Exact != longExact || extractedSel.Prefix == "" {
		t.Fatalf("expected disambiguated >256 KiB selector, got exactLen=%d prefix=%q suffix=%q", len(extractedSel.Exact), extractedSel.Prefix, extractedSel.Suffix)
	}
	matchedLong, err := streamMatchPattern(checkCtx, StringSource(curBody), extractedSel.Prefix, extractedSel.Exact, extractedSel.Suffix)
	if err != nil || matchedLong.count != 1 || matchedLong.startRune != secStartRune || matchedLong.endRune != secEndRune {
		t.Fatalf("streamMatchPattern failed on >256 KiB pattern: got=%+v err=%v", matchedLong, err)
	}
	if used := checkBudget.Used(); used != 0 {
		t.Fatalf("budget leaked after ExtractMinimalSelector/streamMatchPattern: %d", used)
	}

	const spilledLinks = 2500
	var detBuilder strings.Builder
	detBuilder.WriteString(`{"explicit_relations":[`)
	for i := 0; i < spilledLinks; i++ {
		if i > 0 {
			detBuilder.WriteByte(',')
		}
		detBuilder.WriteString(`{"type":"related_to","target_id":"peer-target"}`)
	}
	detBuilder.WriteString(`,{"type":"qualifies","target_id":"$self","selector":{"exact":`)
	encExact, _ := json.Marshal(longExact)
	detBuilder.Write(encExact)
	detBuilder.WriteString(`,"prefix":"<second>","suffix":"</second>"}}],"source":{"actor":"tester"}}`)
	fullDetails := detBuilder.String()

	createdAtLong := time.Now().UTC()
	stageAndPublishWithSpilledLinks := func(opName string, rev, expectedRev uint64, keepOrig bool, bodyText string) {
		op := operation(opName)
		st, sErr := s.StageForAsset(ctx, mustOpKeyB1(t, op), "long-sel-doc", 0, StringSource(bodyText), StringSource(fullDetails))
		if sErr != nil {
			t.Fatal(sErr)
		}
		ls, sErr := NewExplicitLinkStream(ctx, s.directory, nil)
		if sErr != nil {
			t.Fatal(sErr)
		}
		for i := int64(0); i < spilledLinks; i++ {
			if sErr := ls.Append(ctx, ExplicitLink{Ordinal: i, Target: "peer-target", Type: "related_to"}); sErr != nil {
				_ = ls.Close()
				t.Fatal(sErr)
			}
		}
		if sErr := ls.Append(ctx, ExplicitLink{
			Ordinal:   spilledLinks,
			Target:    "long-sel-doc",
			Type:      "qualifies",
			Qualifies: true,
			StartRune: secStartRune,
			EndRune:   secEndRune,
		}); sErr != nil {
			_ = ls.Close()
			t.Fatal(sErr)
		}
		if sErr := s.StageLinksStream(ctx, st, ls); sErr != nil {
			_ = ls.Close()
			t.Fatal(sErr)
		}
		_ = ls.Close()
		if sErr := s.prepareLexical(ctx, st, "long-sel-doc"); sErr != nil {
			t.Fatal(sErr)
		}
		now := time.Now().UTC()
		if sErr := s.Publish(ctx, receipt(op, AssetWrite{Meta: contract.AssetMeta{ID: "long-sel-doc", Revision: rev}}), []AssetWrite{{
			Meta:             contract.AssetMeta{ID: "long-sel-doc", Revision: rev, CreatedAt: createdAtLong, UpdatedAt: now, Kind: domain.KindGeneral},
			Payload:          st,
			ExpectedRevision: expectedRev,
			KeepOriginal:     keepOrig,
		}}); sErr != nil {
			t.Fatal(sErr)
		}
	}
	stageAndPublishWithSpilledLinks("create-long-sel", 1, 0, false, origBody)
	stageAndPublishWithSpilledLinks("update-long-sel", 2, 1, true, curBody)

	purgeBudget, err := resourcebudget.New(4*resourcebudget.MiB, 0)
	if err != nil {
		t.Fatal(err)
	}
	purgeCtx := resourcebudget.WithContext(ctx, purgeBudget)
	if _, err := s.Purge(purgeCtx, contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               "long-sel-doc",
			ExpectedRevision: 2,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "1234"}, Replacement: "[X]"}},
		}},
	}); err != nil {
		t.Fatalf("Purge(span_redact) failed when surviving relation had 409,600-byte selector + 2,500 spilled links: %v", err)
	}
	if used := purgeBudget.Used(); used != 0 {
		t.Fatalf("expected 0 bytes retained in 4 MiB request budget after Purge, got %d", used)
	}

	// Verify shifted rune span (-1 rune from "1234" -> "[X]") and preserved 409,600-byte selector on BOTH current and original!
	wantStartRune := secStartRune - 1
	wantEndRune := secEndRune - 1
	var curLinkCount, origLinkCount int
	var gotStartRune, gotEndRune int64
	if err := s.view(ctx, func(q queryer) error {
		var curPay, origPay string
		if e := q.QueryRowContext(ctx, "SELECT payload FROM assets WHERE id='long-sel-doc'").Scan(&curPay); e != nil {
			return e
		}
		if e := q.QueryRowContext(ctx, "SELECT payload FROM asset_originals WHERE asset='long-sel-doc'").Scan(&origPay); e != nil {
			return e
		}
		if e := q.QueryRowContext(ctx, "SELECT count(*) FROM explicit_links WHERE payload=?", curPay).Scan(&curLinkCount); e != nil {
			return e
		}
		if e := q.QueryRowContext(ctx, "SELECT count(*) FROM explicit_links WHERE payload=?", origPay).Scan(&origLinkCount); e != nil {
			return e
		}
		return q.QueryRowContext(ctx, "SELECT start_rune,end_rune FROM explicit_links WHERE payload=? AND ordinal=?", curPay, spilledLinks).Scan(&gotStartRune, &gotEndRune)
	}); err != nil {
		t.Fatal(err)
	}
	if curLinkCount != spilledLinks+1 || origLinkCount != spilledLinks+1 || gotStartRune != wantStartRune || gotEndRune != wantEndRune {
		t.Fatalf("unexpected link counts/shifted runes: cur=%d orig=%d start=%d/%d end=%d/%d", curLinkCount, origLinkCount, gotStartRune, wantStartRune, gotEndRune, wantEndRune)
	}
	for _, checkOrig := range []bool{false, true} {
		var detRC io.ReadCloser
		if checkOrig {
			_, detRC, err = s.OpenOriginalScope(ctx, "long-sel-doc", true, true)
		} else {
			detRC, err = s.OpenDetailsScope(ctx, "long-sel-doc", 3, true)
		}
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			Relations []domain.ExplicitRelation `json:"explicit_relations"`
		}
		decErr := json.NewDecoder(detRC).Decode(&parsed)
		_ = detRC.Close()
		if decErr != nil {
			t.Fatalf("orig=%v decode rewritten details: %v", checkOrig, decErr)
		}
		if len(parsed.Relations) != spilledLinks+1 || parsed.Relations[spilledLinks].Selector == nil || parsed.Relations[spilledLinks].Selector.Exact != longExact {
			t.Fatalf("orig=%v surviving 409,600-byte selector corrupted: count=%d", checkOrig, len(parsed.Relations))
		}
	}

	// All 200 current qualifications change on remove/restore; after an update,
	// discarding the old payload must leave the clean current targets alone.
	const qualTargets = 200
	for i := 0; i < qualTargets; i++ {
		putRetrievalAsset(t, s, domain.Information{ID: "qtgt-" + strconv.Itoa(1000+i), Revision: 1, Content: "qualified target"})
	}
	opQ1 := operation("qual-holder-1")
	stQ1, err := s.StageForAsset(ctx, mustOpKeyB1(t, opQ1), "qual-holder", 0, StringSource("holder v1"), StringSource(`{"source":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	qls1, err := NewExplicitLinkStream(ctx, s.directory, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < qualTargets; i++ {
		if err := qls1.Append(ctx, ExplicitLink{Ordinal: int64(i), Target: "qtgt-" + strconv.Itoa(1000+i), Type: "qualifies", Qualifies: true}); err != nil {
			_ = qls1.Close()
			t.Fatal(err)
		}
	}
	if err := s.StageLinksStream(ctx, stQ1, qls1); err != nil {
		_ = qls1.Close()
		t.Fatal(err)
	}
	_ = qls1.Close()
	if err := s.prepareLexical(ctx, stQ1, "qual-holder"); err != nil {
		t.Fatal(err)
	}
	nowQ := time.Now().UTC()
	if err := s.Publish(ctx, receipt(opQ1, AssetWrite{Meta: contract.AssetMeta{ID: "qual-holder", Revision: 1}}), []AssetWrite{{
		Meta:    contract.AssetMeta{ID: "qual-holder", Revision: 1, CreatedAt: nowQ, UpdatedAt: nowQ, Kind: domain.KindGeneral},
		Payload: stQ1,
	}}); err != nil {
		t.Fatal(err)
	}
	// Retain the old version before removing only historical qualification edges.
	remRes, err := s.Curate(ctx, contract.CurateRequest{Action: contract.CurateActionRemove, Targets: []contract.CurateTarget{{ID: "qual-holder", ExpectedRevision: 1}}})
	if err != nil || len(remRes.Results) != 1 || remRes.Results[0].ArchiveOp == "" {
		t.Fatalf("Curate(remove) across 200 paginated qualifies targets failed: res=%+v err=%v", remRes, err)
	}
	if _, err := s.Curate(ctx, contract.CurateRequest{Action: contract.CurateActionRestore, Targets: []contract.CurateTarget{{ID: "qual-holder", ExpectedRevision: 1, ExpectedArchiveOp: remRes.Results[0].ArchiveOp}}}); err != nil {
		t.Fatal(err)
	}
	opQ2 := operation("qual-holder-2")
	stQ2, err := s.StageForAsset(ctx, mustOpKeyB1(t, opQ2), "qual-holder", 0, StringSource("holder v2 no qualifiers"), StringSource(`{"source":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, stQ2, "qual-holder"); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, receipt(opQ2, AssetWrite{Meta: contract.AssetMeta{ID: "qual-holder", Revision: 2}}), []AssetWrite{{
		Meta:             contract.AssetMeta{ID: "qual-holder", Revision: 2, CreatedAt: nowQ, UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral},
		Payload:          stQ2,
		ExpectedRevision: 1,
		KeepOriginal:     true,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Purge(ctx, contract.PurgeRequest{Action: contract.PurgeActionExecute, Scope: contract.PurgeScopeHistory, Targets: []contract.PurgeTarget{{ID: "qual-holder", ExpectedRevision: 2}}}); err != nil {
		t.Fatalf("Purge(history) across 200 paginated historical-only qualifies targets failed: %v", err)
	}
	var cleanTargets int
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT count(*) FROM source_epochs WHERE id LIKE 'qtgt-%' AND revision = 5").Scan(&cleanTargets)
	}); err != nil {
		t.Fatal(err)
	}
	if cleanTargets != qualTargets {
		t.Fatalf("expected all %d current targets to keep their post-update epoch, got %d", qualTargets, cleanTargets)
	}
}

func TestB1R5DatabasePayloadSetPurgeExponentialSelectorAndFirstJournalRecovery(t *testing.T) {
	ctx := context.Background()

	// 1. R4-1: 40,000 abandoned payloads (< 64 MiB reclaim_bytes threshold) across history, span_redact, and asset scopes
	// plus full DrainMaintenance zeroing reclaim_bytes.
	s := retrievalStore(t)
	stopMaintenance(s)
	putRetrievalAsset(t, s, domain.Information{ID: "peer-q", Revision: 1, Content: "peer target"})

	created40k := time.Now().UTC()
	op1 := operation("c-item-40k")
	st1, err := s.StageForAsset(ctx, mustOpKeyB1(t, op1), "item-40k", 0, StringSource("initial body"), StringSource(`{"explicit_relations":[{"type":"qualifies","target_id":"peer-q"}],"source":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, st1, ExplicitLink{Ordinal: 0, Target: "peer-q", Type: "qualifies", Qualifies: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, st1, "item-40k"); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, receipt(op1, AssetWrite{Meta: contract.AssetMeta{ID: "item-40k", Revision: 1}}), []AssetWrite{{
		Meta:    contract.AssetMeta{ID: "item-40k", Revision: 1, CreatedAt: created40k, UpdatedAt: created40k, Kind: domain.KindGeneral},
		Payload: st1,
	}}); err != nil {
		t.Fatal(err)
	}

	op2 := operation("u-item-40k")
	st2, err := s.StageForAsset(ctx, mustOpKeyB1(t, op2), "item-40k", 0, StringSource("alpha 1234 omega"), StringSource(`{"explicit_relations":[{"type":"qualifies","target_id":"peer-q"}],"source":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(ctx, st2, ExplicitLink{Ordinal: 0, Target: "peer-q", Type: "qualifies", Qualifies: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.prepareLexical(ctx, st2, "item-40k"); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, receipt(op2, AssetWrite{Meta: contract.AssetMeta{ID: "item-40k", Revision: 2}}), []AssetWrite{{
		Meta:             contract.AssetMeta{ID: "item-40k", Revision: 2, CreatedAt: created40k, UpdatedAt: time.Now().UTC(), Kind: domain.KindGeneral},
		Payload:          st2,
		ExpectedRevision: 1,
		KeepOriginal:     true,
	}}); err != nil {
		t.Fatal(err)
	}

	seedAbandonedBatch := func(store *Store, prefix string, count int) {
		if err := store.write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<?)
INSERT INTO payloads(id,operation,state,asset_id,source_epoch,content_bytes,details_bytes,digest)
SELECT printf('%s-%08d',?,i),'["system","principal","cancelled-update"]','ready','item-40k',1,1,2,'ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb' FROM seq;`, count, prefix)
			if e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "INSERT INTO content_chunks(payload,part,ordinal,bytes) SELECT id,0,0,X'61' FROM payloads WHERE id LIKE ?", prefix+"-%"); e != nil {
				return e
			}
			if _, e := tx.ExecContext(ctx, "INSERT INTO content_chunks(payload,part,ordinal,bytes) SELECT id,1,0,X'7B7D' FROM payloads WHERE id LIKE ?", prefix+"-%"); e != nil {
				return e
			}
			_, e = tx.ExecContext(ctx, "INSERT INTO reclaim_jobs(payload,reason,asset_id,created_del_epoch) SELECT id,'abandoned','item-40k',0 FROM payloads WHERE id LIKE ?", prefix+"-%")
			return e
		}); err != nil {
			t.Fatal(err)
		}
	}

	seedAbandonedBatch(s, "ab1", 40000)
	storePath := s.path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, storePath, Options{Budget: testCompatBudget(t), PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()

	if _, err := s.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeHistory,
		Targets: []contract.PurgeTarget{{ID: "item-40k", ExpectedRevision: 2}},
	}); err != nil {
		t.Fatalf("Purge(history) failed over 40,000 abandoned payloads: %v", err)
	}

	seedAbandonedBatch(s, "ab2", 40000)
	if _, err := s.Purge(ctx, contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               "item-40k",
			ExpectedRevision: 2,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "1234"}, Replacement: "[X]"}},
		}},
	}); err != nil {
		t.Fatalf("Purge(span_redact) failed over >40,000 abandoned payloads: %v", err)
	}

	seedAbandonedBatch(s, "ab3", 40000)
	if _, err := s.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "item-40k", ExpectedRevision: 3}},
	}); err != nil {
		t.Fatalf("Purge(asset) failed over >40,000 abandoned payloads: %v", err)
	}
	var totalScrubQueued int
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT count(*) FROM scrub_payloads").Scan(&totalScrubQueued)
	}); err != nil {
		t.Fatal(err)
	}
	if totalScrubQueued < 120000 {
		t.Fatalf("expected >= 120,000 payloads queued in scrub_payloads across 3 purges, got %d", totalScrubQueued)
	}
	_ = s.Close()
	s = nil

	// Verify DrainMaintenance zeroes reclaim_bytes cleanly on abandoned payloads scrubbed via Purge!
	sDrain := retrievalStore(t)
	stopMaintenance(sDrain)
	putRetrievalAsset(t, sDrain, domain.Information{ID: "item-40k", Revision: 1, Content: "drain check"})
	seedAbandonedBatch(sDrain, "abd", 200)
	if _, err := sDrain.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "item-40k", ExpectedRevision: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := sDrain.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	var reclaimAfter int64
	if err := sDrain.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT value FROM store_meta WHERE key='reclaim_bytes'").Scan(&reclaimAfter)
	}); err != nil {
		t.Fatal(err)
	}
	if reclaimAfter != 0 {
		t.Fatalf("expected reclaim_bytes == 0 after DrainMaintenance, got %d", reclaimAfter)
	}

	// 2. R4-2: 1,200-rune shared surrounding context (> 256 runes!) — both verbatim preservation of accepted
	// selector AND exponential UTF-8 byte-window re-extraction when an edit modifies inside the long prefix!
	sameBefore := strings.Repeat("甲", 1200)
	sameAfter := strings.Repeat("乙", 1200)
	oldLongCtxBody := "A1234" + sameBefore + "quote" + sameAfter + "B9999" + sameBefore + "quote" + sameAfter + " tail 5678 end"
	firstStartRune := int64(utf8.RuneCountInString("A1234" + sameBefore))
	firstEndRune := firstStartRune + int64(len("quote"))

	minSel, err := ExtractMinimalSelector(ctx, StringSource(oldLongCtxBody), firstStartRune, firstEndRune)
	if err != nil {
		t.Fatalf("ExtractMinimalSelector failed on 1,200-rune shared context: %v", err)
	}
	if minSel.Exact != "quote" || !strings.Contains(minSel.Prefix, "A1234") {
		t.Fatalf("expected >1,200-rune disambiguating prefix containing A1234, got prefixLen=%d", len(minSel.Prefix))
	}

	acceptedPref := "A1234" + sameBefore
	encPref, _ := json.Marshal(acceptedPref)
	longCtxDetails := `{"explicit_relations":[{"type":"qualifies","target_id":"$self","selector":{"exact":"quote","prefix":` + string(encPref) + `}}],"source":{}}`

	// Case 2A: Edit distant "5678" -> "[T]": accepted 1,205-rune prefix must be preserved verbatim!
	spDistant, err := resolveSpanRedactSplices(ctx, StringSource(oldLongCtxBody), []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "5678"}, Replacement: "[T]"}})
	if err != nil {
		t.Fatal(err)
	}
	newDistantSrc := splicedContentSource{base: StringSource(oldLongCtxBody), splices: spDistant}
	docA, lsA, err := RewriteDetailsStreamForSplices(ctx, t.TempDir(), nil, "self-1", StringSource(oldLongCtxBody), newDistantSrc, strings.NewReader(longCtxDetails), spDistant, true)
	if err != nil {
		t.Fatalf("RewriteDetailsStreamForSplices failed preserving 1,205-rune selector: %v", err)
	}
	var parsedA struct {
		Relations []domain.ExplicitRelation `json:"explicit_relations"`
	}
	if err := json.NewDecoder(docA.Root().Raw()).Decode(&parsedA); err != nil {
		_ = docA.Close()
		_ = lsA.Close()
		t.Fatal(err)
	}
	_ = docA.Close()
	_ = lsA.Close()
	if len(parsedA.Relations) != 1 || parsedA.Relations[0].Selector == nil || parsedA.Relations[0].Selector.Prefix != acceptedPref {
		t.Fatalf("expected verbatim preservation of accepted 1,205-rune prefix")
	}

	// Case 2B: Edit "1234" -> "[P]" INSIDE the 1,205-rune prefix: exponential UTF-8 window expansion must re-extract!
	spInPrefix, err := resolveSpanRedactSplices(ctx, StringSource(oldLongCtxBody), []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "1234"}, Replacement: "[P]"}})
	if err != nil {
		t.Fatal(err)
	}
	newInPrefixSrc := splicedContentSource{base: StringSource(oldLongCtxBody), splices: spInPrefix}
	docB, lsB, err := RewriteDetailsStreamForSplices(ctx, t.TempDir(), nil, "self-1", StringSource(oldLongCtxBody), newInPrefixSrc, strings.NewReader(longCtxDetails), spInPrefix, true)
	if err != nil {
		t.Fatalf("RewriteDetailsStreamForSplices failed re-extracting >1,200-rune edited-prefix selector: %v", err)
	}
	var parsedB struct {
		Relations []domain.ExplicitRelation `json:"explicit_relations"`
	}
	if err := json.NewDecoder(docB.Root().Raw()).Decode(&parsedB); err != nil {
		_ = docB.Close()
		_ = lsB.Close()
		t.Fatal(err)
	}
	_ = docB.Close()
	_ = lsB.Close()
	if len(parsedB.Relations) != 1 || parsedB.Relations[0].Selector == nil || !strings.Contains(parsedB.Relations[0].Selector.Prefix, "A[P]") {
		t.Fatalf("expected exponential re-extraction to capture 'A[P]' across 1,200 shared runes, got %+v", parsedB.Relations)
	}

	// 3. R4-3: First restore.json & .init.json unpublished .storage-*.tmp recovery + strict content verification!
	depOpts := deploymentOptions()
	depOpts.Initialize = func(ctx context.Context, ds *Store, _ string) error {
		_, e := ds.OpenControlAuthority(ctx, testControlInitial("comp-r5", "kern-r5"))
		return e
	}
	depA, err := OpenDeployment(ctx, t.TempDir(), depOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer depA.Close()
	putRetrievalAsset(t, depA, domain.Information{ID: "sample-a", Revision: 1, Content: "alpha"})
	zipA := filepath.Join(t.TempDir(), "r5-a.zip")
	if err := depA.ExportArchive(ctx, zipA); err != nil {
		t.Fatal(err)
	}
	metaA, _, err := readArchiveManifest(zipA)
	if err != nil {
		t.Fatal(err)
	}

	depB, err := OpenDeployment(ctx, t.TempDir(), depOpts)
	if err != nil {
		t.Fatal(err)
	}
	defer depB.Close()
	putRetrievalAsset(t, depB, domain.Information{ID: "sample-b", Revision: 1, Content: "beta"})
	zipB := filepath.Join(t.TempDir(), "r5-b.zip")
	if err := depB.ExportArchive(ctx, zipB); err != nil {
		t.Fatal(err)
	}

	// 3A: Unpublished first restore.json (.storage-123456.tmp written & synced before replaceDurable).
	destFirst := t.TempDir()
	if err := os.Mkdir(filepath.Join(destFirst, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destFirst, "assets", ".ownward.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	nonceFirst, err := newInstanceID()
	if err != nil {
		t.Fatal(err)
	}
	rawJournalA, err := json.Marshal(restoreJournal{Archive: metaA, Stage: ".restore-staging-" + nonceFirst})
	if err != nil {
		t.Fatal(err)
	}
	tmpJournalA := filepath.Join(destFirst, ".storage-123456.tmp")
	if err := os.WriteFile(tmpJournalA, rawJournalA, 0o600); err != nil {
		t.Fatal(err)
	}
	if ins, iErr := InspectDeployment(ctx, destFirst); iErr != nil || ins.Kind != DeploymentPendingRestore {
		t.Fatalf("expected InspectDeployment=DeploymentPendingRestore on unpublished first restore.json, got %+v err=%v", ins, iErr)
	}
	if opened, oErr := OpenDeployment(ctx, destFirst, depOpts); oErr == nil {
		_ = opened.Close()
		t.Fatal("expected OpenDeployment to block while unpublished first restore.json is pending")
	}
	if _, bErr := RestoreArchive(ctx, zipB, destFirst, Options{Budget: testCompatBudget(t)}); bErr == nil {
		t.Fatal("expected mismatched backup zipB to be rejected against unpublished journal for metaA")
	}
	if _, rErr := RestoreArchive(ctx, zipA, destFirst, Options{Budget: testCompatBudget(t)}); rErr != nil {
		t.Fatalf("same-backup retry failed on unpublished first restore.json: %v", rErr)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(destFirst, ".storage-*.tmp")); len(leftovers) != 0 {
		t.Fatalf("leftover .storage-*.tmp after successful restore: %v", leftovers)
	}

	// 3B: Unverified / user .storage-user.tmp rejected & untouched BOTH without restore.json and alongside restore.json!
	destUserTmp := t.TempDir()
	userTmpPath := filepath.Join(destUserTmp, ".storage-user.tmp")
	if err := os.WriteFile(userTmpPath, []byte(`{"custom":"keep"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, uErr := RestoreArchive(ctx, zipA, destUserTmp, Options{Budget: testCompatBudget(t)}); uErr == nil {
		t.Fatal("expected unverified .storage-user.tmp without restore.json to be rejected")
	}
	if _, stErr := os.Stat(filepath.Join(destUserTmp, "assets")); !errors.Is(stErr, os.ErrNotExist) {
		t.Fatalf("rejected restore polluted user dir containing .storage-user.tmp: %v", stErr)
	}
	if got, rErr := os.ReadFile(userTmpPath); rErr != nil || string(got) != `{"custom":"keep"}` {
		t.Fatalf("user .storage-user.tmp was altered: got=%q err=%v", string(got), rErr)
	}

	destMixedTmp := t.TempDir()
	if err := writeDurableJSON(filepath.Join(destMixedTmp, "restore.json"), restoreJournal{Archive: metaA}); err != nil {
		t.Fatal(err)
	}
	mixedTmpPath := filepath.Join(destMixedTmp, ".storage-unknown.tmp")
	if err := os.WriteFile(mixedTmpPath, []byte(`{"custom":"keep2"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, mErr := RestoreArchive(ctx, zipA, destMixedTmp, Options{Budget: testCompatBudget(t)}); mErr == nil {
		t.Fatal("expected unverified .storage-unknown.tmp alongside restore.json to be rejected")
	}
	if got, rErr := os.ReadFile(mixedTmpPath); rErr != nil || string(got) != `{"custom":"keep2"}` {
		t.Fatalf("unverified .storage-unknown.tmp alongside restore.json was altered: got=%q err=%v", string(got), rErr)
	}

	// 3C: Unpublished first .init.json (.storage-init.tmp before replaceDurable) recovered cleanly by OpenDeployment!
	destInit := t.TempDir()
	if err := os.Mkdir(filepath.Join(destInit, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destInit, "assets", ".ownward.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	initStoreID, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	rawInit, err := json.Marshal(deploymentInitState{ID: initStoreID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destInit, ".storage-init.tmp"), rawInit, 0o600); err != nil {
		t.Fatal(err)
	}
	if ins, iErr := InspectDeployment(ctx, destInit); iErr != nil || !ins.HasUnfinishedInit {
		t.Fatalf("expected InspectDeployment HasUnfinishedInit on unpublished .init.json, got %+v err=%v", ins, iErr)
	}
	recoveredDep, err := OpenDeployment(ctx, destInit, depOpts)
	if err != nil {
		t.Fatalf("OpenDeployment failed to recover unpublished first .init.json: %v", err)
	}
	_ = recoveredDep.Close()
	if leftovers, _ := filepath.Glob(filepath.Join(destInit, ".storage-*.tmp")); len(leftovers) != 0 {
		t.Fatalf("leftover .storage-*.tmp after OpenDeployment recovery: %v", leftovers)
	}

	// 3D: Published .init.json with interrupted writeDurableJSON(assets/manifest.json) / storage.json temps
	// recovers cleanly, while unknown file alongside .init.json preserves .init.json and refuses overwrite!
	destMidInit := t.TempDir()
	midID, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(filepath.Join(destMidInit, ".init.json"), deploymentInitState{ID: midID}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(destMidInit, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	rawManifestTmp, _ := json.Marshal(storagePointer{Format: ActiveMarkerFormat, ID: midID})
	rawPointerTmp, _ := json.Marshal(storagePointer{Format: storageFormat, ID: midID})
	if err := os.WriteFile(filepath.Join(destMidInit, "assets", ".storage-manifest.tmp"), rawManifestTmp, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destMidInit, ".storage-pointer.tmp"), rawPointerTmp, 0o600); err != nil {
		t.Fatal(err)
	}
	midDep, err := OpenDeployment(ctx, destMidInit, depOpts)
	if err != nil {
		t.Fatalf("OpenDeployment failed to clean verified mid-init temps: %v", err)
	}
	_ = midDep.Close()

	destDirtyInit := t.TempDir()
	dirtyID, _ := newID()
	if err := writeDurableJSON(filepath.Join(destDirtyInit, ".init.json"), deploymentInitState{ID: dirtyID}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destDirtyInit, ".storage-unknown.tmp"), []byte(`{"custom":"keep3"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, dErr := OpenDeployment(ctx, destDirtyInit, depOpts); dErr == nil {
		t.Fatal("expected OpenDeployment to reject unknown file alongside .init.json")
	}
	if _, stErr := os.Stat(filepath.Join(destDirtyInit, ".init.json")); stErr != nil {
		t.Fatalf("expected .init.json to be preserved when unknown file blocked cleanup: %v", stErr)
	}

	// 1B: In-flight ready/staging payload (not yet in reclaim_jobs) is enrolled by Purge(span_redact)
	// and blocked from Publish even with stagedEpoch == 0!
	sInflight := retrievalStore(t)
	stopMaintenance(sInflight)
	tInf := time.Now().UTC()
	opInf1 := operation("inflight-create")
	stInf1, err := sInflight.StageForAsset(ctx, mustOpKeyB1(t, opInf1), "inflight-doc", 0, StringSource("prefix token999 suffix"), StringSource(`{"source":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := sInflight.prepareLexical(ctx, stInf1, "inflight-doc"); err != nil {
		t.Fatal(err)
	}
	if err := sInflight.Publish(ctx, receipt(opInf1, AssetWrite{Meta: contract.AssetMeta{ID: "inflight-doc", Revision: 1}}), []AssetWrite{{
		Meta:    contract.AssetMeta{ID: "inflight-doc", Revision: 1, CreatedAt: tInf, UpdatedAt: tInf, Kind: domain.KindGeneral},
		Payload: stInf1,
	}}); err != nil {
		t.Fatal(err)
	}
	opInf := operation("inflight-upd")
	stInf, err := sInflight.StageForAsset(ctx, mustOpKeyB1(t, opInf), "inflight-doc", 0, StringSource("prefix token999 unredacted draft"), StringSource(`{"source":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sInflight.Purge(ctx, contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               "inflight-doc",
			ExpectedRevision: 1,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "token999"}, Replacement: "[X]"}},
		}},
	}); err != nil {
		t.Fatalf("Purge(span_redact) with in-flight staged payload failed: %v", err)
	}
	var inflightQueued int
	if err := sInflight.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT count(*) FROM scrub_payloads WHERE payload=?", stInf.ID).Scan(&inflightQueued)
	}); err != nil || inflightQueued != 1 {
		t.Fatalf("expected in-flight staged payload %s in scrub_payloads, count=%d err=%v", stInf.ID, inflightQueued, err)
	}
	if pErr := sInflight.Publish(ctx, receipt(opInf, AssetWrite{Meta: contract.AssetMeta{ID: "inflight-doc", Revision: 3}}), []AssetWrite{{
		Meta:             contract.AssetMeta{ID: "inflight-doc", Revision: 3, CreatedAt: tInf, UpdatedAt: tInf, Kind: domain.KindGeneral},
		Payload:          stInf,
		ExpectedRevision: 2,
	}}); pErr == nil {
		t.Fatal("expected Publish to reject staged payload already enrolled in scrub_payloads")
	}
	if err := sInflight.DrainMaintenance(ctx); err != nil {
		t.Fatalf("sInflight DrainMaintenance failed: %v", err)
	}
	var remChunks int
	if err := sInflight.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT count(*) FROM content_chunks WHERE payload=?", stInf.ID).Scan(&remChunks)
	}); err != nil || remChunks != 0 {
		t.Fatalf("expected 0 content_chunks remaining for scrubbed in-flight payload, got %d err=%v", remChunks, err)
	}
}

func TestLostHeartbeatDoesNotReleaseLiveCopies(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "data.sqlite")
	opts := Options{Budget: testCompatBudget(t), PauseMaintenance: true}
	db, err := Open(ctx, path, opts)
	if err != nil {
		t.Fatal(err)
	}
	if e := db.PublishAccess(ctx, AccessHeader{System: "held", Revision: 1, DeletionEpoch: 1}, 0); e != nil {
		t.Fatal(e)
	}
	for _, id := range []string{"first", "other"} {
		publishTestAsset(t, db, id, "shared pattern")
	}
	grant, err := acquireTestDelivery(ctx, db, "first")
	if err != nil {
		t.Fatal(err)
	}
	local, err := db.PinDelivery(ctx, grant.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := PinConnectorMaterial(root, grant.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	defer peer.Close()
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, path, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.DeliveryEndpointReady()
	erase := func(id string) string {
		r, err := db.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "asset", Targets: []contract.PurgeTarget{{ID: id, ExpectedRevision: 1}}})
		if err != nil {
			t.Fatal(err)
		}
		return r.OperationID
	}
	first, other := erase("first"), erase("other")
	db.advanceClockForTest(25 * time.Second)
	check := func(op, want string) {
		t.Helper()
		if err := db.DrainMaintenance(ctx); err != nil {
			t.Fatal(err)
		}
		r, e := db.Purge(ctx, contract.PurgeRequest{Action: "status", OperationID: op})
		if e != nil || r.State != want {
			t.Fatal(want, r, e)
		}
	}
	check(first, "cleaning")
	check(other, "completed")
	if _, err = db.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "renew", LeaseID: grant.LeaseID}); err == nil {
		t.Fatal("expired identity revived")
	}
	if e := local.Close(); e != nil {
		t.Fatal(e)
	}
	check(first, "cleaning")
	if e := peer.Close(); e != nil {
		t.Fatal(e)
	}
	check(first, "completed")
}
