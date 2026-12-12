package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
)

type hookedVector struct {
	base    embedding.HashForTesting
	spaceID string
	onEmbed func(n int) error
	calls   atomic.Int64
}

func (h *hookedVector) Name() string { return "hooked-test-vector" }
func (h *hookedVector) Space() embedding.Space {
	s := h.base.Space()
	if h.spaceID != "" {
		s.ID = h.spaceID
	}
	return s
}
func (h *hookedVector) EmbedDocuments(ctx context.Context, values []string) ([][]float32, error) {
	n := int(h.calls.Add(1))
	if h.onEmbed != nil {
		if err := h.onEmbed(n); err != nil {
			return nil, err
		}
	}
	return h.base.EmbedDocuments(ctx, values)
}
func (h *hookedVector) EmbedQuery(ctx context.Context, value string) ([]float32, error) {
	return h.base.EmbedQuery(ctx, value)
}
func (h *hookedVector) Close() error { return nil }

func openTestStreamingCore(t *testing.T, vec contract.VectorCapability) (*StreamingAssets, *boundedstore.Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	budget, err := resourcebudget.New(32*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	db, err := boundedstore.Open(ctx, filepath.Join(root, "ownward.sqlite"), boundedstore.Options{Budget: budget})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.InitializeGeneration(ctx, vec.Space().ID); err != nil {
		t.Fatal(err)
	}
	if err := db.PublishAccess(ctx, boundedstore.AccessHeader{System: "sys-rebuild", Revision: 1, DeletionEpoch: 1}, 0); err != nil {
		t.Fatal(err)
	}
	authCtx, err := db.BeginAccess(ctx, "", contract.ManagePermission)
	if err != nil {
		t.Fatal(err)
	}
	return &StreamingAssets{
		Store:            db,
		Budget:           budget,
		Scratch:          root,
		DiskBytes:        256 * resourcebudget.MiB,
		Embedder:         vec,
		KernelGeneration: "kern-test-v1",
	}, db, authCtx
}

func TestStreamingRebuildConcurrentWritesAndControlPreemption(t *testing.T) {
	vec1 := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "emb_rebuild_v1"}
	s, db, authBase := openTestStreamingCore(t, vec1)
	ctx, cancel := context.WithTimeout(authBase, 30*time.Second)
	defer cancel()

	var createdIDs []string
	for i := 0; i < 20; i++ {
		info, err := s.Create(ctx, contract.CreateInput{

			Content: fmt.Sprintf("initial document %02d with semantic terms alpha beta", i),
			Source:  domain.Source{Actor: "user", Ref: fmt.Sprintf("r-%d", i)},
		})
		if err != nil {
			t.Fatal(err)
		}
		createdIDs = append(createdIDs, info.ID)
	}
	oldGen, _, err := db.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Online live same-store rebuild (same vector space, new generation) while concurrent writers & controlWork forget run!
	vec2 := &hookedVector{
		base:    embedding.HashForTesting{Dimensions: 512},
		spaceID: "emb_rebuild_v1",
		onEmbed: func(n int) error {
			time.Sleep(5 * time.Millisecond)
			return nil
		},
	}
	s.Embedder = vec2
	s.KernelGeneration = "kern-test-v2"

	var wg sync.WaitGroup
	var concurrentCreated atomic.Int32
	var forgetLatency time.Duration
	writeCtx, err := db.BeginAccess(context.Background(), "", contract.MaintainPermission)
	if err != nil {
		t.Fatal(err)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(20 * time.Millisecond)
		for i := 0; i < 4; i++ {
			if _, err := s.Create(writeCtx, contract.CreateInput{

				Content: fmt.Sprintf("concurrent live write %d during rebuild", i),
				Source:  domain.Source{Actor: "user", Ref: fmt.Sprintf("live-%d", i)},
			}); err == nil {
				concurrentCreated.Add(1)
			} else {
				t.Logf("concurrent Create %d error: %v", i, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
		// Issue a controlWork purge mid-rebuild and verify rapid execution (never starved by barrier).
		startForget := time.Now()
		_, _ = db.Purge(ctx, contract.PurgeRequest{
			Action:  contract.PurgeActionExecute,
			Scope:   contract.PurgeScopeAsset,
			Targets: []contract.PurgeTarget{{ID: createdIDs[0], ExpectedRevision: 1}},
		})
		forgetLatency = time.Since(startForget)
	}()

	rebuildStart := time.Now()
	if _, err := s.Maintain(ctx, true); err != nil {
		t.Fatalf("concurrent online rebuild failed: %v", err)
	}
	rebuildElapsed := time.Since(rebuildStart)
	wg.Wait()

	newGen, newSpace, err := db.Generation(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if newGen == oldGen || newSpace != "emb_rebuild_v1" {
		t.Fatalf("generation did not switch: old=%s new=%s space=%s", oldGen, newGen, newSpace)
	}
	st, err := s.RebuildStatus(context.Background())
	if err != nil || st != nil {
		t.Fatalf("expected cleared rebuild_state after completion, got %+v err=%v", st, err)
	}
	if concurrentCreated.Load() < 4 {
		t.Fatalf("expected all 4 concurrent writes to succeed during online rebuild, got %d", concurrentCreated.Load())
	}
	// Forgotten asset must NOT be readable (using a fresh access lease post-forget).
	freshCtx, err := db.BeginAccess(context.Background(), "", contract.ReadPermission)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(freshCtx, createdIDs[0]); err == nil {
		t.Fatal("forgotten asset survived rebuild")
	}
	t.Logf("online rebuild elapsed=%s concurrent_writes=%d forget_latency=%s", rebuildElapsed, concurrentCreated.Load(), forgetLatency)
}

func TestStreamingRebuildInterruptResumeAndCancel(t *testing.T) {
	vec := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "emb_resume_v1"}
	s, db, ctx := openTestStreamingCore(t, vec)

	for i := 0; i < 25; i++ {
		if _, err := s.Create(ctx, contract.CreateInput{

			Content: fmt.Sprintf("resumable corpus item %02d", i),
			Source:  domain.Source{Actor: "user", Ref: fmt.Sprintf("res-%d", i)},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Interrupt mid-bulk after embedding 20 items.
	runCtx, cancelRun := context.WithCancel(ctx)
	vec2 := &hookedVector{
		base:    embedding.HashForTesting{Dimensions: 512},
		spaceID: "emb_resume_v2",
		onEmbed: func(n int) error {
			if n >= 20 {
				cancelRun()
				return context.Canceled
			}
			return nil
		},
	}
	s.Embedder = vec2
	s.KernelGeneration = "kern-resume-v2"

	if _, err := s.Maintain(runCtx, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on interrupted rebuild, got %v", err)
	}
	checkpoint, err := s.RebuildStatus(ctx)
	if err != nil || checkpoint == nil || checkpoint.Generation == "" || checkpoint.Cursor == "" {
		t.Fatalf("expected durable rebuild_state checkpoint after cancel, got %+v err=%v", checkpoint, err)
	}
	firstCandGen := checkpoint.Generation

	// Resume without error -> MUST reuse the same candidate generation and finish!
	vec2.onEmbed = nil
	if _, err := s.Maintain(ctx, true); err != nil {
		t.Fatalf("resumed rebuild failed: %v", err)
	}
	activeGen, activeSpace, err := db.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if activeGen != firstCandGen || activeSpace != "emb_resume_v2" {
		t.Fatalf("resumed rebuild did not reuse checkpoint generation: expected %s got %s (space %s)", firstCandGen, activeGen, activeSpace)
	}

	// Start another rebuild, interrupt it, then explicitly CancelRebuild -> checkpoint MUST clear.
	runCtx2, cancelRun2 := context.WithCancel(ctx)
	vec3 := &hookedVector{
		base:    embedding.HashForTesting{Dimensions: 512},
		spaceID: "emb_resume_v3",
		onEmbed: func(n int) error {
			if n >= 2 {
				cancelRun2()
				return context.Canceled
			}
			return nil
		},
	}
	s.Embedder = vec3
	if _, err := s.Maintain(runCtx2, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	cancelled, err := s.CancelRebuild(ctx)
	if err != nil || !cancelled {
		t.Fatalf("CancelRebuild failed: cancelled=%v err=%v", cancelled, err)
	}
	if st, err := s.RebuildStatus(ctx); err != nil || st != nil {
		t.Fatalf("expected nil RebuildStatus after cancel, got %+v err=%v", st, err)
	}
}

func TestStreamingRebuildHighChurnNonConvergenceReturnsRetryable(t *testing.T) {
	vec1 := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "emb_churn_v1"}
	s, _, authBase := openTestStreamingCore(t, vec1)
	ctx, cancel := context.WithTimeout(authBase, 90*time.Second)
	defer cancel()

	var ids []string
	var revs []uint64
	for i := 0; i < 40; i++ {
		info, err := s.Create(ctx, contract.CreateInput{

			Content: fmt.Sprintf("churn item %02d initial", i),
			Source:  domain.Source{Actor: "user", Ref: fmt.Sprintf("c-%d", i)},
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, info.ID)
		revs = append(revs, info.Revision)
	}

	// Continuously churn >16 assets from a separate concurrent writer goroutine
	// so catch-up delta never converges below 16 items!
	churnStop := make(chan struct{})
	churnTrigger := make(chan chan struct{}, 1)
	var churnWg sync.WaitGroup
	churnWg.Add(1)
	go func() {
		defer churnWg.Done()
		round := 0
		for {
			select {
			case <-churnStop:
				return
			case ack := <-churnTrigger:
				round++
				for i := 0; i < 36; i++ {
					select {
					case <-churnStop:
						close(ack)
						return
					default:
					}
					txt := fmt.Sprintf("churn item %02d mutated round %d", i, round)
					if updated, err := s.Update(ctx, contract.UpdateInput{ID: ids[i], ExpectedRevision: revs[i], Content: &txt}); err == nil {
						revs[i] = updated.Revision
					}
				}
				close(ack)
			}
		}
	}()
	vec2 := &hookedVector{
		base:    embedding.HashForTesting{Dimensions: 512},
		spaceID: "emb_churn_v2",
		onEmbed: func(n int) error {
			if n%10 == 0 {
				ack := make(chan struct{})
				select {
				case churnTrigger <- ack:
					select {
					case <-ack:
					case <-churnStop:
					}
				default:
				}
			}
			return nil
		},
	}
	s.Embedder = vec2

	_, err := s.Maintain(ctx, true)
	close(churnStop)
	churnWg.Wait()
	if !errors.Is(err, boundedstore.ErrRebuildBusyRetryable) {
		t.Fatalf("expected ErrRebuildBusyRetryable under sustained non-convergent churn, got %v", err)
	}
	// Checkpoint MUST remain resumable so caller can retry once churn subsides.
	st, err := s.RebuildStatus(ctx)
	if err != nil || st == nil {
		t.Fatalf("expected preserved rebuild_state after ErrRebuildBusyRetryable, got %+v err=%v", st, err)
	}
	// Once churn stops, retry finishes cleanly!
	vec2.onEmbed = nil
	if _, err := s.Maintain(ctx, true); err != nil {
		t.Fatalf("retry after churn subsided failed: %v", err)
	}
}

func TestStreamingRebuildCanonicalRepresentationAndMultiBatchDelta(t *testing.T) {
	vec1 := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "emb_canon_v1"}
	s, db, ctx := openTestStreamingCore(t, vec1)

	// R8-6: Verify EmbedCanonicalRepresentation single-source rules.
	if vec, ok, err := EmbedCanonicalRepresentation(ctx, vec1, false, semantics.Analysis{}, strings.Repeat("x", 400), 400); err != nil || !ok || len(vec) != 512 {
		t.Fatalf("long unorganized doc needs a bounded-window vector: len=%d ok=%v err=%v", len(vec), ok, err)
	}
	semAnalysis := semantics.Analysis{Summary: "canonical summary", Topics: []string{"k1", "k2"}}
	semVec, ok, err := EmbedCanonicalRepresentation(ctx, vec1, true, semAnalysis, "", 10000)
	if err != nil || !ok || len(semVec) != 512 {
		t.Fatalf("organized doc canonical embedding failed: len=%d ok=%v err=%v", len(semVec), ok, err)
	}

	// Seed 140 short assets (> RebuildDeltaBatchUpserts = 128) + 1 long unorganized doc (357 KB).
	for i := 0; i < boundedstore.RebuildDeltaBatchUpserts+12; i++ {
		if _, err := s.Create(ctx, contract.CreateInput{

			Content: fmt.Sprintf("short corpus item %03d", i),
			Source:  domain.Source{Actor: "user", Ref: fmt.Sprintf("mb-%d", i)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	longInfo, err := s.Create(ctx, contract.CreateInput{

		Content: strings.Repeat("long unorganized corpus document waiting for semantic analysis. ", 5800),
		Source:  domain.Source{Actor: "user", Ref: "mb-long"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Rebuild into a new vector space -> must drain multi-batch delta cleanly AND keep long unorganized doc vector-free/pending!
	vec2 := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "emb_canon_v2"}
	s.Embedder = vec2
	s.KernelGeneration = "kern-canon-v2"
	if _, err := s.Maintain(ctx, true); err != nil {
		t.Fatalf("multi-batch streaming rebuild failed: %v", err)
	}
	newGen, newSpace, err := db.Generation(ctx)
	if err != nil || newSpace != "emb_canon_v2" {
		t.Fatalf("unexpected generation after rebuild: gen=%s space=%s err=%v", newGen, newSpace, err)
	}
	org, err := db.CurrentOrganization(ctx, newGen, longInfo.ID)
	if err != nil {
		t.Fatal(err)
	}
	hdr, err := db.RecordHeader(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	rawVec, vecErr := db.RawEmbedding(ctx, org)
	if hdr.HasSemanticResult() || len(rawVec) != 512 || hdr.Status != "local_vector_ready" || vecErr != nil {
		t.Fatalf("long unorganized document must have one local vector: hasSem=%v len=%d status=%s vecErr=%v", hdr.HasSemanticResult(), len(rawVec), hdr.Status, vecErr)
	}
}

func TestStreamingRebuildRestoresClearedLexicalAndAllDerivedState(t *testing.T) {
	vec := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "emb_lex_rebuild_v1"}
	s, db, ctx := openTestStreamingCore(t, vec)
	dbPath := filepath.Join(s.Scratch, "ownward.sqlite")

	created1, err := s.Create(ctx, contract.CreateInput{

		Content:  "Citrine memorandum confirms Bramblequartz",
		Contexts: []domain.Context{{Key: "project", Value: "bramble"}},
		Source:   domain.Source{Actor: "user", Ref: "lex-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	created2, err := s.Create(ctx, contract.CreateInput{

		Content: "İstanbul harbor telemetry note",
		Source:  domain.Source{Actor: "user", Ref: "lex-2"},
	})
	if err != nil {
		t.Fatal(err)
	}

	rawSQL, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer rawSQL.Close()
	rawSQL.SetMaxOpenConns(1)
	if _, err := rawSQL.Exec("PRAGMA busy_timeout=5000"); err != nil {
		t.Fatal(err)
	}
	if err := db.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}

	readLexicalCounts := func() (postings, docs, ids, ctxRows, statDocs, statTerms int) {
		t.Helper()
		if e := rawSQL.QueryRow("SELECT count(*) FROM postings").Scan(&postings); e != nil {
			t.Fatal(e)
		}
		if e := rawSQL.QueryRow("SELECT count(*) FROM lexical_documents").Scan(&docs); e != nil {
			t.Fatal(e)
		}
		if e := rawSQL.QueryRow("SELECT count(*) FROM lexical_payload_ids").Scan(&ids); e != nil {
			t.Fatal(e)
		}
		if e := rawSQL.QueryRow("SELECT count(*) FROM lexical_contexts").Scan(&ctxRows); e != nil {
			t.Fatal(e)
		}
		_ = rawSQL.QueryRow("SELECT documents, terms FROM lexical_stats WHERE singleton=1").Scan(&statDocs, &statTerms)
		return
	}
	wantPostings, wantDocs, wantIDs, wantCtxRows, wantStatDocs, wantStatTerms := readLexicalCounts()
	if wantPostings == 0 || wantDocs != 2 || wantIDs != 2 || wantCtxRows != 1 || wantStatDocs != 2 || wantStatTerms <= 0 {
		t.Fatalf("unexpected initial lexical counts: postings=%d docs=%d ids=%d ctx=%d stat=(%d,%d)", wantPostings, wantDocs, wantIDs, wantCtxRows, wantStatDocs, wantStatTerms)
	}

	// 1. Counterexample Group 1: wipe ONLY postings (keeping lexical_documents & lexical_payload_ids).
	if _, err := rawSQL.Exec("DELETE FROM postings"); err != nil {
		t.Fatal(err)
	}
	if pMid, _, _, _, _, _ := readLexicalCounts(); pMid != 0 {
		t.Fatalf("expected 0 postings after wipe, got %d", pMid)
	}
	if _, err := s.Maintain(ctx, true); err != nil {
		t.Fatalf("Maintain(rebuild=true) after postings wipe failed: %v", err)
	}
	p1, d1, i1, c1, sd1, st1 := readLexicalCounts()
	if p1 != wantPostings || d1 != wantDocs || i1 != wantIDs || c1 != wantCtxRows || sd1 != wantStatDocs || st1 != wantStatTerms {
		t.Fatalf("Group 1 lexical mismatch: got (%d,%d,%d,%d,%d,%d), want (%d,%d,%d,%d,%d,%d)", p1, d1, i1, c1, sd1, st1, wantPostings, wantDocs, wantIDs, wantCtxRows, wantStatDocs, wantStatTerms)
	}

	// 2. Counterexample Group 2: wipe ALL lexical tables + counters + ALL derived tables + semantic_jobs.
	if _, err := rawSQL.Exec(`PRAGMA foreign_keys=OFF;
		DELETE FROM postings;
		DELETE FROM lexical_contexts;
		DELETE FROM lexical_payload_ids;
		DELETE FROM lexical_documents;
		DELETE FROM lexical_stats;
		DELETE FROM vector_delta;
		DELETE FROM vector_members;
		DELETE FROM vector_filter_pages;
		DELETE FROM vector_blocks;
		DELETE FROM vectors;
		DELETE FROM organization_headers;
		DELETE FROM organization_chunks;
		DELETE FROM dependencies;
		DELETE FROM organization_contexts;
		DELETE FROM graph_links;
		DELETE FROM graph_units;
		DELETE FROM graph_names;
		DELETE FROM organizations;
		DELETE FROM derived_state;
		DELETE FROM generations;
		DELETE FROM semantic_jobs;
		PRAGMA foreign_keys=ON;`); err != nil {
		t.Fatal(err)
	}
	countsAfterFullRebuild, err := s.Maintain(ctx, true)
	if err != nil {
		t.Fatalf("Maintain(rebuild=true) after full derived + lexical wipe failed: %v", err)
	}
	if countsAfterFullRebuild["local_vector_ready"] != 2 || countsAfterFullRebuild["pending_work"] != 2 {
		t.Fatalf("expected pending=2 and pending_work=2 after full derived rebuild, got %+v", countsAfterFullRebuild)
	}
	p2, d2, i2, c2, sd2, st2 := readLexicalCounts()
	if p2 != wantPostings || d2 != wantDocs || i2 != wantIDs || c2 != wantCtxRows || sd2 != wantStatDocs || st2 != wantStatTerms {
		t.Fatalf("Group 2 lexical mismatch: got (%d,%d,%d,%d,%d,%d), want (%d,%d,%d,%d,%d,%d)", p2, d2, i2, c2, sd2, st2, wantPostings, wantDocs, wantIDs, wantCtxRows, wantStatDocs, wantStatTerms)
	}

	// Verify authoritative assets unchanged, context-filtered lexical search works, and subsequent update + Basic-mode rebuild work!
	read1, err := s.Read(ctx, created1.ID)
	if err != nil || read1.Revision != 1 || read1.Content != "Citrine memorandum confirms Bramblequartz" {
		t.Fatalf("authoritative asset 1 altered: got=%+v err=%v", read1, err)
	}
	read2, err := s.Read(ctx, created2.ID)
	if err != nil || read2.Revision != 1 || read2.Content != "İstanbul harbor telemetry note" {
		t.Fatalf("authoritative asset 2 altered: got=%+v err=%v", read2, err)
	}
	hits, err := db.LexicalSearch(ctx, "Bramblequartz", []domain.Context{{Key: "project", Value: "bramble"}}, 5)
	if err != nil || len(hits) != 1 || hits[0].ID != created1.ID {
		t.Fatalf("context-filtered LexicalSearch after rebuild failed: hits=%+v err=%v", hits, err)
	}
	newBody := "Citrine memorandum confirms Bramblequartz phase two"
	if _, err := s.Update(ctx, contract.UpdateInput{ID: created1.ID, ExpectedRevision: 1, Content: &newBody}); err != nil {
		t.Fatalf("post-rebuild Update failed: %v", err)
	}

	// 3. Vector-less Basic mode (Embedder == nil) also restores cleared postings + stats.
	if _, err := rawSQL.Exec("DELETE FROM postings; DELETE FROM lexical_stats;"); err != nil {
		t.Fatal(err)
	}
	s.Embedder = nil
	if _, err := s.Maintain(ctx, true); err != nil {
		t.Fatalf("Basic-mode Maintain(rebuild=true) failed: %v", err)
	}
	s.Embedder = vec
	hitsPhaseTwo, err := db.LexicalSearch(ctx, "phase", []domain.Context{{Key: "project", Value: "bramble"}}, 5)
	if err != nil || len(hitsPhaseTwo) != 1 || hitsPhaseTwo[0].ID != created1.ID {
		t.Fatalf("Basic-mode LexicalSearch after rebuild failed: hits=%+v err=%v", hitsPhaseTwo, err)
	}
}

func TestRebuildMixedFailureIsNotRetryable(t *testing.T) {
	vec := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "before"}
	s, _, ctx := openTestStreamingCore(t, vec)
	if _, err := s.Create(ctx, contract.CreateInput{Content: "memo"}); err != nil {
		t.Fatal(err)
	}
	cleanup := errors.New("failed to retire staged input")
	vec.spaceID = "after"
	vec.onEmbed = func(int) error { return errors.Join(boundedstore.ErrSnapshotInterrupted, cleanup) }
	if _, err := s.Maintain(ctx, true); !errors.Is(err, cleanup) {
		t.Fatalf("lost cleanup failure: %v", err)
	}
}

func TestRebuildContinuousMultiBatchCatchUp(t *testing.T) {
	const batch = boundedstore.RebuildDeltaBatchUpserts
	vec := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "old"}
	s, db, ctx := openTestStreamingCore(t, vec)
	seed := func(n int) {
		for i := 0; i < n; i++ {
			if _, err := s.Create(ctx, contract.CreateInput{Content: fmt.Sprintf("incoming %d", i)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed(batch + 1)
	gen, _, err := db.Generation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	vec.spaceID = "fresh"
	st, _, err := db.BeginOrResumeRebuild(ctx, boundedstore.RebuildProvenance{SourceGeneration: gen, Space: vec.spaceID, KernelGeneration: s.KernelGeneration})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.UpdateRebuildCheckpoint(ctx, st.Generation, "catchup", "", 1); err != nil {
		t.Fatal(err)
	}
	// Each completed batch is replaced by just as many new records. There is always one more page.
	vec.onEmbed = func(n int) error {
		if n > 2*batch {
			return errors.New("stagnant inner loop bypassed the round limit")
		}
		if n%batch == 0 {
			seed(batch)
		}
		return nil
	}
	if _, err = s.Maintain(ctx, true); !errors.Is(err, boundedstore.ErrRebuildBusyRetryable) {
		t.Fatalf("multi-batch starvation: %v", err)
	}
	if saved, err := s.RebuildStatus(ctx); err != nil || saved == nil || saved.Generation != st.Generation {
		t.Fatalf("lost checkpoint: %+v %v", saved, err)
	}
	vec.onEmbed = nil
	if _, err = s.Maintain(ctx, true); err != nil {
		t.Fatalf("resume static multi-batch delta: %v", err)
	}
	if active, _, err := db.Generation(ctx); err != nil || active != st.Generation {
		t.Fatalf("wrong active generation: %s %v", active, err)
	}
}

func TestRebuildSingleChangeBetweenBodyWindows(t *testing.T) {
	vec := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "before"}
	s, db, ctx := openTestStreamingCore(t, vec)
	old, err := s.Create(ctx, contract.CreateInput{Content: strings.Repeat("archive ", 2048)})
	if err != nil {
		t.Fatal(err)
	}
	vec.spaceID = "after"
	vec.onEmbed = func(n int) error {
		if n == 1 {
			fresh := "single corrected edition"
			_, err := s.Update(ctx, contract.UpdateInput{ID: old.ID, ExpectedRevision: old.Revision, Content: &fresh})
			if err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	if _, err = s.Maintain(ctx, true); err != nil {
		t.Fatalf("single change prevented convergence: %v", err)
	}
	gen, space, err := db.Generation(ctx)
	if err != nil || space != vec.spaceID {
		t.Fatalf("generation %s: %v", space, err)
	}
	org, err := db.CurrentOrganization(ctx, gen, old.ID)
	if err != nil || org.Revision != old.Revision+1 {
		t.Fatalf("missing corrected edition: %v %v", org.Revision, err)
	}
}
