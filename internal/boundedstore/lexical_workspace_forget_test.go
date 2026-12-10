package boundedstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
)

var testPurgeOpIDs sync.Map

func execPurgeAssetForTest(t *testing.T, ctx context.Context, s *Store, label, id string, rev uint64) {
	t.Helper()
	rec, err := s.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: id, ExpectedRevision: rev}},
	})
	if err != nil {
		t.Fatal(err)
	}
	testPurgeOpIDs.Store(label, rec.OperationID)
}

func purgeStateForTest(ctx context.Context, s *Store, opIDOrLabel string) (string, error) {
	resolved := opIDOrLabel
	if v, ok := testPurgeOpIDs.Load(opIDOrLabel); ok {
		resolved = v.(string)
	}
	rec, err := s.Purge(ctx, contract.PurgeRequest{
		Action:      contract.PurgeActionStatus,
		OperationID: resolved,
	})
	return rec.State, err
}

func publishTestAsset(t *testing.T, s *Store, id, text string) contract.AssetMeta {
	t.Helper()
	op := operation("pub-" + id)
	w := stageTest(t, s, op, id, text, 1)
	if err := s.Publish(context.Background(), receipt(op, w), []AssetWrite{w}); err != nil {
		t.Fatal(err)
	}
	return w.Meta
}

func buildLargeSyntheticSpillText(words int) string {
	var b strings.Builder
	for i := 0; i < words; i++ {
		fmt.Fprintf(&b, "word%05d ", i)
	}
	return b.String()
}

func TestLexicalWorkspaceForgetActiveSessionYieldsBeforeComplete(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "ownward.sqlite"), Options{Budget: testCompatBudget(t), PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	meta := publishTestAsset(t, s, "isolated-review-asset", buildLargeSyntheticSpillText(4200))
	session, err := s.NewLexicalRebuildSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	if err = session.VerifyAndRepairOnline(ctx); err != nil {
		t.Fatal(err)
	}

	var trackedAssets, trackedTerms int
	if err := session.db.QueryRowContext(ctx, "SELECT count(*) FROM verified_assets WHERE asset=?", meta.ID).Scan(&trackedAssets); err != nil {
		t.Fatal(err)
	}
	termDigest := sha256.Sum256([]byte("word03175"))
	if err := session.db.QueryRowContext(ctx, "SELECT count(*) FROM doc_terms WHERE term=?", termDigest[:]).Scan(&trackedTerms); err != nil {
		t.Fatal(err)
	}
	if trackedAssets != 1 || trackedTerms != 0 {
		t.Fatalf("fixture: expected tracked assets=1 and wiped doc_terms=0, got assets=%d terms=%d", trackedAssets, trackedTerms)
	}

	execPurgeAssetForTest(t, ctx, s, "d3-forget", meta.ID, meta.Revision)
	if err = s.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}

	state, err := purgeStateForTest(ctx, s, "d3-forget")
	if err != nil {
		t.Fatal(err)
	}
	if state != "completed" {
		t.Fatalf("expected purge state=completed after session yielded workspace, got %s", state)
	}
	if _, statErr := os.Stat(session.path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected lexical scratch file %s to be physically removed before complete, statErr=%v", session.path, statErr)
	}
}

func TestLexicalWorkspaceForgetRetiresPostCloseLockedFileAndHoldsWhileBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "ownward.sqlite"), Options{Budget: testCompatBudget(t), PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	meta := publishTestAsset(t, s, "isolated-retirement", buildLargeSyntheticSpillText(4200))
	held := make(chan *os.File, 1)
	go func() {
		for ctx.Err() == nil {
			matches, _ := filepath.Glob(filepath.Join(s.directory, "lexical-rebuild-*"))
			for _, m := range matches {
				if f, e := os.Open(m); e == nil {
					held <- f
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()

	if rebuildErr := s.RebuildLexicalOnly(ctx); rebuildErr != nil {
		t.Fatal(rebuildErr)
	}
	var handle *os.File
	select {
	case handle = <-held:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("failed to capture lexical scratch file handle during rebuild")
	}
	path := handle.Name()

	// Part A: Release external handle BEFORE purge (exact TestD3R3CompletedRebuildAndForgetRetiresScratch).
	_ = handle.Close()
	execPurgeAssetForTest(t, ctx, s, "closed-workspace-forget", meta.ID, meta.Revision)
	if err = s.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := purgeStateForTest(ctx, s, "closed-workspace-forget")
	if err != nil {
		t.Fatal(err)
	}
	if state != "completed" {
		t.Fatalf("expected purge state=completed once unlocked workspace retired, got %s", state)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected post-close workspace %s to be deleted before complete, statErr=%v", path, statErr)
	}

	// Part B: Hold external handle ACROSS DrainMaintenance -> state MUST remain 'cleaning' until handle closes!
	sB, err := Open(ctx, filepath.Join(t.TempDir(), "ownward.sqlite"), Options{Budget: testCompatBudget(t), PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sB.Close()

	meta2 := publishTestAsset(t, sB, "isolated-held-across-forget", buildLargeSyntheticSpillText(4200))
	held2 := make(chan *os.File, 1)
	go func() {
		for ctx.Err() == nil {
			matches, _ := filepath.Glob(filepath.Join(sB.directory, "lexical-rebuild-*"))
			for _, m := range matches {
				if f, e := os.Open(m); e == nil {
					held2 <- f
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()
	if rebuildErr := sB.RebuildLexicalOnly(ctx); rebuildErr != nil {
		t.Fatal(rebuildErr)
	}
	var handle2 *os.File
	select {
	case handle2 = <-held2:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("failed to capture second lexical scratch file handle")
	}
	path2 := handle2.Name()

	busyRec, err := sB.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: meta2.ID, ExpectedRevision: meta2.Revision}},
	})
	if err != nil {
		_ = handle2.Close()
		t.Fatal(err)
	}
	testPurgeOpIDs.Store("busy-workspace-forget", busyRec.OperationID)
	if err = sB.DrainMaintenance(ctx); err != nil {
		_ = handle2.Close()
		t.Fatal(err)
	}
	if _, statErr := os.Stat(path2); statErr == nil {
		// On Windows where open handle blocks unlink, purge MUST NOT claim 'completed'!
		midState, sErr := purgeStateForTest(ctx, sB, "busy-workspace-forget")
		if sErr != nil {
			_ = handle2.Close()
			t.Fatal(sErr)
		}
		if midState != "cleaning" {
			_ = handle2.Close()
			t.Fatalf("expected purge state='cleaning' while OS handle blocks removal, got %s", midState)
		}
	}
	_ = handle2.Close()
	if err = sB.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	finalState, err := purgeStateForTest(ctx, sB, "busy-workspace-forget")
	if err != nil {
		t.Fatal(err)
	}
	if finalState != "completed" {
		t.Fatalf("expected purge state='completed' after external handle closed, got %s", finalState)
	}
	if _, statErr := os.Stat(path2); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected %s to be deleted after handle release, statErr=%v", path2, statErr)
	}
}

func TestLexicalCatchUpAfterSelectedPayloadReplaced(t *testing.T) {
	store := retrievalStore(t)
	stopMaintenance(store)
	ctx := context.Background()
	old := publishTestAsset(t, store, "a-selected", "first version")
	session, err := store.NewLexicalRebuildSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for i := 0; i < 32; i++ {
		publishTestAsset(t, store, fmt.Sprintf("z%02d", i), "fixture")
	}
	selected, total, err := session.scanUnverifiedLiveAssets(ctx, 16)
	if err != nil || total != 33 || len(selected) != 16 || selected[0].id != old.ID {
		t.Fatalf("selected=%d total=%d err=%v", len(selected), total, err)
	}
	op := operation("concurrent-update")
	write := stageTest(t, store, op, old.ID, "replacement", 2)
	write.Meta.CreatedAt = old.CreatedAt
	if err := store.Publish(ctx, receipt(op, write), []AssetWrite{write}); err != nil {
		t.Fatal(err)
	}
	drainTest(t, store)
	if err := session.verifySelectedVersion(ctx, selected[0]); err != nil {
		t.Fatal(err)
	}
	if remaining, err := session.CatchUpOnline(ctx); err != nil || remaining != 0 {
		t.Fatalf("remaining=%d err=%v", remaining, err)
	}
	var rev uint64
	if err := session.db.QueryRowContext(ctx, "SELECT revision FROM verified_assets WHERE asset=?", old.ID).Scan(&rev); err != nil || rev != 2 {
		t.Fatalf("verified revision=%d err=%v", rev, err)
	}
}
func TestLexicalWorkspaceCrashContinuationAndZeroNormalResidue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ownward.sqlite")
	s, err := Open(ctx, dbPath, Options{Budget: testCompatBudget(t), PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}

	meta := publishTestAsset(t, s, "crash-resume-asset", buildLargeSyntheticSpillText(4200))
	if err := s.RebuildLexicalOnly(ctx); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	// Normal control: zero scratch files, zero staging_owners/derived_reclaim rows.
	if s.hasAnyLexicalWorkspaceFileOnDisk() {
		_ = s.Close()
		t.Fatal("normal RebuildLexicalOnly left lexical-rebuild-* file on disk")
	}
	var ledgerLeftovers int
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM staging_owners WHERE kind='lexical_workspace') + (SELECT count(*) FROM derived_reclaim WHERE kind='lexical_workspace')").Scan(&ledgerLeftovers)
	}); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	if ledgerLeftovers != 0 {
		_ = s.Close()
		t.Fatalf("expected 0 lexical_workspace ledger rows after clean rebuild, got %d", ledgerLeftovers)
	}

	crashRec, err := s.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: meta.ID, ExpectedRevision: meta.Revision}},
	})
	if err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	testPurgeOpIDs.Store("crash-forget", crashRec.OperationID)
	// Simulate an interrupted pre-crash workspace left in staging_owners + on disk across reopen while locked!
	crashName := "lexical-rebuild-999999000001"
	crashPath := filepath.Join(dir, crashName)
	crashDB, err := sql.Open("sqlite", filepath.ToSlash(crashPath))
	if err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	if _, err := crashDB.ExecContext(ctx, "CREATE TABLE verified_assets(asset TEXT); INSERT INTO verified_assets VALUES(?)", meta.ID); err != nil {
		_ = crashDB.Close()
		_ = s.Close()
		t.Fatal(err)
	}
	_ = crashDB.Close()
	if err := s.write(withBookkeepingSeq(workContext(ctx, controlWork)), func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "INSERT INTO staging_owners(kind,id,epoch) VALUES('lexical_workspace',?,0)", crashName)
		return e
	}); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Hold external handle across Open -> Open MUST succeed (not fail RecoverScratch!), and forget stays 'cleaning'!
	extHandle, err := os.Open(crashPath)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, dbPath, Options{Budget: testCompatBudget(t), PauseMaintenance: true})
	if err != nil {
		_ = extHandle.Close()
		t.Fatalf("Open failed when external handle held crash lexical workspace: %v", err)
	}
	defer s2.Close()

	s2.advanceClockForTest(16 * time.Second)
	if err := s2.DrainMaintenance(ctx); err != nil {
		_ = extHandle.Close()
		t.Fatal(err)
	}
	if _, statErr := os.Stat(crashPath); statErr == nil {
		st, fErr := purgeStateForTest(ctx, s2, "crash-forget")
		if fErr != nil {
			_ = extHandle.Close()
			t.Fatal(fErr)
		}
		if st != "cleaning" {
			_ = extHandle.Close()
			t.Fatalf("expected crash-forget to remain 'cleaning' while crash workspace locked, got %s", st)
		}
	}
	_ = extHandle.Close()
	if err := s2.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	st, err := purgeStateForTest(ctx, s2, "crash-forget")
	if err != nil {
		t.Fatal(err)
	}
	if st != "completed" {
		t.Fatalf("expected crash-forget to reach 'completed' once crash workspace released, got %s", st)
	}
	if _, statErr := os.Stat(crashPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected crash workspace %s to be physically deleted, statErr=%v", crashPath, statErr)
	}
}

func TestPostFenceWorkspaceIndependentCompletionAndBookkeepingRetry(t *testing.T) {
	for _, drainBeforeClose := range []bool{true, false} {
		for _, writeFailure := range []bool{false, true} {
			mode := "drain_before_close"
			if !drainBeforeClose {
				mode = "cleaning_across_close"
			}
			fault := "normal_close"
			if writeFailure {
				fault = "temporary_bookkeeping_error"
			}
			t.Run(mode+"_"+fault, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				p := filepath.Join(t.TempDir(), "ownward.sqlite")
				s, err := Open(ctx, p, Options{Budget: testCompatBudget(t), PauseMaintenance: true})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()

				dropped := publishTestAsset(t, s, "obsolete-doc", "synthetic original being forgotten")
				publishTestAsset(t, s, "remaining-doc", "different synthetic original")

				old, err := s.NewLexicalRebuildSession(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err = old.VerifyAndRepairOnline(ctx); err != nil {
					t.Fatal(err)
				}
				execPurgeAssetForTest(t, ctx, s, "review-forget", dropped.ID, dropped.Revision)
				if _, err = os.Stat(old.path); !os.IsNotExist(err) {
					t.Fatalf("pre-barrier file was not retired: %v", err)
				}

				fresh, err := s.NewLexicalRebuildSession(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err = fresh.VerifyAndRepairOnline(ctx); err != nil {
					_ = fresh.Close()
					t.Fatal(err)
				}
				var matches, survivors int
				if err = fresh.db.QueryRow("SELECT count(*) FROM verified_assets WHERE asset=?", dropped.ID).Scan(&matches); err != nil {
					_ = fresh.Close()
					t.Fatal(err)
				}
				if err = fresh.db.QueryRow("SELECT count(*) FROM verified_assets WHERE asset='remaining-doc'").Scan(&survivors); err != nil {
					_ = fresh.Close()
					t.Fatal(err)
				}
				if matches != 0 || survivors != 1 {
					_ = fresh.Close()
					t.Fatalf("unexpected target/survivor %d/%d", matches, survivors)
				}

				if drainBeforeClose {
					if err = s.DrainMaintenance(ctx); err != nil {
						_ = fresh.Close()
						t.Fatal(err)
					}
					activeState, err := purgeStateForTest(ctx, s, "review-forget")
					if err != nil {
						_ = fresh.Close()
						t.Fatal(err)
					}
					if activeState != "completed" {
						_ = fresh.Close()
						t.Fatalf("expected post-barrier workspace not to block review-forget completion, got %s", activeState)
					}
				}

				if writeFailure {
					if _, err = s.writer.ExecContext(ctx, "CREATE TRIGGER review_block_bookkeeping BEFORE DELETE ON staging_owners WHEN OLD.kind='lexical_workspace' BEGIN SELECT RAISE(ABORT,'simulated temporary ledger write failure'); END"); err != nil {
						_ = fresh.Close()
						t.Fatal(err)
					}
				}
				closeErr := fresh.Close()
				if writeFailure && closeErr == nil {
					t.Fatalf("expected Close() to report bookkeeping write failure, got nil")
				}
				if !writeFailure && closeErr != nil {
					t.Fatalf("expected clean Close(), got %v", closeErr)
				}
				if writeFailure {
					if _, err = s.writer.ExecContext(ctx, "DROP TRIGGER review_block_bookkeeping"); err != nil {
						t.Fatal(err)
					}
				}

				for i := 0; i < 3; i++ {
					if err = s.DrainMaintenance(ctx); err != nil {
						t.Fatal(err)
					}
				}
				after, err := purgeStateForTest(ctx, s, "review-forget")
				if err != nil {
					t.Fatal(err)
				}
				if after != "completed" {
					t.Fatalf("transient fault cleared, no handles remain: cleanup did not converge (state=%s)", after)
				}
				files, _ := filepath.Glob(filepath.Join(filepath.Dir(p), "lexical-rebuild-*"))
				if len(files) != 0 {
					t.Fatalf("expected 0 lexical-rebuild-* files after DrainMaintenance, got %v", files)
				}
				var owners, reclaims int
				if err = s.writer.QueryRowContext(ctx, "SELECT count(*) FROM staging_owners WHERE kind='lexical_workspace'").Scan(&owners); err != nil {
					t.Fatal(err)
				}
				if err = s.writer.QueryRowContext(ctx, "SELECT count(*) FROM derived_reclaim WHERE kind='lexical_workspace'").Scan(&reclaims); err != nil {
					t.Fatal(err)
				}
				if owners != 0 || reclaims != 0 {
					t.Fatalf("expected 0 lexical_workspace owners/reclaims after DrainMaintenance, got owners=%d reclaims=%d", owners, reclaims)
				}
			})
		}
	}
}

func TestInCreationLexicalWorkspaceProtectedDuringMaintenance(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p := filepath.Join(t.TempDir(), "ownward.sqlite")
	s, err := Open(ctx, p, Options{Budget: testCompatBudget(t), PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	publishTestAsset(t, s, "doc-live", "live content during session creation")
	hookCalled := false
	prevHook := testLexicalWorkspaceAfterRegisterHook
	testLexicalWorkspaceAfterRegisterHook = func() {
		hookCalled = true
		if err := s.DrainMaintenance(ctx); err != nil {
			t.Errorf("DrainMaintenance inside creation hook: %v", err)
		}
		var owners int
		if err := s.writer.QueryRowContext(ctx, "SELECT count(*) FROM staging_owners WHERE kind='lexical_workspace'").Scan(&owners); err != nil {
			t.Errorf("query staging_owners inside hook: %v", err)
		} else if owners != 1 {
			t.Errorf("expected in-creation lexical_workspace owner to remain 1 during maintenance, got %d", owners)
		}
	}
	defer func() { testLexicalWorkspaceAfterRegisterHook = prevHook }()

	sess, err := s.NewLexicalRebuildSession(ctx)
	if err != nil {
		t.Fatalf("NewLexicalRebuildSession failed: %v", err)
	}
	if !hookCalled {
		_ = sess.Close()
		t.Fatalf("expected testLexicalWorkspaceAfterRegisterHook to run")
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("sess.Close() failed: %v", err)
	}
	var owners int
	if err := s.writer.QueryRowContext(ctx, "SELECT count(*) FROM staging_owners WHERE kind='lexical_workspace'").Scan(&owners); err != nil {
		t.Fatal(err)
	}
	if owners != 0 {
		t.Fatalf("expected 0 staging_owners after Close(), got %d", owners)
	}
}

func TestPostFenceWorkspaceNeverPersistsForgottenAggregate(t *testing.T) {
	for _, drainFirst := range []bool{false, true} {
		label := "interleaved_maintenance"
		if drainFirst {
			label = "drained_control_first"
		}
		t.Run(label, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			s, err := Open(ctx, filepath.Join(t.TempDir(), "ownward.sqlite"), Options{Budget: testCompatBudget(t), PauseMaintenance: true})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()

			gone := publishTestAsset(t, s, "review-forgotten", "review alpha review")
			keep := publishTestAsset(t, s, "review-survivor", "ordinary retained material")

			var pid int64
			if err = s.writer.QueryRowContext(ctx, "SELECT i.id FROM assets a JOIN lexical_payload_ids i ON i.payload=a.payload WHERE a.id=?", gone.ID).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			var expectedRows, expectedFrequency, h1, h2, h3, h4 int64
			it, e := s.writer.QueryContext(ctx, "SELECT term, frequency FROM postings WHERE payload=?", pid)
			if e != nil {
				t.Fatal(e)
			}
			for it.Next() {
				var term []byte
				var freq int64
				if e = it.Scan(&term, &freq); e != nil {
					_ = it.Close()
					t.Fatal(e)
				}
				a, b, c, d := hashPostingEntry(term, freq)
				expectedRows++
				expectedFrequency += freq
				h1 += a
				h2 += b
				h3 += c
				h4 += d
			}
			if e = it.Err(); e != nil {
				_ = it.Close()
				t.Fatal(e)
			}
			_ = it.Close()
			if expectedRows == 0 {
				t.Fatal("empty fixture")
			}

			execPurgeAssetForTest(t, ctx, s, "already-fenced", gone.ID, gone.Revision)
			if drainFirst {
				if err = s.DrainMaintenance(ctx); err != nil {
					t.Fatal(err)
				}
			}

			l, err := s.NewLexicalRebuildSession(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()

			arrived, proceed := make(chan struct{}), make(chan struct{})
			prevHook := testLexicalWorkspaceAfterAggregateHook
			testLexicalWorkspaceAfterAggregateHook = func() {
				close(arrived)
				select {
				case <-proceed:
				case <-ctx.Done():
				}
			}
			defer func() { testLexicalWorkspaceAfterAggregateHook = prevHook }()

			done := make(chan error, 1)
			go func() { done <- l.VerifyAndRepairOnline(ctx) }()
			select {
			case e := <-done:
				t.Fatalf("early return %v", e)
			case <-arrived:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			if err := s.DrainMaintenance(ctx); err != nil {
				close(proceed)
				<-done
				t.Fatal(err)
			}
			state, err := purgeStateForTest(ctx, s, "already-fenced")
			if err != nil {
				close(proceed)
				<-done
				t.Fatal(err)
			}
			var targets, survivors, matchedExact, matchedAnyPID int
			if err = l.db.QueryRowContext(ctx, "SELECT count(*) FROM expected_payloads WHERE asset=?", gone.ID).Scan(&targets); err != nil {
				close(proceed)
				<-done
				t.Fatal(err)
			}
			if err = l.db.QueryRowContext(ctx, "SELECT count(*) FROM expected_payloads WHERE asset=?", keep.ID).Scan(&survivors); err != nil {
				close(proceed)
				<-done
				t.Fatal(err)
			}
			if err = l.db.QueryRowContext(ctx, "SELECT count(*) FROM pid_accum WHERE pid=? AND rows=? AND sum_freq=? AND h1=? AND h2=? AND h3=? AND h4=?", pid, expectedRows, expectedFrequency, h1, h2, h3, h4).Scan(&matchedExact); err != nil {
				close(proceed)
				<-done
				t.Fatal(err)
			}
			if err = l.db.QueryRowContext(ctx, "SELECT count(*) FROM pid_accum WHERE pid=?", pid).Scan(&matchedAnyPID); err != nil {
				close(proceed)
				<-done
				t.Fatal(err)
			}
			close(proceed)
			if scanErr := <-done; scanErr != nil {
				t.Fatal(scanErr)
			}
			if state != "completed" {
				t.Fatalf("expected post-fence clean session to allow purge completion, got %s", state)
			}
			if targets != 0 || survivors != 1 || matchedExact != 0 || matchedAnyPID != 0 {
				t.Fatalf("unexpected scratch state: targets=%d survivors=%d matchedExact=%d matchedAnyPID=%d", targets, survivors, matchedExact, matchedAnyPID)
			}
		})
	}
}

func TestScratchCleanupErrorObservableBlocksAndResumesInProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "ownward.sqlite"), Options{Budget: testCompatBudget(t), PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	gone := publishTestAsset(t, s, "review-forgotten", "review alpha review")
	keep := publishTestAsset(t, s, "review-survivor", "ordinary retained material")

	var pid int64
	if err = s.writer.QueryRowContext(ctx, "SELECT i.id FROM assets a JOIN lexical_payload_ids i ON i.payload=a.payload WHERE a.id=?", gone.ID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	execPurgeAssetForTest(t, ctx, s, "already-fenced", gone.ID, gone.Revision)

	l, err := s.NewLexicalRebuildSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	if _, err = l.db.ExecContext(ctx, "CREATE TRIGGER review_stop_cleanup BEFORE DELETE ON pid_accum BEGIN SELECT RAISE(ABORT,'synthetic scratch cleanup write failure'); END"); err != nil {
		t.Fatal(err)
	}
	scanErr := l.VerifyAndRepairOnline(ctx)
	if scanErr == nil {
		t.Fatalf("expected VerifyAndRepairOnline to return observable scratch cleanup error, got nil")
	}

	// Even before dropping the trigger, forgotten payload never entered expected_payloads or pid_accum,
	// AND while scratch cleanup fault remains active, forget stays 'cleaning'!
	var targetsDuringFault, matchedPIDDuringFault int
	if err = l.db.QueryRowContext(ctx, "SELECT count(*) FROM expected_payloads WHERE asset=?", gone.ID).Scan(&targetsDuringFault); err != nil {
		t.Fatal(err)
	}
	if err = l.db.QueryRowContext(ctx, "SELECT count(*) FROM pid_accum WHERE pid=?", pid).Scan(&matchedPIDDuringFault); err != nil {
		t.Fatal(err)
	}
	if targetsDuringFault != 0 || matchedPIDDuringFault != 0 {
		t.Fatalf("forgotten payload leaked into scratch tables: targets=%d pid_accum=%d", targetsDuringFault, matchedPIDDuringFault)
	}
	if err = s.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	stateDuringFault, err := purgeStateForTest(ctx, s, "already-fenced")
	if err != nil {
		t.Fatal(err)
	}
	if stateDuringFault != "cleaning" {
		t.Fatalf("expected purge to remain 'cleaning' while scratch cleanup fault is active, got %s", stateDuringFault)
	}

	// Clear temporary fault -> same-process DrainMaintenance cleans scratch tables and completes purge without restart!
	if _, err = l.db.ExecContext(ctx, "DROP TRIGGER review_stop_cleanup"); err != nil {
		t.Fatal(err)
	}
	if err = s.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	stateAfterClear, err := purgeStateForTest(ctx, s, "already-fenced")
	if err != nil {
		t.Fatal(err)
	}
	if stateAfterClear != "completed" {
		t.Fatalf("expected purge to reach 'completed' in-process after clearing scratch fault, got %s", stateAfterClear)
	}
	var remExpected, remAccum int
	if err = l.db.QueryRowContext(ctx, "SELECT count(*) FROM expected_payloads").Scan(&remExpected); err != nil {
		t.Fatal(err)
	}
	if err = l.db.QueryRowContext(ctx, "SELECT count(*) FROM pid_accum").Scan(&remAccum); err != nil {
		t.Fatal(err)
	}
	if remExpected != 0 || remAccum != 0 {
		t.Fatalf("expected scratch transient tables to be cleaned to 0 rows, got expected_payloads=%d pid_accum=%d", remExpected, remAccum)
	}
	_ = keep
}
