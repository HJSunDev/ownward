package boundedstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func organizationJobFixture(t *testing.T) (*Store, context.Context) {
	t.Helper()
	s := openTest(t, filepath.Join(t.TempDir(), "ownward.sqlite"))
	if e := s.PublishAccess(context.Background(), AccessHeader{System: "system", Revision: 1}, 0); e != nil {
		t.Fatal(e)
	}
	ctx, e := s.BeginAccess(context.Background(), "", contract.MaintainPermission)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.InitializeGeneration(ctx, "test-space"); e != nil {
		t.Fatal(e)
	}
	return s, ctx
}

func putOrganizationJob(t *testing.T, s *Store, ctx context.Context, id string, revision uint64) {
	t.Helper()
	op := operation(id + time.Now().String())
	v := stageTest(t, s, op, id, "original "+id, revision)
	v.DeferOrganization = true
	if e := s.Publish(ctx, receipt(op, v), []AssetWrite{v}); e != nil {
		t.Fatal(e)
	}
}

func TestOrganizationLeaseExclusiveRenewExpiryAndRestart(t *testing.T) {
	s, ctx := organizationJobFixture(t)
	putOrganizationJob(t, s, ctx, "one", 1)
	var wg sync.WaitGroup
	results := make(chan *contract.OrganizationLease, 8)
	failures := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v, e := s.ClaimOrganization(ctx, "one", string(rune('a'+i)), 60)
			results <- v
			failures <- e
		}(i)
	}
	wg.Wait()
	close(results)
	close(failures)
	var claim *contract.OrganizationLease
	n := 0
	for e := range failures {
		if e != nil {
			t.Fatal(e)
		}
	}
	for v := range results {
		if v != nil {
			n++
			claim = v
		}
	}
	if n != 1 {
		t.Fatalf("%d simultaneous owners", n)
	}
	if _, e := s.ChangeOrganizationLease(ctx, "one", "wrong", 60, false); !errors.Is(e, ErrOrganizationLease) {
		t.Fatal("wrong token renewed", e)
	}
	renew, e := s.ChangeOrganizationLease(ctx, "one", claim.Lease, 120, false)
	if e != nil || !renew.ExpiresAt.After(claim.ExpiresAt) {
		t.Fatal("renew", e)
	}
	path := s.path
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s = openTest(t, path)
	ctx, e = s.BeginAccess(context.Background(), "", contract.MaintainPermission)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.CheckOrganizationExecution(WithOrganizationExecution(ctx, "one", claim.Lease), "one"); e != nil {
		t.Fatal("restart lost lease", e)
	}
	if readTest(t, s, "one") != "original one" {
		t.Fatal("restart lost original")
	}
	if e = s.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "UPDATE organization_execution SET expires=1 WHERE asset='one'")
		return e
	}); e != nil {
		t.Fatal(e)
	}
	if e = s.CheckOrganizationExecution(WithOrganizationExecution(ctx, "one", claim.Lease), "one"); !errors.Is(e, ErrOrganizationLease) {
		t.Fatal("expired lease accepted", e)
	}
	next, e := s.ClaimOrganization(ctx, "one", "restart", 60)
	if e != nil || next == nil || next.Lease == claim.Lease {
		t.Fatal("expiry recovery", e)
	}
}

func TestOrganizationWaitReleaseControlAdvanceCorrectionAndForget(t *testing.T) {
	s, ctx := organizationJobFixture(t)
	done := make(chan error, 1)
	go func() {
		ok, e := s.WaitOrganization(ctx, "one", 3)
		if e == nil && !ok {
			e = errors.New("lost publication wakeup")
		}
		done <- e
	}()
	putOrganizationJob(t, s, ctx, "one", 1)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	c, e := s.ClaimOrganization(ctx, "one", "first", 60)
	if e != nil || c == nil {
		t.Fatal(e)
	}
	go func() {
		ok, e := s.WaitOrganization(ctx, "one", 3)
		if e == nil && !ok {
			e = errors.New("lost release wakeup")
		}
		done <- e
	}()
	if _, e = s.ChangeOrganizationLease(ctx, "one", c.Lease, 60, true); e != nil {
		t.Fatal(e)
	}
	if e = <-done; e != nil {
		t.Fatal(e)
	}
	c, e = s.ClaimOrganization(ctx, "one", "second", 60)
	if e != nil || c == nil {
		t.Fatal(e)
	}
	putOrganizationJob(t, s, ctx, "one", 2)
	if e = s.CheckOrganizationExecution(WithOrganizationExecution(ctx, "one", c.Lease), "one"); !errors.Is(e, ErrOrganizationLease) {
		t.Fatal("correction retained old executor", e)
	}
	c, e = s.ClaimOrganization(ctx, "one", "third", 60)
	if e != nil || c == nil {
		t.Fatal(e)
	}
	if e = s.PublishAccess(context.Background(), AccessHeader{System: "system", Revision: 2, Stopping: true}, 1); e != nil {
		t.Fatal(e)
	}
	if _, e = s.ChangeOrganizationLease(ctx, "one", c.Lease, 60, true); e == nil {
		t.Fatal("stopped lease released")
	}
	if e = s.PublishAccess(context.Background(), AccessHeader{System: "system", Revision: 3, Stopping: false}, 2); e != nil {
		t.Fatal(e)
	}
	ctx, e = s.BeginAccess(context.Background(), "", contract.MaintainPermission)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.CheckOrganizationExecution(WithOrganizationExecution(ctx, "one", c.Lease), "one"); !errors.Is(e, ErrOrganizationLease) {
		t.Fatal("control revision advance revived old lease", e)
	}
	c, e = s.ClaimOrganization(ctx, "one", "fourth", 60)
	if e != nil || c == nil {
		t.Fatal("stale holder blocked fresh claim", e)
	}
	if _, e = s.Purge(ctx, contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: "one", ExpectedRevision: 2}},
	}); e != nil {
		t.Fatal(e)
	}
	if e = s.CheckOrganizationExecution(WithOrganizationExecution(ctx, "one", c.Lease), "one"); e == nil {
		t.Fatal("purged executor survived")
	}
}

func TestOrganizationRejectsPreV1MissingExecutionTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ownward.sqlite")
	s := openTest(t, path)
	op := operation("old")
	v := stageTest(t, s, op, "legacy", "original legacy", 1)
	if e := s.Publish(context.Background(), receipt(op, v), []AssetWrite{v}); e != nil {
		t.Fatal(e)
	}
	if _, e := s.writer.ExecContext(context.Background(), "DROP TABLE organization_execution; PRAGMA wal_checkpoint(TRUNCATE)"); e != nil {
		t.Fatal(e)
	}
	if e := s.Close(); e != nil {
		t.Fatal(e)
	}
	opts := deploymentOptions().Options
	if refused, rErr := Open(context.Background(), path, opts); rErr == nil {
		_ = refused.Close()
		t.Fatal("expected Open to reject SQLite store missing organization_execution")
	}
}

func TestOrganizationWaitExpiryWithoutWriterAndCancellation(t *testing.T) {
	s, ctx := organizationJobFixture(t)
	putOrganizationJob(t, s, ctx, "one", 1)
	if c, e := s.ClaimOrganization(ctx, "one", "short", 1); e != nil || c == nil {
		t.Fatal(e)
	}
	if ok, e := s.WaitOrganization(ctx, "one", 3); e != nil || !ok {
		t.Fatal("expiry did not wake waiter", e)
	}
	if c, e := s.ClaimOrganization(ctx, "one", "next", 60); e != nil || c == nil {
		t.Fatal(e)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, e := s.WaitOrganization(cancelCtx, "one", 30); e == nil {
		t.Fatal("cancel ignored")
	}
}

func TestOrganizationPublicationRechecksLeaseAndGeneration(t *testing.T) {
	s, ctx := organizationJobFixture(t)
	putOrganizationJob(t, s, ctx, "one", 1)
	c, e := s.ClaimOrganization(ctx, "one", "first", 60)
	if e != nil || c == nil {
		t.Fatal(e)
	}
	guard := WithOrganizationExecution(ctx, "one", c.Lease)
	r := derived.Record{AssetID: "one", AssetRevision: 1, Status: "ready", InputsKnown: true, Analysis: semantics.Analysis{Summary: "original one"}}
	data, e := json.Marshal(r)
	if e != nil {
		t.Fatal(e)
	}
	staged, e := s.StageOrganization(guard, c.Generation, StringSource(data))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.ChangeOrganizationLease(ctx, "one", c.Lease, 60, true); e != nil {
		t.Fatal(e)
	}
	next, e := s.ClaimOrganization(ctx, "one", "second", 60)
	if e != nil || next == nil {
		t.Fatal(e)
	}
	if e = s.PublishOrganization(guard, staged); !errors.Is(e, ErrOrganizationLease) {
		t.Fatal("publication accepted revoked holder", e)
	}
	if _, e = s.CurrentOrganization(ctx, c.Generation, "one"); !errors.Is(e, sql.ErrNoRows) {
		t.Fatal("rejected organization became visible", e)
	}
	if e = s.CreateGeneration(ctx, "replacement", "test-space"); e != nil {
		t.Fatal(e)
	}
	replacement, e := s.StageOrganization(ctx, "replacement", StringSource(data))
	if e != nil {
		t.Fatal(e)
	}
	if e = s.UpsertRebuildOrganization(ctx, replacement, rebuildSourceForTest(t, s, replacement.Asset)); e != nil {
		t.Fatal(e)
	}
	if e = s.ActivateGeneration(ctx, "replacement", c.Generation); e != nil {
		t.Fatal(e)
	}
	if e = s.CheckOrganizationExecution(WithOrganizationExecution(ctx, "one", next.Lease), "one"); !errors.Is(e, ErrOrganizationLease) {
		t.Fatal("old generation holder survived", e)
	}
	current, e := s.ClaimOrganization(ctx, "one", "third", 60)
	if e != nil || current == nil || current.Generation != "replacement" {
		t.Fatal("new generation could not recover work", e)
	}
}

func TestOrganizationBackgroundLimitFairnessAndControlRevisionAdvance(t *testing.T) {
	s, ctx := organizationJobFixture(t)
	putOrganizationJob(t, s, ctx, "a", 1)
	putOrganizationJob(t, s, ctx, "b", 1)
	first, e := s.ClaimOrganizationAfter(ctx, "", "first", 60, "", true)
	if e != nil || first == nil || first.AssetID != "a" {
		t.Fatal(first, e)
	}
	if duplicate, e := s.ClaimOrganizationAfter(ctx, "b", "parallel", 60, "", true); e != nil || duplicate != nil {
		t.Fatal("background cap bypassed", duplicate, e)
	}
	if duplicate, e := s.ClaimOrganization(ctx, "a", "foreground", 60); e != nil || duplicate != nil {
		t.Fatal("foreground duplicated running work", duplicate, e)
	}
	if _, e = s.ChangeOrganizationLease(ctx, "a", first.Lease, 60, true); e != nil {
		t.Fatal(e)
	}
	next, e := s.ClaimOrganizationAfter(ctx, "", "next", 60, "a", true)
	if e != nil || next == nil || next.AssetID != "b" {
		t.Fatal("failed source starves later job", next, e)
	}
	if e = s.PublishAccess(context.Background(), AccessHeader{System: "system", Revision: 2}, 1); e != nil {
		t.Fatal(e)
	}
	fresh, e := s.BeginAccess(context.Background(), "", contract.MaintainPermission)
	if e != nil {
		t.Fatal(e)
	}
	reclaimed, e := s.ClaimOrganizationAfter(fresh, "a", "reconnect", 60, "", true)
	if e != nil || reclaimed == nil {
		t.Fatal("stale revision occupied global background reservation", e)
	}
	if e = s.CheckOrganizationExecution(WithOrganizationExecution(fresh, "b", next.Lease), "b"); !errors.Is(e, ErrOrganizationLease) {
		t.Fatal("stale revision work remained valid", e)
	}
}

func TestOrganizationBudgetSurvivesLeaseReplacement(t *testing.T) {
	s, ctx := organizationJobFixture(t)
	putOrganizationJob(t, s, ctx, "budget", 1)
	claim := func(id string) *contract.OrganizationLease {
		l, e := s.ClaimOrganization(ctx, "budget", id, 120)
		if e != nil || l == nil {
			t.Fatal(l, e)
		}
		return l
	}
	release := func(l *contract.OrganizationLease) {
		if _, e := s.ChangeOrganizationLease(ctx, l.AssetID, l.Lease, 120, true); e != nil {
			t.Fatal(e)
		}
	}
	policy := contract.OrganizationExecutionPolicy{TimeoutSeconds: 60, MaxAttempts: 2, MaxSubmissions: 2, MaxTokens: 100}
	l := claim("first")
	r, e := s.ReserveOrganizationCall(ctx, *l, policy)
	if e != nil || r.Limit != 100 {
		t.Fatal(r, e)
	}
	if e = s.SettleOrganizationCall(ctx, *l, r, 40); e != nil {
		t.Fatal(e)
	}
	release(l)
	l = claim("second")
	r, e = s.ReserveOrganizationCall(ctx, *l, policy)
	if e != nil || r.Limit != 60 || r.Attempt != 2 {
		t.Fatal(r, e)
	}
	// A lost execution cannot refund a cost with no confirmed usage.
	release(l)
	l = claim("third")
	if _, e = s.ReserveOrganizationCall(ctx, *l, policy); !errors.Is(e, ErrOrganizationBudget) {
		t.Fatal(e)
	}
	if e = s.BlockOrganization(ctx, *l, true); e != nil {
		t.Fatal(e)
	}
	if ready, e := s.WaitOrganization(ctx, l.AssetID, 0); e != nil || ready {
		t.Fatal(ready, e)
	}
}

func TestBaseVectorCohortUsesKeysetOrder(t *testing.T) {
	s, ctx := organizationJobFixture(t)
	err := s.view(ctx, func(q queryer) error {
		rows, e := q.QueryContext(ctx, "EXPLAIN QUERY PLAN "+baseVectorCohortSQL, 0, "asset", time.Now().UnixMilli(), 1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if e = rows.Scan(&id, &parent, &unused, &detail); e != nil {
				return e
			}
			if strings.Contains(detail, "TEMP B-TREE FOR ORDER BY") {
				t.Errorf("base vector cohort would repeatedly sort on each page: %s", detail)
			}
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCandidateJobWaitsForItsGeneration(t *testing.T) {
	s, ctx := organizationJobFixture(t)
	putOrganizationJob(t, s, ctx, "future", 1)
	g, _, e := s.Generation(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "UPDATE semantic_jobs SET reason=? WHERE asset='future'", "rebuild:"+g+"-next")
		return e
	}); e != nil {
		t.Fatal(e)
	}
	ids, e := s.PendingAssets(ctx, 4)
	if e != nil || len(ids) != 0 {
		t.Fatal(ids, e)
	}
	claim, e := s.ClaimOrganization(ctx, "future", "premature", 30)
	if e != nil || claim != nil {
		t.Fatal(claim, e)
	}
	ready, e := s.WaitOrganization(ctx, "future", 0)
	if e != nil || ready {
		t.Fatal(ready, e)
	}
}
