package boundedstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func TestLinkStreamFirstCloseFailurePreserved(t *testing.T) {
	ctx := context.Background()
	budget := testCompatBudget(t)
	links, err := NewExplicitLinkStream(ctx, t.TempDir(), budget)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 512; i++ {
		if err := links.Append(ctx, ExplicitLink{Ordinal: int64(i), Target: "fixture", Type: "supports"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := links.Reset(); err != nil {
		t.Fatal(err)
	}
	if err := links.file.File.Close(); err != nil {
		t.Fatal(err)
	}
	failure := io.ErrUnexpectedEOF
	resourcebudget.CloseInto(&failure, links.Close)
	if !errors.Is(failure, io.ErrUnexpectedEOF) || !errors.Is(failure, os.ErrClosed) || !links.closed || budget.Used() != 0 {
		t.Fatal(failure, links.closed, budget.Used())
	}
}

func TestAlignmentLeaseLargeClosureRestartsByID(t *testing.T) {
	ctx := context.Background()
	budget := testCompatBudget(t)
	path := filepath.Join(t.TempDir(), "large.sqlite")
	s, err := Open(ctx, path, Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateGeneration(ctx, "g", "space"); err != nil {
		t.Fatal(err)
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TEMP TABLE fixture(id INTEGER PRIMARY KEY,asset TEXT);
WITH RECURSIVE nums(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM nums WHERE x<6800) INSERT INTO fixture SELECT x,printf('00000000-0000-7000-8000-%012x',x) FROM nums;
INSERT INTO payloads(id,operation,state) SELECT asset,'sample','published' FROM fixture;
INSERT INTO assets(id,revision,created,updated,kind,payload) SELECT asset,1,'2026-01-01','2026-01-01','information',asset FROM fixture;
INSERT INTO organizations(id,gen_id,asset,revision,snapshot,state,status,work_id,expected,pub_seq) SELECT id,(SELECT seq FROM generations WHERE id='g'),asset,1,asset,'active','ready','',0,id FROM fixture;
INSERT INTO dependencies(organization,asset,revision,source_epoch,snapshot) SELECT 1+(id-2)/12,asset,1,0,asset FROM fixture WHERE id>1;
UPDATE generations SET state='active' WHERE id='g';DELETE FROM staging_owners WHERE kind='generation' AND id='g';INSERT OR REPLACE INTO derived_state VALUES(1,'g',1);`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := s.AcquireDelivery(ctx, DeliveryBasis{UsedOrgIDs: []int64{1}})
	if err != nil {
		t.Fatal(err)
	}
	if n := countTest(t, s, "SELECT count(*) FROM delivery_lease_members WHERE kind=0"); n != 6800 {
		t.Fatal(n)
	}
	wire, _ := json.Marshal(reply)
	if len(wire) > 256 {
		t.Fatal("lease reply scales with sources")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path, Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.advanceClockForTest(time.Minute)
	var saved contract.DeliveryLeaseResponse
	if err = json.Unmarshal(wire, &saved); err != nil {
		t.Fatal(err)
	}
	reopened.DeliveryEndpointReady()
	req := contract.DeliveryLeaseRequest{Action: "renew", LeaseID: saved.LeaseID}
	barrier, releaseBarrier, err := reopened.BeginRebuildBarrier(ctx, "test-rebuild")
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := reopened.HandleDeliveryLease(ctx, req, nil)
	barrierErr := barrier.Err()
	releaseBarrier()
	if barrierErr != nil {
		t.Fatal("lease heartbeat interrupted rebuild", barrierErr)
	}
	if err != nil || renewed.GrantedDelEpoch != saved.GrantedDelEpoch {
		t.Fatal(renewed, err)
	}
	if _, err = reopened.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "reverify", LeaseID: saved.LeaseID}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "release", LeaseID: saved.LeaseID}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.HandleDeliveryLease(ctx, req, nil); err == nil {
		t.Fatal("released lease resurrected")
	}
	if err = reopened.DrainMaintenance(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countTest(t, reopened, "SELECT count(*) FROM delivery_lease_members"); n != 0 {
		t.Fatal(n)
	}
}

func TestAlignmentVersionSpecificRedaction(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)
	prior := publishTestAsset(t, s, "doc", "old phone 1357; order 1234")
	op := operation("new-doc")
	w := stageTest(t, s, op, "doc", "1234", 2)
	w.Meta.CreatedAt = prior.CreatedAt
	w.KeepOriginal = true
	if err := s.Publish(ctx, receipt(op, w), []AssetWrite{w}); err != nil {
		t.Fatal(err)
	}
	_, ref, err := s.OriginalIdentity(ctx, "doc", false)
	if err != nil {
		t.Fatal(err)
	}
	call := func(span contract.PurgeSpan, r string) (contract.PurgeReceipt, error) {
		return s.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "span_redact", Targets: []contract.PurgeTarget{{ID: "doc", ExpectedRevision: 2, OriginalRef: r, Spans: []contract.PurgeSpan{span}}}})
	}
	originOnly := contract.PurgeSpan{AnchorVersion: "original", Selector: &domain.TextSelector{Exact: "1357"}}
	rec, err := call(originOnly, ref)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rec.Targets[0].AffectedVersions, ",") != "original" || rec.Targets[0].Revision != 2 || readTest(t, s, "doc") != "1234" {
		t.Fatal(rec)
	}
	if _, err := call(originOnly, ref); !errors.Is(err, ErrOriginalChanged) {
		t.Fatal("stale original reference", err)
	}
	_, ref, err = s.OriginalIdentity(ctx, "doc", false)
	if err != nil {
		t.Fatal(err)
	}
	a, b := 0, 4
	span := contract.PurgeSpan{AnchorVersion: "original", Selector: &domain.TextSelector{Exact: "1234", Prefix: "order "}, CounterpartMatches: []contract.CounterpartMatch{{StartRune: &a, EndRune: &b, Exact: "1234", Disposition: "preserve"}}}
	rec, err = call(span, ref)
	if err != nil || strings.Join(rec.Targets[0].AffectedVersions, ",") != "original" {
		t.Fatal(rec, err)
	}
	_, orig, err := s.OpenOriginal(ctx, "doc", false)
	if err != nil {
		t.Fatal(err)
	}
	got, e := io.ReadAll(orig)
	orig.Close()
	if e != nil || string(got) != "old phone ; order " || readTest(t, s, "doc") != "1234" {
		t.Fatal("unexpected version disposition")
	}
	for i, test := range []struct {
		body  string
		spans []contract.PurgeSpan
	}{
		{"[甲][乙]X", []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "[甲][乙]"}, Replacement: "[甲]"}, {Selector: &domain.TextSelector{Exact: "X"}, Replacement: "[乙]"}}},
		{"12123434", []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "1234"}}}},
	} {
		id := fmt.Sprintf("splice%d", i)
		publishTestAsset(t, s, id, test.body)
		if _, e := s.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "span_redact", Targets: []contract.PurgeTarget{{ID: id, ExpectedRevision: 1, Spans: test.spans}}}); e == nil || readTest(t, s, id) != test.body {
			t.Fatal("new match published", i)
		} else if !strings.Contains(e.Error(), "current") || !strings.Contains(e.Error(), "拼接") || strings.Contains(e.Error(), test.spans[0].Selector.Exact) {
			t.Fatal("redaction error must identify the version and conflict without quoting the selected text")
		}
	}
	removed, err := s.Curate(ctx, contract.CurateRequest{Action: "remove", Targets: []contract.CurateTarget{{ID: "doc", ExpectedRevision: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Curate(ctx, contract.CurateRequest{Action: "restore", ArchiveOp: removed.ArchiveOp}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "asset", Targets: []contract.PurgeTarget{{ID: "doc", ExpectedRevision: 2, ExpectedArchiveOp: removed.ArchiveOp}}}); !errors.Is(err, contract.ErrPurgeScopeChanged) {
		t.Fatal("archive ownership", err)
	}
}

func TestAlignmentDifferentDerivedDDL(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	opts := deploymentOptions()
	opts.PauseMaintenance = true
	opts.Initialize = func(ctx context.Context, s *Store, id string) error {
		_, e := s.OpenControlAuthority(ctx, testControlInitial("c", "k"))
		return e
	}
	source, err := OpenDeployment(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	publishTestAsset(t, source, "sample", "unique recovery material")
	op, err := source.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "history", Targets: []contract.PurgeTarget{{ID: "sample", ExpectedRevision: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	drainTest(t, source)
	if err := source.CreateGeneration(ctx, "g", "space"); err != nil {
		t.Fatal(err)
	}
	record := derived.Record{AssetID: "sample", AssetRevision: 1, InputsKnown: true, Status: "ready", Analysis: semantics.Analysis{Summary: "first representation"}}
	putRecord(t, source, record)
	if err := source.ActivateGeneration(ctx, "g", ""); err != nil {
		t.Fatal(err)
	}
	record.Analysis.Summary = "second representation"
	putRecord(t, source, record)
	if n := countTest(t, source, "SELECT count(*) FROM reclaim_estimates WHERE kind='organization' AND bytes>0"); n == 0 {
		t.Fatal("missing superseded organization")
	}
	const abandonedDetails = "{}"
	abandoned, err := source.Stage(ctx, "unused", StringSource("bytes still owned"), StringSource(abandonedDetails))
	if err != nil {
		t.Fatal(err)
	}
	if err = source.Abandon(ctx, abandoned); err != nil {
		t.Fatal(err)
	}
	if err = source.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", source.path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("ALTER TABLE vectors RENAME COLUMN digest TO earlier_digest; DROP VIEW searchable_assets; CREATE VIEW searchable_assets AS SELECT id FROM assets; INSERT OR REPLACE INTO store_compat VALUES('derived_schema','synthetic-previous'); PRAGMA wal_checkpoint(TRUNCATE)")
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	verification, err := InspectDeployment(ctx, root)
	if err != nil || verification.DerivedShapeIssue == "" || !verification.StructureValid {
		t.Fatal(verification.DerivedShapeIssue, err)
	}
	target := CurrentDataContract("", "", 0)
	zip := filepath.Join(t.TempDir(), "fixture.zip")
	err = WithOfflineAuthority(ctx, root, target, opts.Budget, func(s *Store, ins DeploymentInspection) error { return s.ExportArchive(ctx, zip) })
	if err != nil {
		t.Fatal(err)
	}
	restored := t.TempDir()
	if _, err = RestoreArchive(ctx, zip, restored, Options{Budget: opts.Budget}); err != nil {
		t.Fatal(err)
	}
	verify := func(path string) {
		s, err := OpenDeployment(ctx, path, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		result, err := s.Purge(ctx, contract.PurgeRequest{Action: "status", OperationID: op.OperationID})
		if err != nil || result.State != "completed" {
			t.Fatal(result, err)
		}
		if readTest(t, s, "sample") != "unique recovery material" {
			t.Fatal("content changed")
		}
	}
	verify(restored)
	err = WithOfflineAuthority(ctx, root, target, opts.Budget, func(s *Store, ins DeploymentInspection) error {
		_, err := s.OfflineDerivedRebuild(ctx, "run", target, func(s *Store) error { return s.RebuildLexicalOnly(ctx) })
		if err != nil {
			return err
		}
		if n := countTest(t, s, "SELECT count(*) FROM reclaim_estimates WHERE kind='organization'"); n != 0 {
			t.Fatal("obsolete derived accounting", n)
		}
		var pendingBytes, total int64
		err = s.view(ctx, func(q queryer) error {
			return q.QueryRowContext(ctx, "SELECT coalesce((SELECT bytes FROM reclaim_estimates WHERE kind='payload' AND id=?),0), (SELECT value FROM store_meta WHERE key='reclaim_bytes')", abandoned.ID).Scan(&pendingBytes, &total)
		})
		wantBytes := abandoned.ContentBytes + int64(len(abandonedDetails))
		if err == nil && (pendingBytes != wantBytes || total != pendingBytes) {
			return fmt.Errorf("remaining payload=%d total=%d want=%d", pendingBytes, total, wantBytes)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	verify(root)
}

func TestAlignmentStreamingLexicalVersionAndIntegrity(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)
	meta := publishTestAsset(t, s, "selected", strings.Repeat("body to verify ", 12000))
	var payload string
	err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT payload FROM assets WHERE id=?", meta.ID).Scan(&payload)
	})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := s.openSelectedPart(ctx, meta.ID, meta.Revision, payload, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err = io.ReadFull(reader, make([]byte, 256)); err != nil {
		t.Fatal(err)
	}
	op := operation("replace-selected")
	w := stageTest(t, s, op, meta.ID, "updated", 2)
	w.Meta.CreatedAt = meta.CreatedAt
	if err = s.Publish(ctx, receipt(op, w), []AssetWrite{w}); err != nil {
		t.Fatal(err)
	}
	drainTest(t, s)
	if _, err = reader.Read(make([]byte, 1)); !errors.Is(err, ErrNotFound) {
		t.Fatal("late old-version read", err)
	}
	if err = s.classifyLexicalRead(ctx, meta.ID, 1, payload, io.ErrUnexpectedEOF); !errors.Is(err, ErrNotFound) {
		t.Fatal("superseded parse error", err)
	}
	if err = s.classifyLexicalRead(ctx, meta.ID, 2, w.Payload.ID, io.ErrUnexpectedEOF); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("current failure hidden", err)
	}
	if err = s.RebuildLexicalOnly(ctx); err != nil {
		t.Fatal(err)
	}
}

func alignmentQualifier(t *testing.T, s *Store, op contract.OperationIdentity, id, target, body string) AssetWrite {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"explicit_relations": []any{map[string]string{"type": "qualifies", "target_id": target}}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.StageForAsset(context.Background(), operationKey(op), id, 0, StringSource(body), StringSource(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StageLink(context.Background(), p, ExplicitLink{Target: target, Type: "qualifies", Qualifies: true}); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	return AssetWrite{Meta: contract.AssetMeta{ID: id, Revision: 1, CreatedAt: now, UpdatedAt: now, Kind: domain.KindGeneral}, Payload: p}
}

func TestAlignmentMixedEffectInvalidationOrder(t *testing.T) {
	for _, names := range [][2]string{{"a-qualifier", "z-target"}, {"z-qualifier", "a-target"}} {
		t.Run(names[0], func(t *testing.T) {
			s := retrievalStore(t)
			stopMaintenance(s)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := s.CreateGeneration(ctx, "g", "space"); err != nil {
				t.Fatal(err)
			}
			if err := s.ActivateGeneration(ctx, "g", ""); err != nil {
				t.Fatal(err)
			}
			a, b := names[0], names[1]
			old := publishTestAsset(t, s, b, "old note 1357")
			opB := operation("update-target")
			wb := stageTest(t, s, opB, b, "current target body", 2)
			wb.Meta.CreatedAt = old.CreatedAt
			wb.KeepOriginal = true
			if err := s.Publish(ctx, receipt(opB, wb), []AssetWrite{wb}); err != nil {
				t.Fatal(err)
			}
			opA := operation("create-qualifier")
			wa := alignmentQualifier(t, s, opA, a, b, "alpha 2468 omega")
			if err := s.Publish(ctx, receipt(opA, wa), []AssetWrite{wa}); err != nil {
				t.Fatal(err)
			}
			before := putRecord(t, s, derived.Record{AssetID: b, AssetRevision: 2, InputsKnown: true, Status: "ready", Analysis: semantics.Analysis{Summary: "sample summary before qualifier revision"}})
			if _, err := s.CurrentOrganization(ctx, "g", b); err != nil {
				t.Fatalf("fixture not current: %v", err)
			}
			_, ref, err := s.OriginalIdentity(ctx, b, false)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "span_redact", Targets: []contract.PurgeTarget{
				{ID: a, ExpectedRevision: 1, Spans: []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "2468"}}}},
				{ID: b, ExpectedRevision: 2, OriginalRef: ref, Spans: []contract.PurgeSpan{{AnchorVersion: "original", Selector: &domain.TextSelector{Exact: "1357"}}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			current, err := s.CurrentOrganization(ctx, "g", b)
			t.Logf("before=%s after=%s err=%v", before.ID, current.ID, err)
			if err == nil {
				t.Errorf("qualifier change was cancelled by original-only carry-forward; old organization still current: %s", current.ID)
			}
			drainTest(t, s)
			if current, err := s.CurrentOrganization(ctx, "g", b); err == nil {
				t.Errorf("stale organization survived maintenance: %s", current.ID)
			}
		})
	}
}

func TestAlignmentHistoryDoesNotInvalidateCleanCurrentDependent(t *testing.T) {
	for _, scope := range []string{"history", "span_redact"} {
		t.Run(scope, func(t *testing.T) {
			s := retrievalStore(t)
			stopMaintenance(s)
			ctx := context.Background()
			if err := s.CreateGeneration(ctx, "g", "space"); err != nil {
				t.Fatal(err)
			}
			if err := s.ActivateGeneration(ctx, "g", ""); err != nil {
				t.Fatal(err)
			}
			publishTestAsset(t, s, "b-current", "sample current target")
			op1 := operation("old-qualifier")
			first := alignmentQualifier(t, s, op1, "a-source", "b-current", "previous source clarification")
			if err := s.Publish(ctx, receipt(op1, first), []AssetWrite{first}); err != nil {
				t.Fatal(err)
			}
			op2 := operation("replace-qualifier")
			second := stageTest(t, s, op2, "a-source", "clean current source", 2)
			second.KeepOriginal = true
			if err := s.Publish(ctx, receipt(op2, second), []AssetWrite{second}); err != nil {
				t.Fatal(err)
			}
			epoch, err := s.SourceEpoch(ctx, "a-source")
			if err != nil {
				t.Fatal(err)
			}
			before := putRecord(t, s, derived.Record{AssetID: "b-current", AssetRevision: 1, InputsKnown: true, Status: "ready", InputAssets: []semantics.CandidateReference{{ID: "a-source", Revision: 2, SourceEpoch: epoch}}, Analysis: semantics.Analysis{Summary: "accepted from the clean current source"}})
			if _, err := s.CurrentOrganization(ctx, "g", "b-current"); err != nil {
				t.Fatalf("fixture not current: %v", err)
			}
			target := contract.PurgeTarget{ID: "a-source", ExpectedRevision: 2}
			if scope == "span_redact" {
				_, ref, err := s.OriginalIdentity(ctx, target.ID, false)
				if err != nil {
					t.Fatal(err)
				}
				target.OriginalRef = ref
				target.Spans = []contract.PurgeSpan{{AnchorVersion: "original", Selector: &domain.TextSelector{Exact: "previous"}}}
			}
			if _, err := s.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: scope, Targets: []contract.PurgeTarget{target}}); err != nil {
				t.Fatal(err)
			}
			got, err := s.CurrentOrganization(ctx, "g", "b-current")
			t.Logf("current-only dependency organization=%s result=%s error=%v", before.ID, got.ID, err)
			if err != nil || got.ID != before.ID {
				t.Error("history-only outgoing qualification cleanup invalidated an accepted organization using only the current source")
			}
			drainTest(t, s)
			got, err = s.CurrentOrganization(ctx, "g", "b-current")
			if err != nil || got.ID != before.ID {
				t.Fatal(got, err)
			}
		})
	}
}

func TestAlignmentOfflineRebuildLeaseOrganizationIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	opts := deploymentOptions()
	opts.Budget = testCompatBudget(t)
	opts.PauseMaintenance = true
	opts.Initialize = func(ctx context.Context, s *Store, _ string) error {
		_, err := s.OpenControlAuthority(ctx, testControlInitial("c", "k"))
		return err
	}
	s, err := OpenDeployment(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	publishTestAsset(t, s, "sample", "unchanged source body")
	build := func(s *Store, g, summary string) (OrganizationVersion, error) {
		if err := s.CreateGeneration(ctx, g, "space"); err != nil {
			return OrganizationVersion{}, err
		}
		raw, err := json.Marshal(derived.Record{AssetID: "sample", AssetRevision: 1, InputsKnown: true, Status: "ready", Analysis: semantics.Analysis{Summary: summary}})
		if err != nil {
			return OrganizationVersion{}, err
		}
		v, err := s.StageOrganization(ctx, g, StringSource(raw))
		if err != nil {
			return v, err
		}
		if err := s.PublishOrganization(ctx, v); err != nil {
			return v, err
		}
		return v, s.ActivateGeneration(ctx, g, "")
	}
	old, err := build(s, "old-generation", "old derived material")
	if err != nil {
		t.Fatal(err)
	}
	oid, err := strconv.ParseInt(old.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.AcquireDelivery(ctx, DeliveryBasis{UsedOrgIDs: []int64{oid}})
	if err != nil {
		t.Fatal(err)
	}
	stamped, err := s.AcquireDelivery(ctx, DeliveryBasis{HasStamp: true, Generation: old.Generation, UsedOrgIDs: []int64{oid}})
	if err != nil {
		t.Fatal(err)
	}
	path := s.path
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, e := db.Exec("ALTER TABLE vectors RENAME COLUMN digest TO earlier_digest; INSERT OR REPLACE INTO store_compat VALUES('derived_schema','sample-previous'); PRAGMA wal_checkpoint(TRUNCATE)")
	if err := errors.Join(e, db.Close()); err != nil {
		t.Fatal(err)
	}
	var next OrganizationVersion
	target := CurrentDataContract("", "", 0)
	err = WithOfflineAuthority(ctx, root, target, opts.Budget, func(source *Store, _ DeploymentInspection) error {
		_, err := source.OfflineDerivedRebuild(ctx, "run", target, func(candidate *Store) error {
			var err error
			next, err = build(candidate, "new-generation", "new derived material")
			return err
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenDeployment(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.DeliveryEndpointReady()
	if _, err := reopened.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "renew", LeaseID: lease.LeaseID}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "renew", LeaseID: stamped.LeaseID}, nil); err != nil {
		t.Fatal(err)
	}
	_, stampedErr := reopened.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "reverify", LeaseID: stamped.LeaseID}, nil)
	if stampedErr == nil {
		t.Error("stamped control unexpectedly accepted")
	}
	t.Logf("stamped control rejection: %v", stampedErr)
	_, err = reopened.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "reverify", LeaseID: lease.LeaseID}, nil)
	t.Logf("old org=%s/%s new org=%s/%s; same database=%s reverify=%v", old.Generation, old.ID, next.Generation, next.ID, filepath.Base(path), err)
	if err == nil {
		t.Fatal("old material reverified against a different derived generation after organization ID reuse")
	}
}

func TestAlignmentProjectionJournalCleanup(t *testing.T) {
	s := retrievalStore(t)
	id, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	path, err := s.copyPath(id)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+"-journal", []byte("synthetic projection journal"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.removeCopyFiles(id); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(path + "-journal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestAlignmentCompleteVersionRedaction(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)
	first := publishTestAsset(t, s, "both", "original sample")
	op := operation("edit current")
	w := stageTest(t, s, op, "both", "current sample", 2)
	w.KeepOriginal = true
	w.Meta.CreatedAt = first.CreatedAt
	if err := s.Publish(ctx, receipt(op, w), []AssetWrite{w}); err != nil {
		t.Fatal(err)
	}
	_, ref, err := s.OriginalIdentity(ctx, "both", false)
	if err != nil {
		t.Fatal(err)
	}
	erase := func(version, body string) (contract.PurgeReceipt, error) {
		return s.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "span_redact", Targets: []contract.PurgeTarget{{ID: "both", ExpectedRevision: 2, OriginalRef: ref, Spans: []contract.PurgeSpan{{AnchorVersion: version, Selector: &domain.TextSelector{Exact: body}}}}}})
	}
	rec, err := erase("original", "original sample")
	if err != nil || len(rec.Targets) != 1 || rec.Targets[0].Revision != 2 || strings.Join(rec.Targets[0].AffectedVersions, ",") != "original" {
		t.Fatal(rec, err)
	}
	_, r, err := s.OpenOriginal(ctx, "both", false)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := io.ReadAll(r)
	r.Close()
	if err != nil || len(empty) != 0 || readTest(t, s, "both") != "current sample" {
		t.Fatal("version mismatch", err)
	}
	_, ref, err = s.OriginalIdentity(ctx, "both", false)
	if err != nil {
		t.Fatal(err)
	}
	rec, err = erase("current", "current sample")
	if err != nil || rec.Targets[0].Revision != 3 || readTest(t, s, "both") != "" {
		t.Fatal(rec, err)
	}
	if _, err = s.Stage(ctx, "ordinary", StringSource(""), nil); err == nil {
		t.Fatal("empty ordinary write accepted")
	}
}

func TestAlignmentLeaseRenewalComparesPublicIdentity(t *testing.T) {
	ctx := context.Background()
	s := retrievalStore(t)
	stopMaintenance(s)
	acquire := func() contract.DeliveryLeaseResponse {
		r, err := s.AcquireDelivery(ctx, DeliveryBasis{})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	old := acquire()
	var seq int64
	if err := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT seq FROM delivery_leases WHERE id=?", old.LeaseID).Scan(&seq)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "release", LeaseID: old.LeaseID}, nil); err != nil {
		t.Fatal(err)
	}
	drainTest(t, s)
	current := acquire()
	if current.LeaseID == old.LeaseID {
		t.Fatal("public lease identity reused")
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		// A renewal can arrive at its final transaction after the prior row was retired.
		result, err := tx.ExecContext(ctx, renewDeliverySQL, s.runEpoch, s.now().Add(time.Minute).UnixMilli(), seq, old.LeaseID, s.runEpoch, s.now().UnixMilli(), s.runEpoch, true)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if n != 0 {
			t.Fatal("late renewal changed another lease")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.HandleDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "reverify", LeaseID: current.LeaseID}, nil); err != nil {
		t.Fatal(err)
	}
}
