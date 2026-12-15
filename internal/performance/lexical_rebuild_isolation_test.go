package performance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/testenv"
)

func TestLexicalRebuild1000RealisticUnderBarrierBudget(t *testing.T) {
	// The watchdog includes seeding and reopening SQLite. Race instrumentation
	// can spend the entire native watchdog on setup alone.
	timeout := 90 * time.Second
	if testenv.RaceEnabled {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	const space = "review-space"
	dir := t.TempDir()
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	opts := boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget, PauseMaintenance: true},
		VectorSpace: space,
		Initialize: func(c context.Context, s *boundedstore.Store, _ string) error {
			return s.InitializeDeploymentSpace(c, space)
		},
	}
	s, err := boundedstore.OpenDeployment(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
	if err = boundedstore.SeedProductionItems(ctx, dir, space, 1000, func(i int) (domain.Information, derived.Record) {
		return realisticPerformanceValues(i, 512, space, ts)
	}); err != nil {
		t.Fatal(err)
	}
	s, err = boundedstore.OpenDeployment(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	started := time.Now()
	err = s.RebuildLexicalOnly(ctx)
	elapsed := time.Since(started)
	t.Logf("RebuildLexicalOnly 1000 realistic items: elapsed=%s err=%v inner_deadline=%t", elapsed, err, errors.Is(err, context.DeadlineExceeded))
	if err != nil {
		t.Fatal(err)
	}
	if !testenv.RaceEnabled && elapsed > 10*time.Second {
		t.Fatalf("RebuildLexicalOnly on 1000 healthy realistic items took %s (> 10s)", elapsed)
	}
}

func TestLexicalRebuildAtomicFaultIsolationAndExactTermRepair(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const space = "review-space"
	dir := t.TempDir()
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	opts := boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget, PauseMaintenance: true},
		VectorSpace: space,
		Initialize: func(c context.Context, s *boundedstore.Store, _ string) error {
			return s.InitializeDeploymentSpace(c, space)
		},
	}
	s, err := boundedstore.OpenDeployment(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	storeID := s.StoreID()
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 8, 18, 0, 0, 0, 0, time.UTC)
	if err = boundedstore.SeedProductionItems(ctx, dir, space, 1, func(i int) (domain.Information, derived.Record) {
		info, rec := realisticPerformanceValues(i, 512, space, ts)
		info.Contexts = []domain.Context{{Key: "project", Value: "Citrine"}}
		info.Relations = nil
		return info, rec
	}); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(dir, "stores", storeID, "ownward.sqlite")
	type postingSnap struct {
		term []byte
		freq int64
	}
	snapshotDB := func() ([]postingSnap, int64, int) {
		t.Helper()
		raw, oErr := sql.Open("sqlite", filepath.ToSlash(dbPath))
		if oErr != nil {
			t.Fatal(oErr)
		}
		defer raw.Close()
		rows, qErr := raw.QueryContext(ctx, "SELECT term, frequency FROM postings ORDER BY term")
		if qErr != nil {
			t.Fatal(qErr)
		}
		var out []postingSnap
		for rows.Next() {
			var p postingSnap
			if sErr := rows.Scan(&p.term, &p.freq); sErr != nil {
				rows.Close()
				t.Fatal(sErr)
			}
			p.term = bytes.Clone(p.term)
			out = append(out, p)
		}
		rows.Close()
		var docLen int64
		if qErr := raw.QueryRowContext(ctx, "SELECT length FROM lexical_documents").Scan(&docLen); qErr != nil {
			t.Fatal(qErr)
		}
		var ctxCount int
		if qErr := raw.QueryRowContext(ctx, "SELECT count(*) FROM lexical_contexts").Scan(&ctxCount); qErr != nil {
			t.Fatal(qErr)
		}
		return out, docLen, ctxCount
	}
	samePostings := func(a, b []postingSnap) bool {
		return slices.EqualFunc(a, b, func(x, y postingSnap) bool {
			return bytes.Equal(x.term, y.term) && x.freq == y.freq
		})
	}

	initialPostings, initialLen, initialCtx := snapshotDB()
	if len(initialPostings) < 2 || initialCtx != 1 {
		t.Fatalf("unexpected initial state: postings=%d ctx=%d", len(initialPostings), initialCtx)
	}

	// Case 1: Delete lexical_contexts while keeping all postings, inject trigger on postings INSERT.
	execRaw := func(sqlText string, args ...any) {
		t.Helper()
		raw, oErr := sql.Open("sqlite", filepath.ToSlash(dbPath))
		if oErr != nil {
			t.Fatal(oErr)
		}
		defer raw.Close()
		if _, e := raw.ExecContext(ctx, sqlText, args...); e != nil {
			t.Fatal(e)
		}
	}
	execRaw("DELETE FROM lexical_contexts")
	execRaw("CREATE TRIGGER review_stop_repair BEFORE INSERT ON postings BEGIN SELECT RAISE(ABORT,'review synthetic interrupted write'); END")

	before1, beforeLen1, _ := snapshotDB()
	s, err = boundedstore.OpenDeployment(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	err = s.RebuildLexicalOnly(ctx)
	_ = s.Close()
	if err == nil {
		t.Fatal("expected RebuildLexicalOnly to fail under injected trigger")
	}
	after1, afterLen1, _ := snapshotDB()
	if !samePostings(before1, after1) || beforeLen1 != afterLen1 {
		t.Fatalf("context_interruption lost live lexical state: postings %d -> %d, len %d -> %d", len(before1), len(after1), beforeLen1, afterLen1)
	}

	execRaw("DROP TRIGGER review_stop_repair")
	s, err = boundedstore.OpenDeployment(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RebuildLexicalOnly(ctx); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	_ = s.Close()
	restored1, restoredLen1, restoredCtx1 := snapshotDB()
	if !samePostings(restored1, initialPostings) || restoredLen1 != initialLen || restoredCtx1 != initialCtx {
		t.Fatalf("retry after context_interruption did not restore exact index")
	}

	// Case 2: Delete 1 posting, inject trigger -> remaining postings retained!
	execRaw("DELETE FROM postings WHERE term=?", initialPostings[0].term)
	execRaw("CREATE TRIGGER review_stop_repair BEFORE INSERT ON postings BEGIN SELECT RAISE(ABORT,'review synthetic interrupted write'); END")
	before2, beforeLen2, _ := snapshotDB()
	s, err = boundedstore.OpenDeployment(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	err = s.RebuildLexicalOnly(ctx)
	_ = s.Close()
	if err == nil {
		t.Fatal("expected RebuildLexicalOnly to fail under injected trigger")
	}
	after2, afterLen2, _ := snapshotDB()
	if !samePostings(before2, after2) || beforeLen2 != afterLen2 {
		t.Fatalf("posting_interruption lost remaining postings: %d -> %d, len %d -> %d", len(before2), len(after2), beforeLen2, afterLen2)
	}
	execRaw("DROP TRIGGER review_stop_repair")

	// Case 3: Equal-frequency wrong 32-byte term substitution (wrong_term_but_valid_count).
	execRaw("DELETE FROM postings")
	s, err = boundedstore.OpenDeployment(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RebuildLexicalOnly(ctx); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	_ = s.Close()

	bogusTerm := sha256.Sum256([]byte("isolated erroneous term"))
	execRaw("UPDATE postings SET term=? WHERE term=?", bogusTerm[:], initialPostings[0].term)
	s, err = boundedstore.OpenDeployment(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RebuildLexicalOnly(ctx); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	_ = s.Close()
	restored3, restoredLen3, restoredCtx3 := snapshotDB()
	if !samePostings(restored3, initialPostings) || restoredLen3 != initialLen || restoredCtx3 != initialCtx {
		t.Fatalf("wrong_term_but_valid_count was not repaired to exact authoritative terms")
	}
}
