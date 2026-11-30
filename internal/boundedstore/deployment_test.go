package boundedstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
)

func deploymentOptions() DeploymentOptions {
	b, _ := resourcebudget.New(16*resourcebudget.MiB, resourcebudget.MiB)
	return DeploymentOptions{Options: Options{Budget: b}}
}

func testCompatBudget(t *testing.T) *resourcebudget.Budget {
	t.Helper()
	b, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func testControlInitial(comp, kern string) contract.ControlState {
	return contract.ControlState{
		Schema:                 contract.ControlStateSchema,
		Revision:               1,
		ActiveComposition:      comp,
		ActiveKernelGeneration: kern,
	}
}

func assertActiveMarkerFormat(t *testing.T, root, wantFormat string) {
	t.Helper()
	var m struct {
		Format string `json:"format"`
	}
	if err := readSmallJSON(filepath.Join(root, "assets", "manifest.json"), &m); err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	if m.Format != wantFormat {
		t.Fatalf("manifest format = %q, want %q", m.Format, wantFormat)
	}
}

func TestDeploymentIdentityDoesNotTakeActiveWriterLock(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "资料 #1")
	o := deploymentOptions()
	o.Initialize = func(ctx context.Context, s *Store, _ string) error {
		_, err := s.OpenControlAuthority(ctx, contract.ControlState{Schema: contract.ControlStateSchema, Revision: 1, ActiveComposition: "composition", ActiveKernelGeneration: "kernel"})
		return err
	}
	s, err := OpenDeployment(ctx, root, o)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 0; i < 2; i++ {
		state, err := ReadDeploymentIdentity(ctx, root)
		if err != nil || state.InformationControl == nil || state.InformationControl.SystemID == "" || state.ActiveComposition != "composition" {
			t.Fatal(state, err)
		}
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err = ReadDeploymentIdentity(ctx, missing); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err = os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("inspection created missing data", err)
	}
}

func TestDeploymentResumesEveryInitBoundary(t *testing.T) {
	for _, phase := range []string{"intent", "isolated-marker", "pointer", "activated", "cleaned"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			interrupted := errors.New("power loss")
			makeOpts := func(stopAt string) DeploymentOptions {
				o := deploymentOptions()
				o.VectorSpace = "space-init"
				o.Initialize = func(ctx context.Context, s *Store, _ string) error {
					if _, err := s.OpenControlAuthority(ctx, contract.ControlState{
						Schema: contract.ControlStateSchema, Revision: 1, ActiveComposition: "comp", ActiveKernelGeneration: "kern",
					}); err != nil {
						return err
					}
					return s.InitializeDeploymentSpace(ctx, "space-init")
				}
				if stopAt != "" {
					o.checkpoint = func(p string) error {
						if p == stopAt {
							return interrupted
						}
						return nil
					}
				}
				return o
			}
			s, err := OpenDeployment(ctx, root, makeOpts(phase))
			if s != nil {
				_ = s.Close()
			}
			if !errors.Is(err, interrupted) {
				t.Fatalf("expected %v at %s, got %v", interrupted, phase, err)
			}
			s, err = OpenDeployment(ctx, root, makeOpts(""))
			if err != nil {
				t.Fatalf("resume after %s failed: %v", phase, err)
			}
			if _, err := os.Stat(filepath.Join(root, ".init.json")); !errors.Is(err, os.ErrNotExist) {
				_ = s.Close()
				t.Fatalf(".init.json remained after clean resume: %v", err)
			}
			if lock, err := LockDirectory(filepath.Join(root, "assets", ".ownward.lock")); err == nil {
				_ = lock.Close()
				_ = s.Close()
				t.Fatal("second opener acquired lock while active store held lock")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			assertActiveMarkerFormat(t, root, ActiveMarkerFormat)
		})
	}
}

func TestDeploymentRejectsNonBlankUnownedOrLegacyDirectoryWithoutMutation(t *testing.T) {
	cases := map[string]func(t *testing.T, root string){
		"orphan-stores-dir": func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "stores", "orphan"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"old-flatfile-assets": func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "assets"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "assets", "information.jsonl"), []byte(`{"operation":"create"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"old-derived-state": func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "state"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "state", "current.json"), []byte(`{"generation":"g1"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"arbitrary-user-file": func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("precious user file"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, populate := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			populate(t, root)

			ins, err := InspectDeployment(ctx, root)
			if err != nil {
				t.Fatalf("InspectDeployment returned unexpected error: %v", err)
			}
			if ins.Kind != DeploymentUnsupported {
				t.Fatalf("expected DeploymentUnsupported for %s, got %+v", name, ins)
			}

			s, oErr := OpenDeployment(ctx, root, deploymentOptions())
			if s != nil {
				_ = s.Close()
			}
			if oErr == nil {
				t.Fatalf("expected OpenDeployment to reject non-blank directory %s", name)
			}
			if _, statErr := os.Stat(filepath.Join(root, "storage.json")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("rejected OpenDeployment created storage.json in %s", name)
			}
			if name != "orphan-stores-dir" {
				if _, statErr := os.Stat(filepath.Join(root, "stores")); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("rejected OpenDeployment created stores/ in %s", name)
				}
			}
		})
	}
}

func TestOpenRejectsHistoricalDevFormat1AndFutureFormatsZeroMutation(t *testing.T) {
	ctx := context.Background()
	budget := testCompatBudget(t)

	cases := map[string]string{
		"dev-format1-missing-store-compat": `
PRAGMA page_size=16384; PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL;
CREATE TABLE store_meta(key TEXT PRIMARY KEY, value INTEGER NOT NULL) WITHOUT ROWID;
INSERT INTO store_meta VALUES('format',1);
CREATE TABLE payloads(id TEXT PRIMARY KEY);
PRAGMA wal_checkpoint(TRUNCATE);`,
		"dev-format1-text-organizations-pk": `
PRAGMA page_size=16384; PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL;
` + schema + lexicalSchema + organizationJobsSchema + `
CREATE TABLE derived_reclaim(kind TEXT NOT NULL,id TEXT NOT NULL,reason TEXT NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID;
CREATE TABLE generations(id TEXT PRIMARY KEY, space TEXT NOT NULL, state TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE derived_state(singleton INTEGER PRIMARY KEY CHECK(singleton=1), generation TEXT NOT NULL, epoch INTEGER NOT NULL);
CREATE TABLE organizations(id TEXT PRIMARY KEY, asset TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'active') WITHOUT ROWID;
CREATE TABLE organization_headers(organization TEXT PRIMARY KEY, data BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE organization_chunks(organization TEXT NOT NULL, ordinal INTEGER NOT NULL, bytes BLOB NOT NULL, PRIMARY KEY(organization,ordinal)) WITHOUT ROWID;
CREATE TABLE vectors(organization TEXT PRIMARY KEY, data BLOB NOT NULL, digest BLOB NOT NULL) WITHOUT ROWID;
CREATE TABLE vector_blocks(id TEXT PRIMARY KEY, state TEXT NOT NULL DEFAULT 'ready');
CREATE TABLE vector_filter_pages(block TEXT NOT NULL, level INTEGER NOT NULL, page INTEGER NOT NULL, PRIMARY KEY(block,level,page)) WITHOUT ROWID;
CREATE TABLE graph_links(organization TEXT NOT NULL, ordinal INTEGER NOT NULL, PRIMARY KEY(organization,ordinal)) WITHOUT ROWID;
CREATE TABLE graph_units(organization TEXT NOT NULL, id TEXT NOT NULL, PRIMARY KEY(organization,id)) WITHOUT ROWID;
CREATE TABLE navigation_cursors(id TEXT PRIMARY KEY, expires INTEGER NOT NULL) WITHOUT ROWID;
` + maintenanceSchema + `
PRAGMA wal_checkpoint(TRUNCATE);`,
		"future-format-7": `
PRAGMA page_size=16384; PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL;
CREATE TABLE store_meta(key TEXT PRIMARY KEY, value INTEGER NOT NULL) WITHOUT ROWID;
INSERT INTO store_meta VALUES('format',7);
PRAGMA wal_checkpoint(TRUNCATE);`,
	}

	for name, ddl := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			storeID := "111111111111111111111111111111111111111111111111"
			dbDir := filepath.Join(root, "stores", storeID)
			if err := os.MkdirAll(dbDir, 0o700); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(dbDir, "ownward.sqlite")
			db, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(ddl); err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
			_ = db.Close()
			beforeBytes, err := os.ReadFile(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "assets"), 0o700); err != nil {
				t.Fatal(err)
			}
			markerBytes, _ := json.Marshal(storagePointer{Format: ActiveMarkerFormat, ID: storeID})
			if err := os.WriteFile(filepath.Join(root, "assets", "manifest.json"), markerBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			ptrBytes, _ := json.Marshal(storagePointer{Format: StorageFormatV1, ID: storeID})
			if err := os.WriteFile(filepath.Join(root, "storage.json"), ptrBytes, 0o600); err != nil {
				t.Fatal(err)
			}

			ins, iErr := InspectDeployment(ctx, root)
			if iErr != nil {
				t.Fatalf("InspectDeployment failed: %v", iErr)
			}
			if name == "future-format-7" {
				if ins.SQLiteFormat != 7 {
					t.Fatalf("expected SQLiteFormat=7, got %+v", ins)
				}
			} else if ins.StructureValid {
				t.Fatalf("expected StructureValid=false for %s, got %+v", name, ins)
			}

			s, oErr := Open(ctx, dbPath, Options{Budget: budget, PauseMaintenance: true})
			if s != nil {
				_ = s.Close()
			}
			if oErr == nil {
				t.Fatalf("expected Open to reject %s", name)
			}
			afterBytes, err := os.ReadFile(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(beforeBytes, afterBytes) {
				t.Fatalf("rejected Open mutated SQLite file for %s (%d -> %d bytes)", name, len(beforeBytes), len(afterBytes))
			}
		})
	}
}

func TestOpenRejectsCommittedWALStoreZeroMutation(t *testing.T) {
	ctx := context.Background()
	budget := testCompatBudget(t)

	// Build a valid v1 main DB on disk, then commit format=7 ONLY into an uncheckpointed WAL!
	srcDir := t.TempDir()
	sValid, err := Open(ctx, filepath.Join(srcDir, "valid.sqlite"), Options{Budget: budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := sValid.Close(); err != nil {
		t.Fatal(err)
	}

	rawOpen, err := sql.Open("sqlite", filepath.Join(srcDir, "valid.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	rawOpen.SetMaxOpenConns(1)
	if _, err := rawOpen.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; UPDATE store_meta SET value=7 WHERE key='format';"); err != nil {
		_ = rawOpen.Close()
		t.Fatal(err)
	}
	mainBefore, mErr := os.ReadFile(filepath.Join(srcDir, "valid.sqlite"))
	walBefore, wErr := os.ReadFile(filepath.Join(srcDir, "valid.sqlite-wal"))
	_ = rawOpen.Close()
	if mErr != nil || wErr != nil || len(walBefore) == 0 {
		t.Fatalf("failed to construct committed WAL fixture: mainErr=%v walErr=%v walLen=%d", mErr, wErr, len(walBefore))
	}

	isoDir := t.TempDir()
	dbPath := filepath.Join(isoDir, "ownward.sqlite")
	if err := os.WriteFile(dbPath, mainBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath+"-wal", walBefore, 0o600); err != nil {
		t.Fatal(err)
	}

	sRefused, oErr := Open(ctx, dbPath, Options{Budget: budget, PauseMaintenance: true})
	if sRefused != nil {
		_ = sRefused.Close()
	}
	if oErr == nil {
		t.Fatal("expected Open to replay committed WAL and reject format=7")
	}

	mainAfter, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	walAfter, err := os.ReadFile(dbPath + "-wal")
	if err != nil {
		t.Fatalf("rejected Open unlinked committed WAL: %v", err)
	}
	if !bytes.Equal(mainBefore, mainAfter) {
		t.Fatalf("rejected Open mutated main DB (%d -> %d bytes)", len(mainBefore), len(mainAfter))
	}
	if !bytes.Equal(walBefore, walAfter) {
		t.Fatalf("rejected Open mutated WAL (%d -> %d bytes)", len(walBefore), len(walAfter))
	}
	if _, shmErr := os.Stat(dbPath + "-shm"); !errors.Is(shmErr, os.ErrNotExist) {
		t.Fatalf("rejected Open left unexpected -shm file: %v", shmErr)
	}
}

func TestOpenCrashDuringWALPrecheckLeavesZeroUnregisteredCopy(t *testing.T) {
	ctx := context.Background()
	if childPath := os.Getenv("OWNWARD_TEST_WAL_PRECHECK_CRASH_DB"); childPath != "" {
		testInspectShapeQueryerHook = func(q queryer) queryer {
			os.Exit(73)
			return q
		}
		s, err := Open(ctx, childPath, Options{Budget: deploymentOptions().Budget, PauseMaintenance: true})
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("expected crash hook to exit 73 before Open returned: %v", err)
	}

	root := t.TempDir()
	base := filepath.Join(root, "base.sqlite")
	s, err := Open(ctx, base, Options{Budget: deploymentOptions().Budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	putRetrievalAsset(t, s, domain.Information{ID: "precheck-crash-asset", Revision: 1, Content: "Sensitive record that must never leak into unregistered copies"})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	raw, err := sql.Open("sqlite", filepath.ToSlash(base))
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; UPDATE store_meta SET value=value+1 WHERE key='run_epoch';"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	storeDir := filepath.Join(root, "isolated")
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	dbPath := filepath.Join(storeDir, "ownward.sqlite")
	for _, ext := range []string{"", "-wal"} {
		b, rErr := os.ReadFile(base + ext)
		if rErr != nil || len(b) == 0 {
			_ = raw.Close()
			t.Fatalf("read %s: %v", ext, rErr)
		}
		if wErr := os.WriteFile(dbPath+ext, b, 0o600); wErr != nil {
			_ = raw.Close()
			t.Fatal(wErr)
		}
	}
	_ = raw.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenCrashDuringWALPrecheckLeavesZeroUnregisteredCopy$")
	cmd.Env = append(os.Environ(), "OWNWARD_TEST_WAL_PRECHECK_CRASH_DB="+dbPath)
	out, cErr := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(cErr, &exitErr) || exitErr.ExitCode() != 73 {
		t.Fatalf("unexpected child exit %v: %s", cErr, out)
	}

	if matches, _ := filepath.Glob(filepath.Join(storeDir, ".open-precheck-*")); len(matches) != 0 {
		t.Fatalf("WAL precheck created unregistered disk copy on crash: %v", matches)
	}

	reopened, err := Open(ctx, dbPath, Options{Budget: deploymentOptions().Budget, PauseMaintenance: true})
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	_ = reopened.Close()
}

func TestOpenRejectsUnsupportedStorePreservingAllSiblingEntriesAndHotJournal(t *testing.T) {
	ctx := context.Background()

	// 1. Sibling ordinary user entries (including .open-precheck-* and scratch/) stay 100% intact on rejection.
	dir := t.TempDir()
	badDB := filepath.Join(dir, "ownward.sqlite")
	rawBad, err := sql.Open("sqlite", filepath.ToSlash(badDB))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawBad.Exec("CREATE TABLE store_meta(key TEXT PRIMARY KEY, value INTEGER); INSERT INTO store_meta VALUES('format', 7);"); err != nil {
		_ = rawBad.Close()
		t.Fatal(err)
	}
	_ = rawBad.Close()

	siblingNote := filepath.Join(dir, ".open-precheck-notes")
	siblingSub := filepath.Join(dir, ".open-precheck-archive", "note.txt")
	siblingScratch := filepath.Join(dir, "scratch", "user-draft.txt")
	for _, p := range []string{siblingNote, siblingSub, siblingScratch} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("unrelated synthetic note"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if sBad, oErr := Open(ctx, badDB, Options{Budget: deploymentOptions().Budget, PauseMaintenance: true}); oErr == nil {
		_ = sBad.Close()
		t.Fatal("expected unsupported format=7 DB to be rejected")
	}
	for _, p := range []string{siblingNote, siblingSub, siblingScratch} {
		got, rErr := os.ReadFile(p)
		if rErr != nil || string(got) != "unrelated synthetic note" {
			t.Fatalf("rejected Open destroyed or altered unowned sibling %s: err=%v content=%q", p, rErr, got)
		}
	}
	if _, lockErr := os.Stat(filepath.Join(dir, ".ownward.lock")); !errors.Is(lockErr, os.ErrNotExist) {
		t.Fatalf("rejected Open left .ownward.lock in unowned dir: %v", lockErr)
	}

	// 2. Real SQLite hot rollback journal (-journal): ordinary Open requires exclusive recovery
	// via registered isolated copy (ErrNeedsExclusiveRecovery), touching 0 bytes of main DB or -journal
	// and leaving zero lock residue.
	jrnlRoot := t.TempDir()
	srcJrnlDB := filepath.Join(jrnlRoot, "source.sqlite")
	sValid, err := Open(ctx, srcJrnlDB, Options{Budget: deploymentOptions().Budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	putRetrievalAsset(t, sValid, domain.Information{ID: "jrnl-asset", Revision: 1, Content: "Committed asset before crash"})
	if err := sValid.Close(); err != nil {
		t.Fatal(err)
	}

	rawJ, err := sql.Open("sqlite", filepath.ToSlash(srcJrnlDB))
	if err != nil {
		t.Fatal(err)
	}
	rawJ.SetMaxOpenConns(1)
	if _, err := rawJ.Exec("PRAGMA journal_mode=DELETE;"); err != nil {
		_ = rawJ.Close()
		t.Fatal(err)
	}
	if _, err := rawJ.Exec("UPDATE store_meta SET value=7 WHERE key='format';"); err != nil {
		_ = rawJ.Close()
		t.Fatal(err)
	}
	if _, err := rawJ.Exec("PRAGMA cache_size=1; BEGIN EXCLUSIVE; UPDATE store_meta SET value=1 WHERE key='format'; CREATE TABLE flush_spill2(id INT PRIMARY KEY, pad BLOB); INSERT INTO flush_spill2 VALUES(1, zeroblob(32768)), (2, zeroblob(32768));"); err != nil {
		_ = rawJ.Close()
		t.Fatal(err)
	}
	rejDir := filepath.Join(jrnlRoot, "reject-hotjrnl")
	if err := os.MkdirAll(rejDir, 0o700); err != nil {
		_ = rawJ.Close()
		t.Fatal(err)
	}
	rejDB := filepath.Join(rejDir, "ownward.sqlite")
	mainBefore, err := os.ReadFile(srcJrnlDB)
	if err != nil {
		_ = rawJ.Close()
		t.Fatal(err)
	}
	jrnlBefore, err := os.ReadFile(srcJrnlDB + "-journal")
	if err != nil || len(jrnlBefore) == 0 {
		_ = rawJ.Close()
		t.Fatalf("read hot journal: %v", err)
	}
	_ = rawJ.Close()
	if err := os.WriteFile(rejDB, mainBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rejDB+"-journal", jrnlBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	sRej, rErr := Open(ctx, rejDB, Options{Budget: deploymentOptions().Budget, PauseMaintenance: true})
	if rErr == nil {
		_ = sRej.Close()
		t.Fatal("expected hot-journal Open without isolated recovery to return ErrNeedsExclusiveRecovery")
	}
	if !errors.Is(rErr, ErrNeedsExclusiveRecovery) {
		t.Fatalf("expected ErrNeedsExclusiveRecovery on hot-journal Open, got %v", rErr)
	}
	mainAfter, err := os.ReadFile(rejDB)
	if err != nil {
		t.Fatal(err)
	}
	jrnlAfter, err := os.ReadFile(rejDB + "-journal")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mainBefore, mainAfter) || !bytes.Equal(jrnlBefore, jrnlAfter) {
		t.Fatalf("rejected hot-journal Open mutated main DB or -journal")
	}
	if _, lockErr := os.Stat(filepath.Join(rejDir, ".ownward.lock")); !errors.Is(lockErr, os.ErrNotExist) {
		t.Fatalf("rejected hot-journal Open left .ownward.lock: %v", lockErr)
	}
}

type readonlyRecoveryFault struct{}

func (readonlyRecoveryFault) Error() string { return "injected SQLite readonly recovery" }
func (readonlyRecoveryFault) Code() int     { return 264 }

type readonlyFaultQuery struct {
	queryer
	hits *int
}

func (q readonlyFaultQuery) QueryContext(ctx context.Context, sqlStr string, args ...any) (*sql.Rows, error) {
	*q.hits++
	return nil, readonlyRecoveryFault{}
}

func TestNativeRecoveryAtProductionBudgetAndWalReadonlyRecoveryPropagation(t *testing.T) {
	ctx := context.Background()

	// 1. 27.6 MiB hot rollback journal (384 * 64 KiB chunks) at 20 MiB production budget:
	//    - preverifyExistingSQLiteFile returns ErrNeedsExclusiveRecovery immediately with 0 held budget;
	//    - CopyQuiescentStore recovers all 384 original chunks natively inside dstDir within the 20 MiB budget
	//      while leaving srcDir main DB and -journal 100% byte-for-byte untouched!
	d := t.TempDir()
	src := filepath.Join(d, "src.sqlite")
	s, err := Open(ctx, src, Options{Budget: deploymentOptions().Budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.ToSlash(src))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec("PRAGMA journal_mode=DELETE; PRAGMA cache_size=4; BEGIN; INSERT INTO payloads(id,operation,state,content_bytes,details_bytes) VALUES('p','p','published',25165824,0); WITH RECURSIVE a(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM a WHERE n<383) INSERT INTO content_chunks(payload,part,ordinal,bytes) SELECT 'p',0,n,zeroblob(65536) FROM a; COMMIT;"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("BEGIN IMMEDIATE; UPDATE content_chunks SET bytes=randomblob(length(bytes)) WHERE payload='p';"); err != nil {
		t.Fatal(err)
	}
	prodSrcDir := filepath.Join(d, "product-src")
	if err := os.MkdirAll(prodSrcDir, 0o700); err != nil {
		t.Fatal(err)
	}
	prodDB := filepath.Join(prodSrcDir, "ownward.sqlite")
	for _, ext := range []string{"", "-journal"} {
		b, rErr := os.ReadFile(src + ext)
		if rErr != nil || len(b) == 0 {
			t.Fatalf("read %s: %v", ext, rErr)
		}
		if wErr := os.WriteFile(prodDB+ext, b, 0o600); wErr != nil {
			t.Fatal(wErr)
		}
	}
	_, _ = raw.Exec("ROLLBACK")
	srcMainBefore, _ := os.ReadFile(prodDB)
	srcJrnlBefore, _ := os.ReadFile(prodDB + "-journal")

	prodBudget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(srcJrnlBefore)) <= 20*resourcebudget.MiB {
		t.Fatalf("expected hot journal > 20 MiB budget, got %d", len(srcJrnlBefore))
	}
	c, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
	defer cancel()
	pErr := preverifyExistingSQLiteFile(c, prodDB, Options{Budget: prodBudget})
	if !errors.Is(pErr, ErrNeedsExclusiveRecovery) {
		t.Fatalf("expected ErrNeedsExclusiveRecovery, got %v", pErr)
	}
	if prodBudget.Used() != 0 {
		t.Fatalf("expected 0 budget retained after preflight, got %d", prodBudget.Used())
	}

	isolatedDst := filepath.Join(d, "isolated-dst")
	if err := os.MkdirAll(isolatedDst, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{"", "-journal"} {
		if err := copyRegularFile(ctx, prodDB+ext, filepath.Join(isolatedDst, "ownward.sqlite"+ext)); err != nil {
			t.Fatal(err)
		}
	}
	if err := recoverCopiedSQLiteWAL(ctx, filepath.Join(isolatedDst, "ownward.sqlite")); err != nil {
		t.Fatalf("isolated copy recovery failed at 20 MiB budget: %v", err)
	}
	if prodBudget.Used() != 0 {
		t.Fatalf("expected 0 budget retained after isolated recovery, got %d", prodBudget.Used())
	}
	srcMainAfter, _ := os.ReadFile(prodDB)
	srcJrnlAfter, _ := os.ReadFile(prodDB + "-journal")
	if !bytes.Equal(srcMainBefore, srcMainAfter) || !bytes.Equal(srcJrnlBefore, srcJrnlAfter) {
		t.Fatalf("isolated copy recovery mutated source DB or -journal")
	}
	recovered, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(isolatedDst, "ownward.sqlite"))+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var original int
	if err := recovered.QueryRow("SELECT count(*) FROM content_chunks WHERE bytes=zeroblob(length(bytes))").Scan(&original); err != nil {
		_ = recovered.Close()
		t.Fatal(err)
	}
	_ = recovered.Close()
	if original != 384 {
		t.Fatalf("expected all 384 original 64 KiB chunks recovered, got %d", original)
	}

	// 2. WAL SQLITE_READONLY_RECOVERY (264) when no -journal exists MUST return ErrNeedsExclusiveRecovery (never nil!).
	walPath := filepath.Join(t.TempDir(), "ownward.sqlite")
	sWal, err := Open(ctx, walPath, Options{Budget: deploymentOptions().Budget, PauseMaintenance: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = sWal.Close()
	wConn, err := sql.Open("sqlite", filepath.ToSlash(walPath))
	if err != nil {
		t.Fatal(err)
	}
	defer wConn.Close()
	if _, err := wConn.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; UPDATE store_meta SET value=value+1 WHERE key='run_epoch'"); err != nil {
		t.Fatal(err)
	}
	hits := 0
	testInspectShapeQueryerHook = func(q queryer) queryer { return readonlyFaultQuery{q, &hits} }
	defer func() { testInspectShapeQueryerHook = nil }()
	wErr := preverifyExistingSQLiteFile(ctx, walPath, Options{Budget: deploymentOptions().Budget, PauseMaintenance: true})
	if hits != 1 || !errors.Is(wErr, ErrNeedsExclusiveRecovery) {
		t.Fatalf("expected hits=1 and ErrNeedsExclusiveRecovery on WAL readonly recovery, got hits=%d err=%v", hits, wErr)
	}
}

func TestDeploymentAllowsRuntimeStartupShellAndRejectsUnknownRuntimeFile(t *testing.T) {
	ctx := context.Background()

	shellRoot := t.TempDir()
	rtDir := filepath.Join(shellRoot, "runtime")
	if err := os.MkdirAll(rtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"service.lock", "mcp-service.lock", "mcp-service.log"} {
		if err := os.WriteFile(filepath.Join(rtDir, name), []byte("startup"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ins, err := InspectDeployment(ctx, shellRoot)
	if err != nil || ins.Kind != DeploymentFresh {
		t.Fatalf("expected DeploymentFresh for product runtime startup shell, got %+v err=%v", ins, err)
	}
	s, err := OpenDeployment(ctx, shellRoot, deploymentOptions())
	if err != nil {
		t.Fatalf("OpenDeployment rejected product runtime startup shell: %v", err)
	}
	_ = s.Close()
	if _, err := os.Stat(filepath.Join(shellRoot, "storage.json")); err != nil {
		t.Fatalf("expected storage.json published on startup shell: %v", err)
	}

	for _, rel := range []string{
		filepath.Join("runtime", "service-probing.flag"),
		filepath.Join("protected", "service.json"),
		filepath.Join("runtime", "alien.txt"),
		filepath.Join("runtime", "stream-family-archive", "personal-note.txt"),
		"notes.txt",
	} {
		alienRoot := t.TempDir()
		target := filepath.Join(alienRoot, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("user"), 0o600); err != nil {
			t.Fatal(err)
		}
		if sBad, badErr := OpenDeployment(ctx, alienRoot, deploymentOptions()); badErr == nil {
			_ = sBad.Close()
			t.Fatalf("expected OpenDeployment to reject unknown entry %s", rel)
		}
		if _, err := os.Stat(filepath.Join(alienRoot, "storage.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected OpenDeployment created storage.json for %s: %v", rel, err)
		}
		if _, err := os.Stat(filepath.Join(alienRoot, "assets")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected OpenDeployment created assets/ inside unowned dir (%s): %v", rel, err)
		}
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "user" {
			t.Fatalf("rejected OpenDeployment altered %s: %v %q", rel, err, got)
		}
	}
}
