package assembly

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/composition"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	_ "modernc.org/sqlite"
)

type testSpaceVector struct {
	spaceID    string
	dims       int
	embedCalls atomic.Int64
}

func (v *testSpaceVector) Name() string { return "test-space-vector" }
func (v *testSpaceVector) Space() embedding.Space {
	return embedding.Space{ID: v.spaceID, Dimensions: v.dims}
}
func (v *testSpaceVector) EmbedDocuments(ctx context.Context, values []string) ([][]float32, error) {
	v.embedCalls.Add(int64(len(values)))
	h := embedding.HashForTesting{Dimensions: v.dims}
	return h.EmbedDocuments(ctx, values)
}
func (v *testSpaceVector) EmbedQuery(ctx context.Context, value string) ([]float32, error) {
	h := embedding.HashForTesting{Dimensions: v.dims}
	return h.EmbedQuery(ctx, value)
}
func (v *testSpaceVector) Close() error { return nil }

func buildTestManifestVariant(t *testing.T, name, spaceID string, dims int, accessTag, kernelTag string) (composition.Manifest, *testSpaceVector) {
	t.Helper()
	vec := &testSpaceVector{spaceID: spaceID, dims: dims}
	repository := t.TempDir()
	for _, def := range contract.Definitions() {
		writeTestFile(t, repository, def.Source, def.ID+"/v1")
	}
	var components []composition.Component
	for _, role := range []string{"authority-substrate", "semantic", "vector", "product-rules", "kernel", "access", "assembly"} {
		path := filepath.ToSlash(filepath.Join("components", role+".txt"))
		content := role + "-v1"
		if role == "access" && accessTag != "" {
			content = role + "-" + accessTag
		}
		if role == "kernel" && kernelTag != "" {
			content = role + "-" + kernelTag
		}
		writeTestFile(t, repository, path, content)
		cfg := map[string]any{"test_role": role}
		switch role {
		case "authority-substrate":
			cfg["storage_format"] = boundedstore.StorageFormatV1
			cfg["sqlite_format"] = boundedstore.CurrentSQLiteFormat
			cfg["asset_schema"] = boundedstore.AssetSchemaV1
			cfg["owner_work_schema"] = boundedstore.OwnerWorkSchemaV1
			cfg["control_schema"] = contract.ControlStateSchema
		case "kernel":
			cfg["mode"] = string(Collaborative)
			cfg["derived_schema"] = boundedstore.CurrentDerivedSchema
			cfg["derived_layout"] = boundedstore.CurrentDerivedLayout
		case "vector":
			cfg["bundle_schema"] = embedding.ManifestSchema
			cfg["capability"] = vec.Name()
			cfg["space"] = vec.Space().ID
			cfg["dimensions"] = vec.Space().Dimensions
		case "assembly":
			cfg["product_semantics"] = string(Collaborative)
			cfg["entry"] = activeAssemblyEntry
			cfg["activation"] = activeAssemblyActivation
		}
		components = append(components, composition.Component{
			Role:    role,
			Content: []composition.Content{{Name: role, Path: path}},
			Config:  cfg,
		})
	}
	sealed, err := composition.Seal(repository, composition.Manifest{
		Schema:     composition.ManifestSchema,
		Name:       name,
		Components: components,
	})
	if err != nil {
		t.Fatal(err)
	}
	return sealed, vec
}

func openVariantRuntime(t *testing.T, dataDir string, m composition.Manifest, vec contract.VectorCapability) (*Runtime, error) {
	t.Helper()
	res := resources{
		openVector: func(string, composition.Manifest) (contract.VectorCapability, error) {
			return vec, nil
		},
	}
	return openBoundedWith(Request{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  t.TempDir(),
	}, m, res)
}

func TestAllSixCompatibilityScenariosAndUpgradeFlow(t *testing.T) {
	ctx := context.Background()
	eq := embedding.VerifiedEquivalences()[0]

	// Seed source deployment with Space = eq.Source (512 dims) and 2 assets + vectors.
	dataDir := filepath.Join(t.TempDir(), "library")
	mV1, vecV1 := buildTestManifestVariant(t, "v1", eq.Source, eq.Dimensions, "ui-1", "kern-1")
	r1, err := openVariantRuntime(t, dataDir, mV1, vecV1)
	if err != nil {
		t.Fatal(err)
	}
	ownerTok, err := r1.UserControl().InitializeOwner("owner")
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
	a1, err := r1.Product().Create(ownerCtx, contract.CreateInput{Kind: domain.KindGeneral, Content: "first note about architecture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r1.Product().Create(ownerCtx, contract.CreateInput{Kind: domain.KindGeneral, Content: "second note about compatibility"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r1.Kernel().Maintain(ownerCtx, false); err != nil {
		t.Fatal(err)
	}
	stampBeforePatch, err := r1.Streaming().Store.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := r1.Close(); err != nil {
		t.Fatal(err)
	}

	// Scenario 1: UI / access patch -> ActionDirectOpen, 0 copy, business_write_seq UNTOUCHED!
	mUIPatch, vecUIPatch := buildTestManifestVariant(t, "v1-ui-patch", eq.Source, eq.Dimensions, "ui-2", "kern-1")
	dcUI, err := BuildDataContract(mUIPatch, Collaborative)
	if err != nil {
		t.Fatal(err)
	}
	ins1, err := boundedstore.InspectDeployment(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	v1 := AssessCompatibility(ins1, dcUI)
	if v1.Action != ActionDirectOpen {
		t.Fatalf("Scenario 1 expected ActionDirectOpen, got %+v", v1)
	}
	rUI, err := openVariantRuntime(t, dataDir, mUIPatch, vecUIPatch)
	if err != nil {
		t.Fatalf("Scenario 1 direct open failed: %v", err)
	}
	stampAfterUI, err := rUI.Streaming().Store.StoreStamp(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stampAfterUI.BusinessWriteSeq != stampBeforePatch.BusinessWriteSeq {
		t.Fatalf("Scenario 1 direct open audit bump poisoned business_write_seq: before=%d after=%d", stampBeforePatch.BusinessWriteSeq, stampAfterUI.BusinessWriteSeq)
	}
	if err := rUI.Close(); err != nil {
		t.Fatal(err)
	}

	// Scenario 2: Kernel non-layout patch -> ActionDirectOpen!
	mKernPatch, vecKernPatch := buildTestManifestVariant(t, "v1-kern-patch", eq.Source, eq.Dimensions, "ui-2", "kern-2")
	rKern, err := openVariantRuntime(t, dataDir, mKernPatch, vecKernPatch)
	if err != nil {
		t.Fatalf("Scenario 2 kernel patch direct open failed: %v", err)
	}
	if err := rKern.Close(); err != nil {
		t.Fatal(err)
	}

	// Scenario 3: Verified CompatibleSpaceRelabel (eq.Source -> eq.Target) with --keep-rollback!
	mRelabel, vecRelabel := buildTestManifestVariant(t, "v2-relabel", eq.Target, eq.Dimensions, "ui-2", "kern-2")
	// Default open MUST fail closed with ErrUpgradeRequired!
	if _, err := openVariantRuntime(t, dataDir, mRelabel, vecRelabel); !errors.Is(err, ErrUpgradeRequired) {
		t.Fatalf("Scenario 3 expected ErrUpgradeRequired on direct open, got %v", err)
	}
	upRes, err := ExecuteUpgrade(ctx, UpgradeRequest{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  t.TempDir(),
		KeepRollback:     true,
		Manifest:         &mRelabel,
		Vector:           vecRelabel,
	})
	if err != nil {
		t.Fatalf("Scenario 3 CompatibleSpaceRelabel ExecuteUpgrade failed: %v", err)
	}
	if !slices.Contains(upRes.Reasons, ReasonCompatibleSpaceRelabel) || !upRes.RollbackAvailable || !upRes.PostWriteRollback {
		t.Fatalf("Scenario 3 unexpected upgrade result: %+v", upRes)
	}
	if vecRelabel.embedCalls.Load() != 0 {
		t.Fatalf("Scenario 3 CompatibleSpaceRelabel unexpectedly ran re-embedding (%d calls)", vecRelabel.embedCalls.Load())
	}
	// Open upgraded store, write a NEW business asset AFTER switch, then perform lossless bidirectional rollback!
	rRel, err := openVariantRuntime(t, dataDir, mRelabel, vecRelabel)
	if err != nil {
		t.Fatalf("Scenario 3 open upgraded failed: %v", err)
	}
	aPost, err := rRel.Product().Create(ownerCtx, contract.CreateInput{Kind: domain.KindGeneral, Content: "written after relabel switch"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rRel.Close(); err != nil {
		t.Fatal(err)
	}
	rbRes, err := RollbackUpgrade(ctx, UpgradeRequest{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		Manifest:         &mRelabel,
		Vector:           vecRelabel,
	})
	if err != nil {
		t.Fatalf("Scenario 3 bidirectional post-write rollback failed: %v", err)
	}
	if rbRes.Status != "rolled_back" {
		t.Fatalf("unexpected rollback result: %+v", rbRes)
	}
	// Verify old mKernPatch opens rolled-back store AND retains aPost (lossless bidirectional rollback!).
	rBack, err := openVariantRuntime(t, dataDir, mKernPatch, vecKernPatch)
	if err != nil {
		t.Fatalf("open after bidirectional rollback failed: %v", err)
	}
	if got, err := rBack.Product().ReadInformation(ownerCtx, aPost.Information.ID); err != nil || !strings.Contains(got.Information.Content, "written after relabel switch") {
		t.Fatalf("post-switch asset lost during bidirectional rollback: got=%+v err=%v", got, err)
	}
	if err := rBack.Close(); err != nil {
		t.Fatal(err)
	}

	// Scenario 4: Incompatible VectorSpaceRebuild -> zero-write rollback succeeds, post-write rollback FAILS CLOSED!
	mVecNew, vecNew := buildTestManifestVariant(t, "v3-newspace", "emb_totally_different_space_99999999", 512, "ui-3", "kern-3")
	upVec, err := ExecuteUpgrade(ctx, UpgradeRequest{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  t.TempDir(),
		KeepRollback:     true,
		Manifest:         &mVecNew,
		Vector:           vecNew,
	})
	if err != nil {
		t.Fatalf("Scenario 4 VectorSpaceRebuild failed: %v", err)
	}
	if !slices.Contains(upVec.Reasons, ReasonVectorSpaceRebuild) || upVec.PostWriteRollback {
		t.Fatalf("Scenario 4 unexpected result: %+v", upVec)
	}
	// Zero-write rollback MUST succeed!
	if _, err := RollbackUpgrade(ctx, UpgradeRequest{DataDir: dataDir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(), Manifest: &mVecNew, Vector: vecNew}); err != nil {
		t.Fatalf("Scenario 4 zero-write rollback failed: %v", err)
	}
	// Re-upgrade with --keep-rollback, make 1 business write -> post-write rollback MUST FAIL CLOSED!
	if _, err := ExecuteUpgrade(ctx, UpgradeRequest{DataDir: dataDir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(), KeepRollback: true, Manifest: &mVecNew, Vector: vecNew}); err != nil {
		t.Fatal(err)
	}
	rNew, err := openVariantRuntime(t, dataDir, mVecNew, vecNew)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rNew.Product().Create(ownerCtx, contract.CreateInput{Kind: domain.KindGeneral, Content: "irreversible write after vector rebuild"}); err != nil {
		t.Fatal(err)
	}
	if err := rNew.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := RollbackUpgrade(ctx, UpgradeRequest{DataDir: dataDir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(), Manifest: &mVecNew, Vector: vecNew}); !errors.Is(err, ErrRollbackBlockedByPostSwitchWrites) {
		t.Fatalf("Scenario 4 expected ErrRollbackBlockedByPostSwitchWrites, got %v", err)
	}
	// CommitUpgrade cleanly deletes old rollback copy & upgrade.json.
	if _, err := CommitUpgrade(ctx, UpgradeRequest{DataDir: dataDir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(), Manifest: &mVecNew, Vector: vecNew}); err != nil {
		t.Fatalf("Scenario 4 CommitUpgrade failed: %v", err)
	}
	if _, err := os.Stat(boundedstore.UpgradeJournalPath(dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("upgrade.json survived CommitUpgrade")
	}

	// Verify original asset a1 survived ALL upgrades intact!
	rCheck, err := openVariantRuntime(t, dataDir, mVecNew, vecNew)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rCheck.Product().ReadInformation(ownerCtx, a1.Information.ID); err != nil || !strings.Contains(got.Information.Content, "first note about architecture") {
		t.Fatalf("asset a1 corrupted across upgrades: %+v err=%v", got, err)
	}
	storeAfterUpgrades := rCheck.Streaming().Store.StoreID()
	_ = rCheck.Close()

	// Scenario 5: Unsupported sub-v1 format (< MinSQLiteFormat) -> ActionReject, 0 bytes modified!
	dbSub := filepath.Join(dataDir, "stores", storeAfterUpgrades, "ownward.sqlite")
	rawDBSub, err := sql.Open("sqlite", filepath.ToSlash(dbSub))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDBSub.ExecContext(ctx, "UPDATE store_meta SET value=0 WHERE key='format'; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
		t.Fatal(err)
	}
	_ = rawDBSub.Close()
	verdictSub, _, err := PlanUpgrade(ctx, UpgradeRequest{DataDir: dataDir, ProductSemantics: Collaborative, Manifest: &mVecNew, Vector: vecNew})
	if err != nil {
		t.Fatal(err)
	}
	if verdictSub.Action != ActionReject {
		t.Fatalf("Scenario 5 expected ActionReject for sub-v1 format 0, got %+v", verdictSub)
	}

	// Scenario 6: Future format (> CurrentSQLiteFormat) -> ActionReject, 0 bytes modified!
	db7 := filepath.Join(dataDir, "stores", storeAfterUpgrades, "ownward.sqlite")
	rawDB7, err := sql.Open("sqlite", filepath.ToSlash(db7))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB7.ExecContext(ctx, "UPDATE store_meta SET value=? WHERE key='format'; PRAGMA wal_checkpoint(TRUNCATE);", boundedstore.CurrentSQLiteFormat+1); err != nil {
		t.Fatal(err)
	}
	_ = rawDB7.Close()

	verdict7, _, err := PlanUpgrade(ctx, UpgradeRequest{DataDir: dataDir, ProductSemantics: Collaborative, Manifest: &mVecNew, Vector: vecNew})
	if err != nil {
		t.Fatal(err)
	}
	if verdict7.Action != ActionReject {
		t.Fatalf("Scenario 6 expected ActionReject for future format, got %+v", verdict7)
	}
	if _, err := ExecuteUpgrade(ctx, UpgradeRequest{DataDir: dataDir, ProductSemantics: Collaborative, Manifest: &mVecNew, Vector: vecNew}); !errors.Is(err, ErrIncompatibleStore) {
		t.Fatalf("Scenario 6 ExecuteUpgrade expected ErrIncompatibleStore, got %v", err)
	}
}

type mockLiveHarness struct {
	t                             *testing.T
	dataDir                       string
	mu                            sync.Mutex
	runtime                       *Runtime
	probingRuntime                *Runtime
	admitting                     bool
	serviceIdentity               string
	compositionID                 string
	executable                    string
	noExecutable                  bool
	legacyProtocol                bool
	lastRestartedOldExe           string
	probing                       bool
	failUpdateEntry               bool
	failAdmitOnce                 bool
	admitFailInjected             bool
	entryUpdatedCount             int
	entryRestored                 bool
	stopCount                     atomic.Int32
	restartOldCount               atomic.Int32
	targetManifest                composition.Manifest
	targetVector                  contract.VectorCapability
	onStartProbing                func()
	onStopUnmanaged               func(*Runtime) error
	onRestartOld                  func(string) error
	onUpdateEntrypoints           func(*boundedstore.UpgradeJournal) error
	onRestoreEntrypoints          func(boundedstore.UpgradeJournal) error
	onAfterFlipBeforeAdmitPersist func(*Runtime)
	onAfterDirectAdmit            func(*Runtime) error
}

func (m *mockLiveHarness) ProbeStatus(ctx context.Context) (LiveServiceStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.probingRuntime != nil {
		return LiveServiceStatus{
			Alive:               true,
			ServiceIdentity:     m.serviceIdentity,
			CompositionIdentity: m.compositionID,
			UpgradeProtocol:     "v1",
			Admitting:           m.admitting,
			Probing:             m.probing,
			PID:                 4242,
		}, nil
	}
	if m.runtime != nil {
		exe := m.executable
		if exe == "" && !m.noExecutable {
			exe = "mock-old-service.exe"
		}
		proto := "v1"
		if m.legacyProtocol {
			proto = ""
		}
		return LiveServiceStatus{
			Alive:               true,
			ServiceIdentity:     m.serviceIdentity,
			CompositionIdentity: m.compositionID,
			UpgradeProtocol:     proto,
			Admitting:           m.admitting,
			PID:                 4241,
			Executable:          exe,
		}, nil
	}
	return LiveServiceStatus{Alive: false}, nil
}

func (m *mockLiveHarness) InspectLive(ctx context.Context) (boundedstore.DeploymentInspection, bool, error) {
	m.mu.Lock()
	r := m.probingRuntime
	if r == nil {
		r = m.runtime
	}
	m.mu.Unlock()
	if r == nil {
		return boundedstore.DeploymentInspection{}, false, nil
	}
	ins, err := boundedstore.InspectDeployment(ctx, m.dataDir, boundedstore.InspectOptions{LockHeld: true})
	if err != nil {
		return boundedstore.DeploymentInspection{}, false, err
	}
	return ins, true, nil
}

func (m *mockLiveHarness) AcquireServiceLock(ctx context.Context) (io.Closer, error) {
	p := filepath.Join(m.dataDir, "runtime", "mcp-service.lock")
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	return boundedstore.LockDirectory(p)
}

func (m *mockLiveHarness) StopUnmanaged(ctx context.Context) error {
	m.stopCount.Add(1)
	m.mu.Lock()
	r := m.runtime
	onStop := m.onStopUnmanaged
	m.runtime = nil
	m.mu.Unlock()
	if r != nil {
		if onStop != nil {
			if err := onStop(r); err != nil {
				_ = r.Close()
				return err
			}
		}
		return r.Close()
	}
	return nil
}

func (m *mockLiveHarness) StartSession(ctx context.Context, req boundedstore.UpgradeJournal) (boundedstore.UpgradeSessionInfo, error) {
	m.mu.Lock()
	r := m.runtime
	m.mu.Unlock()
	return r.Streaming().Store.StartUpgradeSession(ctx, req)
}

func (m *mockLiveHarness) ResumeSession(sessionID, fenceToken string) {}

func (m *mockLiveHarness) WatchSession(ctx context.Context, sessionID string) (bool, error) {
	m.mu.Lock()
	r := m.runtime
	m.mu.Unlock()
	return r.Streaming().Store.WatchUpgradeSession(ctx, sessionID)
}

func (m *mockLiveHarness) AdvanceProgress(ctx context.Context, sessionID, fenceToken, nextPhase, copyState string) error {
	m.mu.Lock()
	r := m.runtime
	m.mu.Unlock()
	return r.Streaming().Store.AdvanceUpgradeProgress(ctx, sessionID, fenceToken, nextPhase, copyState)
}

func (m *mockLiveHarness) ManifestPage(ctx context.Context, cursor string, limit int) ([]boundedstore.ManifestDiffItem, string, uint64, error) {
	m.mu.Lock()
	r := m.runtime
	m.mu.Unlock()
	return r.Streaming().Store.ManifestDiffPage(ctx, cursor, limit)
}

func (m *mockLiveHarness) ReadEmbeddingInput(ctx context.Context, assetID string, revision uint64) (boundedstore.EmbeddingInput, error) {
	m.mu.Lock()
	r := m.runtime
	m.mu.Unlock()
	return r.Streaming().Store.ReadEmbeddingInput(ctx, assetID, revision, core.MaxRawEmbeddingBytes)
}

func (m *mockLiveHarness) StartProbingService(ctx context.Context, executable string) (string, int, error) {
	if m.onStartProbing != nil {
		m.onStartProbing()
	}
	res := resources{
		openVector: func(string, composition.Manifest) (contract.VectorCapability, error) {
			return m.targetVector, nil
		},
	}
	r, err := openBoundedWith(Request{
		DataDir:          m.dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  m.t.TempDir(),
		AllowProbingOpen: true,
	}, m.targetManifest, res)
	if err != nil {
		return "", 0, err
	}
	m.mu.Lock()
	m.probingRuntime = r
	m.serviceIdentity = "svc-probing-" + m.targetManifest.Identity[:8]
	m.compositionID = m.targetManifest.Identity
	m.admitting = false
	m.probing = true
	sid := m.serviceIdentity
	m.mu.Unlock()
	return sid, 4242, nil
}

func (m *mockLiveHarness) StopProbingService(ctx context.Context) error {
	m.mu.Lock()
	r := m.probingRuntime
	m.probingRuntime = nil
	m.probing = false
	m.mu.Unlock()
	if r != nil {
		return r.Close()
	}
	return nil
}

func (m *mockLiveHarness) AdmitLive(ctx context.Context, opID, targetStoreID, serviceIdentity string) (boundedstore.AdmitResult, error) {
	m.mu.Lock()
	r := m.probingRuntime
	if r == nil {
		r = m.runtime
	}
	failOnce := m.failAdmitOnce && !m.admitFailInjected
	if failOnce {
		m.admitFailInjected = true
	}
	m.mu.Unlock()

	if failOnce {
		// Simulate R6-1 #2: gate flipped & a business write landed, then crash BEFORE Admitted=true persisted!
		m.mu.Lock()
		m.admitting = true
		m.mu.Unlock()
		if m.onAfterFlipBeforeAdmitPersist != nil {
			m.onAfterFlipBeforeAdmitPersist(r)
		}
		return boundedstore.AdmitResult{}, errors.New("simulated crash right after admitting flip before Admitted persisted")
	}
	if strings.TrimSpace(opID) == "" {
		// Mirror cmd/ownward/information_control.go /admit direct-handover / target-restore path.
		m.mu.Lock()
		if m.serviceIdentity != "" && serviceIdentity != "" && serviceIdentity != m.serviceIdentity {
			m.mu.Unlock()
			return boundedstore.AdmitResult{}, errors.New("service identity mismatch")
		}
		if targetStoreID != "" && r.Streaming().Store.StoreID() != "" && targetStoreID != r.Streaming().Store.StoreID() {
			m.mu.Unlock()
			return boundedstore.AdmitResult{}, errors.New("target store mismatch")
		}
		admitSvc := serviceIdentity
		if admitSvc == "" {
			admitSvc = m.serviceIdentity
		}
		m.admitting = true
		m.probing = false
		m.runtime = r
		m.probingRuntime = nil
		afterDirect := m.onAfterDirectAdmit
		m.mu.Unlock()
		if admitSvc != "" && r != nil {
			if err := r.Streaming().Store.RecordDirectHandoverAdmitted(ctx, admitSvc); err != nil {
				return boundedstore.AdmitResult{}, err
			}
		}
		if r != nil {
			r.Streaming().Store.EnableForgetCompletion()
		}
		if afterDirect != nil {
			if err := afterDirect(r); err != nil {
				return boundedstore.AdmitResult{}, err
			}
		}
		return boundedstore.AdmitResult{Admitted: true, Finalized: true, Phase: "direct"}, nil
	}
	res, err := r.Streaming().Store.AdmitUpgrade(ctx, opID, targetStoreID, serviceIdentity, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.admitting
	}, func() error {
		m.mu.Lock()
		m.admitting = true
		m.probing = false
		m.runtime = r
		m.probingRuntime = nil
		m.mu.Unlock()
		return nil
	})
	return res, err
}

func (m *mockLiveHarness) CommitLive(ctx context.Context) (boundedstore.AdmitResult, error) {
	m.mu.Lock()
	r := m.runtime
	m.mu.Unlock()
	return r.Streaming().Store.CommitUpgradeJournal(ctx)
}

func (m *mockLiveHarness) MarkEntryUpdatedLive(ctx context.Context, opID string) (boundedstore.AdmitResult, error) {
	m.mu.Lock()
	r := m.runtime
	if r == nil {
		r = m.probingRuntime
	}
	m.mu.Unlock()
	return r.Streaming().Store.MarkUpgradeEntryUpdated(ctx, opID)
}

func (m *mockLiveHarness) SyncActivationLive(ctx context.Context, opID string, act boundedstore.UpgradeActivation, entryState string) (boundedstore.AdmitResult, error) {
	m.mu.Lock()
	r := m.runtime
	if r == nil {
		r = m.probingRuntime
	}
	m.mu.Unlock()
	if r == nil {
		return boundedstore.AdmitResult{}, errors.New("no live runtime for SyncActivationLive")
	}
	return r.Streaming().Store.SyncUpgradeActivation(ctx, opID, act, entryState)
}

func (m *mockLiveHarness) UpdateEntrypoints(ctx context.Context, journal *boundedstore.UpgradeJournal) error {
	m.mu.Lock()
	cb := m.onUpdateEntrypoints
	fail := m.failUpdateEntry
	m.mu.Unlock()
	if cb != nil {
		if err := cb(journal); err != nil {
			return err
		}
		m.mu.Lock()
		m.entryUpdatedCount++
		m.mu.Unlock()
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if fail {
		return errors.New("injected shortcut/entry failure at A2")
	}
	m.entryUpdatedCount++
	return nil
}

func (m *mockLiveHarness) RestoreEntrypoints(ctx context.Context, journal boundedstore.UpgradeJournal) error {
	m.mu.Lock()
	cb := m.onRestoreEntrypoints
	m.mu.Unlock()
	if cb != nil {
		if err := cb(journal); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.entryRestored = true
	m.mu.Unlock()
	return nil
}

func (m *mockLiveHarness) RestartOldService(ctx context.Context, oldExecutable string) error {
	m.restartOldCount.Add(1)
	m.mu.Lock()
	m.lastRestartedOldExe = oldExecutable
	m.mu.Unlock()
	if m.onRestartOld != nil {
		return m.onRestartOld(oldExecutable)
	}
	return nil
}

func TestUpgradeFaultInjectionsEveryBoundary(t *testing.T) {
	ctx := context.Background()
	eq := embedding.VerifiedEquivalences()[0]

	seed := func(t *testing.T) (string, composition.Manifest, *testSpaceVector, composition.Manifest, *testSpaceVector, string) {
		dir := filepath.Join(t.TempDir(), "lib")
		m1, v1 := buildTestManifestVariant(t, "fi-v1", eq.Source, eq.Dimensions, "ui-1", "k-1")
		m2, v2 := buildTestManifestVariant(t, "fi-v2", eq.Target, eq.Dimensions, "ui-2", "k-2")
		r, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := r.UserControl().InitializeOwner("owner")
		if err != nil {
			t.Fatal(err)
		}
		octx := informationcontrol.Authenticate(ctx, tok)
		if _, err := r.Product().Create(octx, contract.CreateInput{Kind: domain.KindGeneral, Content: "fault injection payload"}); err != nil {
			t.Fatal(err)
		}
		_, _ = r.Kernel().Maintain(octx, false)
		_ = r.Close()
		return dir, m1, v1, m2, v2, tok
	}

	// Fault 1: Crash during copying -> CancelUpgrade cleans copy & restores assets/manifest.json!
	t.Run("CrashCopyingThenCancel", func(t *testing.T) {
		dir, m1, v1, m2, v2, _ := seed(t)
		_, err := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir:          dir,
			ProductSemantics: Collaborative,
			VectorBundleDir:  t.TempDir(),
			Manifest:         &m2,
			Vector:           v2,
			FaultHook: func(phase string) error {
				if phase == boundedstore.UpgradePhaseCopying {
					return errors.New("injected crash in copying")
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("expected injected crash")
		}
		// While isolated, assets/manifest.json MUST hold upgrading-v1 (locking out legacy binaries!).
		ins, err := boundedstore.InspectDeployment(ctx, dir)
		if err != nil || ins.MarkerFormat != boundedstore.UpgradingMarkerFormat {
			t.Fatalf("expected upgrading-v1 lockout marker, got %+v err=%v", ins, err)
		}
		if _, err := CancelUpgrade(ctx, UpgradeRequest{DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(), Manifest: &m2, Vector: v2}); err != nil {
			t.Fatalf("CancelUpgrade failed: %v", err)
		}
		insAfter, err := boundedstore.InspectDeployment(ctx, dir)
		if err != nil || insAfter.MarkerFormat != boundedstore.ActiveMarkerFormat || insAfter.HasUpgradeJournal {
			t.Fatalf("expected clean restore after cancel, got %+v err=%v", insAfter, err)
		}
		// Original m1 opens cleanly!
		r, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatalf("original v1 failed to open after cancel: %v", err)
		}
		_ = r.Close()
	})

	// Fault 2: Crash during verifying & publishing -> resume finishes forward cleanly!
	for _, crashPhase := range []string{boundedstore.UpgradePhaseVerifying, "publishing_between_pointers"} {
		t.Run("Crash_"+crashPhase+"_ThenResume", func(t *testing.T) {
			dir, _, _, m2, v2, _ := seed(t)
			_, err := ExecuteUpgrade(ctx, UpgradeRequest{
				DataDir:          dir,
				ProductSemantics: Collaborative,
				VectorBundleDir:  t.TempDir(),
				Manifest:         &m2,
				Vector:           v2,
				FaultHook: func(phase string) error {
					if phase == crashPhase {
						return errors.New("injected crash in " + crashPhase)
					}
					return nil
				},
			})
			if err == nil {
				t.Fatalf("expected injected crash at %s", crashPhase)
			}
			res, err := ExecuteUpgrade(ctx, UpgradeRequest{
				DataDir:          dir,
				ProductSemantics: Collaborative,
				VectorBundleDir:  t.TempDir(),
				Manifest:         &m2,
				Vector:           v2,
			})
			if err != nil || !res.Finalized {
				t.Fatalf("resume after %s failed: res=%+v err=%v", crashPhase, res, err)
			}
			r, err := openVariantRuntime(t, dir, m2, v2)
			if err != nil {
				t.Fatalf("v2 open after resume failed: %v", err)
			}
			_ = r.Close()
		})
	}

	// Fault 3: Failure at A2 UpdateEntrypoints (desktop_install) -> probing stopped, EntryState=pending, RollbackSource retained -> retry finishes joint commit!
	t.Run("FailA2EntryUpdateThenRetry", func(t *testing.T) {
		dir, _, _, m2, v2, _ := seed(t)
		h := &mockLiveHarness{t: t, dataDir: dir, targetManifest: m2, targetVector: v2, failUpdateEntry: true}
		defer func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) }()

		req := UpgradeRequest{
			DataDir:          dir,
			ProductSemantics: Collaborative,
			VectorBundleDir:  t.TempDir(),
			Manifest:         &m2,
			Vector:           v2,
			Activation:       boundedstore.UpgradeActivation{Kind: "desktop_install", NewExecutable: "fake-v2.exe", NewDesktopState: json.RawMessage(`{}`)},
			Live:             h,
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected A2 entry update failure")
		}
		j, err := boundedstore.ReadUpgradeJournal(dir)
		if err != nil || j.EntryState != boundedstore.EntryStatePending || j.RollbackSourceState != boundedstore.RollbackStateRetained {
			t.Fatalf("expected EntryState=pending & RollbackSourceState=retained after A2 failure, got %+v err=%v", j, err)
		}
		// Fix shortcut failure and retry -> MUST restart probing service, update entry, admit, and auto-commit!
		h.failUpdateEntry = false
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil || !res.Finalized || h.entryUpdatedCount != 1 {
			t.Fatalf("retry after A2 failure did not converge: res=%+v count=%d err=%v", res, h.entryUpdatedCount, err)
		}
	})

	// Fault 4 (R6-1 #2): Crash during admitting_handoff AFTER gate flipped + business write BEFORE Admitted=true persisted -> forward retry succeeds!
	t.Run("R6_1_CrashAfterFlipWithBusinessWriteThenResume", func(t *testing.T) {
		dir, _, _, m2, v2, tok := seed(t)
		octx := informationcontrol.Authenticate(ctx, tok)
		h := &mockLiveHarness{
			t:              t,
			dataDir:        dir,
			targetManifest: m2,
			targetVector:   v2,
			failAdmitOnce:  true,
			onAfterFlipBeforeAdmitPersist: func(r *Runtime) {
				_, _ = r.Product().Create(octx, contract.CreateInput{Kind: domain.KindGeneral, Content: "write after flip before persist"})
			},
		}
		defer func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) }()

		req := UpgradeRequest{
			DataDir:          dir,
			ProductSemantics: Collaborative,
			VectorBundleDir:  t.TempDir(),
			Manifest:         &m2,
			Vector:           v2,
			Activation:       boundedstore.UpgradeActivation{Kind: "desktop_install", NewExecutable: "fake-v2.exe", NewDesktopState: json.RawMessage(`{}`)},
			Live:             h,
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected simulated crash in /admit")
		}
		// Resume forward -> idempotent /admit completes and cleans old copy!
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil || !res.Finalized {
			t.Fatalf("R6-1 #2 forward resume failed: res=%+v err=%v", res, err)
		}
	})
}

func TestRegimeBOnlineUpgradeLeaseReleaseAndConcurrentForget(t *testing.T) {
	ctx := context.Background()

	// Subtest A: Regime B online upgrade with concurrent write + lease release -> detects write_seq delta & uses sibling <final-id>!
	t.Run("ConcurrentWriteAndLeaseReleaseUsesSiblingFinalCatchUp", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "regime-b")
		m1, v1 := buildTestManifestVariant(t, "rb-v1", "emb_rb_space_old_1111111111111111", 512, "ui-1", "k-1")
		m2, v2 := buildTestManifestVariant(t, "rb-v2", "emb_rb_space_new_2222222222222222", 512, "ui-2", "k-2")

		r1, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := r1.UserControl().InitializeOwner("owner")
		if err != nil {
			t.Fatal(err)
		}
		octx := informationcontrol.Authenticate(ctx, tok)
		if _, err := r1.Product().Create(octx, contract.CreateInput{Kind: domain.KindGeneral, Content: "initial online doc"}); err != nil {
			t.Fatal(err)
		}
		_, _ = r1.Kernel().Maintain(octx, false)

		h := &mockLiveHarness{
			t:               t,
			dataDir:         dir,
			runtime:         r1,
			admitting:       true,
			serviceIdentity: "svc-old-v1",
			compositionID:   m1.Identity,
			targetManifest:  m2,
			targetVector:    v2,
		}
		defer func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) }()

		var liveAssetID string
		res, err := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir:          dir,
			ProductSemantics: Collaborative,
			VectorBundleDir:  t.TempDir(),
			Manifest:         &m2,
			Vector:           v2,
			Activation:       boundedstore.UpgradeActivation{Kind: "cli", NewExecutable: "fake-v2.exe"},
			Live:             h,
			FaultHook: func(phase string) error {
				if phase == "before_progress_prepared" {
					// Perform a concurrent business write on the live v1 service while Regime B pre-warms!
					created, cErr := r1.Product().Create(octx, contract.CreateInput{Kind: domain.KindGeneral, Content: "concurrent write during regime B online upgrade"})
					if cErr != nil {
						return cErr
					}
					liveAssetID = created.Information.ID
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("Regime B online upgrade failed: %v", err)
		}
		if res.Mode != boundedstore.UpgradeModeCollaborativeOnline || !res.Finalized {
			t.Fatalf("unexpected Regime B result: %+v", res)
		}
		// Verify concurrent live write survived on the switched v2 live service!
		if got, err := h.runtime.Product().ReadInformation(octx, liveAssetID); err != nil || !strings.Contains(got.Information.Content, "concurrent write during regime B") {
			t.Fatalf("concurrent write lost during Regime B switch: %+v err=%v", got, err)
		}
	})

	// Subtest B: Regime B online upgrade + concurrent forget -> immediate revocation & 0 residual copies!
	t.Run("ConcurrentForgetRevokesRegimeBSessionAndDeletesCopies", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "regime-b-forget")
		m1, v1 := buildTestManifestVariant(t, "rbf-v1", "emb_rbf_space_old_111111111111111", 512, "ui-1", "k-1")
		m2, v2 := buildTestManifestVariant(t, "rbf-v2", "emb_rbf_space_new_222222222222222", 512, "ui-2", "k-2")

		r1, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := r1.UserControl().InitializeOwner("owner")
		if err != nil {
			t.Fatal(err)
		}
		octx := informationcontrol.Authenticate(ctx, tok)
		secret, err := r1.Product().Create(octx, contract.CreateInput{Kind: domain.KindGeneral, Content: "top secret forgotten mid-upgrade"})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = r1.Kernel().Maintain(octx, false)
		srcStoreID := r1.Streaming().Store.StoreID()

		h := &mockLiveHarness{
			t:               t,
			dataDir:         dir,
			runtime:         r1,
			admitting:       true,
			serviceIdentity: "svc-old-v1",
			compositionID:   m1.Identity,
			targetManifest:  m2,
			targetVector:    v2,
		}
		defer func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) }()

		_, err = ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir:          dir,
			ProductSemantics: Collaborative,
			VectorBundleDir:  t.TempDir(),
			Manifest:         &m2,
			Vector:           v2,
			Activation:       boundedstore.UpgradeActivation{Kind: "cli", NewExecutable: "fake-v2.exe"},
			Live:             h,
			FaultHook: func(phase string) error {
				if phase == "before_progress_prepared" {
					// Execute real forget on live source store while Regime B holds candidate!
					if fErr := r1.Streaming().Store.StageForget(ctx, "forget-rb-mid", []boundedstore.ForgetTarget{{ID: secret.Information.ID, Revision: secret.Information.Revision}}); fErr != nil {
						return fErr
					}
					return r1.Streaming().Store.CommitForget(ctx, "forget-rb-mid")
				}
				return nil
			},
		})
		if err == nil {
			t.Fatal("expected Regime B upgrade to abort when live forget revokes session")
		}
		t.Logf("Regime B abort error: %v", err)
		// DrainMaintenance on live source MUST remove EVERY non-active store directory!
		if err := r1.Streaming().Store.DrainMaintenance(ctx); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(filepath.Join(dir, "stores"))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != srcStoreID {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("residual forgotten candidate copy left behind: %v (expected only %s)", names, srcStoreID)
		}
		// Keep budget import referenced cleanly.
		_ = resourcebudget.MiB
	})
}

type stopCrashWrapper struct {
	*mockLiveHarness
	once   bool
	owner  context.Context
	lateID string
	revoke bool
}

func (w *stopCrashWrapper) StopUnmanaged(ctx context.Context) error {
	if w.once {
		w.once = false
		note, err := w.runtime.Product().Create(w.owner, contract.CreateInput{
			Kind:    domain.KindGeneral,
			Content: "late write accepted immediately before source stop",
		})
		if err != nil {
			return err
		}
		w.lateID = note.Information.ID
		if err := w.mockLiveHarness.StopUnmanaged(ctx); err != nil {
			return err
		}
		j, err := boundedstore.ReadUpgradeJournal(w.dataDir)
		if err != nil {
			return err
		}
		if w.revoke && j.SessionID != "" {
			if revPath, rErr := boundedstore.SessionRevokedPath(w.dataDir, j.SessionID); rErr == nil {
				_ = os.WriteFile(revPath, []byte("revoked\n"), 0o600)
			}
		}
		if err := boundedstore.WriteIsolationMarker(w.dataDir, boundedstore.UpgradingMarkerFormat, j.TargetID); err != nil {
			return err
		}
		return errors.New("injected coordinator crash after source stop and upgrading-v1 marker")
	}
	return w.mockLiveHarness.StopUnmanaged(ctx)
}

type probeFailWrapper struct {
	*mockLiveHarness
	once bool
}

func (p *probeFailWrapper) StartProbingService(ctx context.Context, exe string) (string, int, error) {
	id, pid, err := p.mockLiveHarness.StartProbingService(ctx, exe)
	if err == nil && p.once {
		p.once = false
		return id, pid, errors.New("injected health check failure with probing service alive")
	}
	return id, pid, err
}

func TestStep5RegressionsR8(t *testing.T) {
	ctx := context.Background()

	seedLive := func(t *testing.T, targetSpace string) (*mockLiveHarness, UpgradeRequest, context.Context, composition.Manifest, *testSpaceVector) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "library")
		m1, v1 := buildTestManifestVariant(t, "r8-src", "emb_r8_source_space_111111111111", 512, "a", "a")
		m2, v2 := buildTestManifestVariant(t, "r8-dst", targetSpace, 512, "b", "a")
		r, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := r.UserControl().InitializeOwner("r8-owner")
		if err != nil {
			t.Fatal(err)
		}
		owner := informationcontrol.Authenticate(ctx, tok)
		if _, err := r.Product().Create(owner, contract.CreateInput{Kind: domain.KindGeneral, Content: "baseline r8 note"}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Kernel().Maintain(owner, false); err != nil {
			t.Fatal(err)
		}
		h := &mockLiveHarness{
			t:               t,
			dataDir:         dir,
			runtime:         r,
			admitting:       true,
			serviceIdentity: "svc-r8-src",
			compositionID:   m1.Identity,
			targetManifest:  m2,
			targetVector:    v2,
		}
		t.Cleanup(func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) })
		req := UpgradeRequest{
			DataDir:          dir,
			ProductSemantics: Collaborative,
			VectorBundleDir:  t.TempDir(),
			Manifest:         &m2,
			Vector:           v2,
			Live:             h,
			Activation: boundedstore.UpgradeActivation{
				Kind:          "cli",
				OldExecutable: "old-v1.exe",
				NewExecutable: "new-v2.exe",
			},
		}
		return h, req, owner, m1, v1
	}

	// R8-1a: Regime B interrupted after source stopped + upgrading-v1 written (Phase==prepared) MUST preserve late accepted writes!
	t.Run("R8_1_ResumeRegimeBPreparedAfterStopPreservesWrites", func(t *testing.T) {
		h, req, owner, _, _ := seedLive(t, "emb_r8_target_space_222222222222")
		crash := &stopCrashWrapper{mockLiveHarness: h, once: true, owner: owner}
		req.Live = crash
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected injected stop crash")
		}
		j, err := boundedstore.ReadUpgradeJournal(req.DataDir)
		if err != nil || j.Mode != boundedstore.UpgradeModeCollaborativeOnline || j.Phase != boundedstore.UpgradePhasePrepared {
			t.Fatalf("unexpected interrupted journal: %+v err=%v", j, err)
		}
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil || !res.Finalized {
			t.Fatalf("R8-1 resume failed: res=%+v err=%v", res, err)
		}
		got, err := h.runtime.Product().ReadInformation(owner, crash.lateID)
		if err != nil || !strings.Contains(got.Information.Content, "late write accepted immediately before source stop") {
			t.Fatalf("R8-1 late accepted write lost after resume: got=%+v err=%v", got, err)
		}
	})

	// R8-1b: Regime B interrupted after source stop WITH revocation marker MUST abort and NEVER publish stale candidate!
	t.Run("R8_1_ResumeRegimeBChecksRevocationFence", func(t *testing.T) {
		h, req, owner, m1, v1 := seedLive(t, "emb_r8_target_space_333333333333")
		crash := &stopCrashWrapper{mockLiveHarness: h, once: true, owner: owner, revoke: true}
		req.Live = crash
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected injected stop crash")
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("R8-1 expected revoked Regime B resume to abort cleanly instead of publishing")
		}
		// Source store MUST remain intact and openable by old v1!
		rOld, err := openVariantRuntime(t, req.DataDir, m1, v1)
		if err != nil {
			t.Fatalf("original source store damaged after revoked Regime B abort: %v", err)
		}
		if got, err := rOld.Product().ReadInformation(owner, crash.lateID); err != nil || !strings.Contains(got.Information.Content, "late write") {
			_ = rOld.Close()
			t.Fatalf("late write missing in rolled-back source store: got=%+v err=%v", got, err)
		}
		_ = rOld.Close()
	})

	// R8-3: L3 MUST be released BEFORE RestartOldService on rollbackBeforePublish & RollbackUpgrade!
	t.Run("R8_3_L3ReleasedBeforeRestartOldService", func(t *testing.T) {
		h, req, _, _, _ := seedLive(t, "emb_r8_target_space_444444444444")
		req.KeepRollback = true
		if _, err := ExecuteUpgrade(ctx, req); err != nil {
			t.Fatal(err)
		}
		l3CheckErr := make(chan error, 1)
		h.onRestartOld = func(oldExe string) error {
			// Acquire L3 directly inside RestartOldService — MUST succeed immediately without deadlock!
			lock, err := boundedstore.LockDirectory(filepath.Join(req.DataDir, "assets", ".ownward.lock"))
			if err != nil {
				l3CheckErr <- err
				return err
			}
			_ = lock.Close()
			l3CheckErr <- nil
			return nil
		}
		if _, err := RollbackUpgrade(ctx, req); err != nil {
			t.Fatalf("RollbackUpgrade failed: %v", err)
		}
		if err := <-l3CheckErr; err != nil {
			t.Fatalf("R8-3 RestartOldService could not acquire L3 (held across restart!): %v", err)
		}
		if h.restartOldCount.Load() != 1 {
			t.Fatalf("expected RestartOldService called once, got %d", h.restartOldCount.Load())
		}
	})

	// R8-4: Refused rollback MUST NOT stop healthy live service (both no-journal & irreversible post-switch write),
	// AND TOCTOU post-stop write MUST restore healthy target service alive & admitting!
	t.Run("R8_4_RefusedRollbackLeavesHealthyServiceRunning", func(t *testing.T) {
		h, req, owner, _, _ := seedLive(t, "emb_r8_target_space_555555555555")
		// Case 1: No upgrade.json -> refused with ZERO StopUnmanaged call!
		stopsBefore := h.stopCount.Load()
		if _, err := RollbackUpgrade(ctx, req); err == nil {
			t.Fatal("expected refusal when no upgrade.json exists")
		}
		if h.stopCount.Load() != stopsBefore || h.runtime == nil {
			t.Fatalf("R8-4 refused rollback (no journal) stopped healthy live service! stops=%d->%d alive=%v", stopsBefore, h.stopCount.Load(), h.runtime != nil)
		}

		// Case 2: Activated --keep-rollback with irreversible post-switch write -> refused BEFORE stopping service!
		req.KeepRollback = true
		if _, err := ExecuteUpgrade(ctx, req); err != nil {
			t.Fatal(err)
		}
		if _, err := h.runtime.Product().Create(owner, contract.CreateInput{Kind: domain.KindGeneral, Content: "post-switch irreversible write"}); err != nil {
			t.Fatal(err)
		}
		stopsBefore = h.stopCount.Load()
		if _, err := RollbackUpgrade(ctx, req); !errors.Is(err, ErrRollbackBlockedByPostSwitchWrites) {
			t.Fatalf("expected ErrRollbackBlockedByPostSwitchWrites, got %v", err)
		}
		if h.stopCount.Load() != stopsBefore || h.runtime == nil {
			t.Fatalf("R8-4 refused rollback (post-switch writes) stopped healthy live service! stops=%d->%d alive=%v", stopsBefore, h.stopCount.Load(), h.runtime != nil)
		}
	})

	t.Run("R8_4_TOCTOUPostStopWriteRestoresHealthyTargetService", func(t *testing.T) {
		h, req, owner, _, _ := seedLive(t, "emb_r8_target_space_666666666666")
		req.KeepRollback = true
		if _, err := ExecuteUpgrade(ctx, req); err != nil {
			t.Fatal(err)
		}
		// Pre-flight sees 0 post-switch writes; inject a write right inside StopUnmanaged (TOCTOU)!
		h.onStopUnmanaged = func(r *Runtime) error {
			_, err := r.Product().Create(owner, contract.CreateInput{Kind: domain.KindGeneral, Content: "toctou late write right before stop"})
			return err
		}
		if _, err := RollbackUpgrade(ctx, req); !errors.Is(err, ErrRollbackBlockedByPostSwitchWrites) {
			t.Fatalf("expected ErrRollbackBlockedByPostSwitchWrites on TOCTOU write, got %v", err)
		}
		if h.runtime == nil || !h.admitting {
			t.Fatalf("R8-4 TOCTOU rollback refusal left target service dead/non-admitting! runtime=%v admitting=%v", h.runtime != nil, h.admitting)
		}
	})

	// R8-5: Compatible direct handover handles probe health failure AND coordinator crash with live probe without L3 deadlock!
	t.Run("R8_5_CompatibleDirectHandoverRecoversProbeFailureAndCrash", func(t *testing.T) {
		h, req, _, m1, v1 := seedLive(t, "emb_r8_source_space_111111111111") // Same vector space -> ActionDirectOpen!
		h.onRestartOld = func(oldExe string) error {
			rOld, err := openVariantRuntime(t, req.DataDir, m1, v1)
			if err != nil {
				return err
			}
			h.mu.Lock()
			h.runtime = rOld
			h.admitting = true
			h.probing = false
			h.serviceIdentity = "svc-r8-src-restarted"
			h.compositionID = m1.Identity
			h.mu.Unlock()
			return nil
		}
		pf := &probeFailWrapper{mockLiveHarness: h, once: true}
		req.Live = pf
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected injected probe health failure")
		}
		// rollbackHandover stopped the failed probe & restarted old service cleanly; retry succeeds fast!
		retryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		res, err := ExecuteUpgrade(retryCtx, req)
		if err != nil || !res.Finalized || h.runtime == nil || !h.admitting {
			t.Fatalf("R8-5 retry after probe health failure failed: res=%+v err=%v runtime=%v admitting=%v", res, err, h.runtime != nil, h.admitting)
		}
		if _, statErr := os.Stat(boundedstore.HandoverJournalPath(req.DataDir)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("handover.json leaked after successful direct switch: %v", statErr)
		}

		// Case 2: Simulated hard coordinator crash leaving live probingRuntime + runtime/handover.json on disk!
		h2, req2, _, _, _ := seedLive(t, "emb_r8_source_space_111111111111")
		if err := h2.StopUnmanaged(ctx); err != nil {
			t.Fatal(err)
		}
		svcID, pid, err := h2.StartProbingService(ctx, "new-v2.exe")
		if err != nil {
			t.Fatal(err)
		}
		ins2, err := boundedstore.InspectDeployment(ctx, req2.DataDir, boundedstore.InspectOptions{LockHeld: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := boundedstore.WriteHandoverJournal(req2.DataDir, boundedstore.HandoverJournal{
			Schema:            boundedstore.HandoverJournalSchema,
			TargetComposition: req2.Manifest.Identity,
			StoreID:           ins2.StoreID,
			Phase:             "probing",
			Activation: boundedstore.UpgradeActivation{
				Kind:              "cli",
				WasServiceRunning: true,
				OldExecutable:     "old-v1.exe",
				NewExecutable:     "new-v2.exe",
				ServiceIdentity:   svcID,
				ProbePID:          pid,
			},
		}); err != nil {
			t.Fatal(err)
		}
		crashCtx, crashCancel := context.WithTimeout(ctx, 2*time.Second)
		defer crashCancel()
		res2, err := ExecuteUpgrade(crashCtx, req2)
		if err != nil || !res2.Finalized || h2.probingRuntime != nil || h2.runtime == nil || !h2.admitting {
			t.Fatalf("R8-5 forward reconciliation of surviving live probe failed: res=%+v err=%v probe=%v live=%v admitting=%v", res2, err, h2.probingRuntime != nil, h2.runtime != nil, h2.admitting)
		}
		if _, statErr := os.Stat(boundedstore.HandoverJournalPath(req2.DataDir)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("handover.json leaked after forward probe reconciliation: %v", statErr)
		}
	})

	// R8-6: Regime B online prewarm MUST obey canonical representation rule (long unorganized doc stays pending with 0 vector)!
	t.Run("R8_6_RegimeBPrewarmObeysCanonicalRepresentation", func(t *testing.T) {
		h, req, owner, _, _ := seedLive(t, "emb_r8_target_space_777777777777")
		var longID, shortID string
		req.FaultHook = func(phase string) error {
			if phase == "before_progress_prepared" {
				longNote, err := h.runtime.Product().Create(owner, contract.CreateInput{
					Kind:    domain.KindGeneral,
					Content: strings.Repeat("long unorganized document without semantic analysis during prewarm. ", 5600),
				})
				if err != nil {
					return err
				}
				longID = longNote.Information.ID
				shortNote, err := h.runtime.Product().Create(owner, contract.CreateInput{
					Kind:    domain.KindGeneral,
					Content: "short unorganized note under 320 bytes",
				})
				if err != nil {
					return err
				}
				shortID = shortNote.Information.ID
			}
			return nil
		}
		if _, err := ExecuteUpgrade(ctx, req); err != nil {
			t.Fatalf("Regime B upgrade failed: %v", err)
		}
		gen, _, err := h.runtime.Streaming().Store.Generation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		longOrg, err := h.runtime.Streaming().Store.CurrentOrganization(ctx, gen, longID)
		if err != nil {
			t.Fatal(err)
		}
		longHdr, err := h.runtime.Streaming().Store.RecordHeader(ctx, longOrg)
		if err != nil {
			t.Fatal(err)
		}
		longVec, vecErr := h.runtime.Streaming().Store.RawEmbedding(ctx, longOrg)
		if longHdr.HasSemanticResult() || len(longVec) > 0 || (vecErr != nil && !errors.Is(vecErr, sql.ErrNoRows)) {
			t.Fatalf("R8-6 long unorganized doc leaked truncated prefix vector! hasSem=%v dims=%d status=%s vecErr=%v", longHdr.HasSemanticResult(), len(longVec), longHdr.Status, vecErr)
		}

		shortOrg, err := h.runtime.Streaming().Store.CurrentOrganization(ctx, gen, shortID)
		if err != nil {
			t.Fatal(err)
		}
		shortVec, err := h.runtime.Streaming().Store.RawEmbedding(ctx, shortOrg)
		if err != nil || len(shortVec) != 512 {
			t.Fatalf("R8-6 short doc missing canonical vector: len=%d err=%v", len(shortVec), err)
		}
	})
}

func TestStep5RegressionsR9(t *testing.T) {
	ctx := context.Background()

	seedCompatible := func(t *testing.T, stripStoreCompat bool) (string, *mockLiveHarness, UpgradeRequest, composition.Manifest, *testSpaceVector, context.Context) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "library")
		m1, v1 := buildTestManifestVariant(t, "r9-src", "emb_r9_compat_space_111111111111", 512, "ui-1", "k-1")
		m2, v2 := buildTestManifestVariant(t, "r9-dst", "emb_r9_compat_space_111111111111", 512, "ui-2", "k-2")
		r, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := r.UserControl().InitializeOwner("r9-owner")
		if err != nil {
			t.Fatal(err)
		}
		owner := informationcontrol.Authenticate(ctx, tok)
		if _, err := r.Product().Create(owner, contract.CreateInput{Kind: domain.KindGeneral, Content: "baseline r9 note"}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Kernel().Maintain(owner, false); err != nil {
			t.Fatal(err)
		}
		if stripStoreCompat {
			storeID := r.Streaming().Store.StoreID()
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(dir, "stores", storeID, "ownward.sqlite")
			raw, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := raw.ExecContext(ctx, "DROP TABLE IF EXISTS store_compat; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
				_ = raw.Close()
				t.Fatal(err)
			}
			_ = raw.Close()
			r, err = openVariantRuntime(t, dir, m1, v1)
			if err != nil {
				t.Fatal(err)
			}
			// Re-strip store_compat right after closing? Keep r closed and simulate legacy live status instead!
		}
		h := &mockLiveHarness{
			t:               t,
			dataDir:         dir,
			runtime:         r,
			admitting:       true,
			serviceIdentity: "svc-r9-src",
			compositionID:   m1.Identity,
			targetManifest:  m2,
			targetVector:    v2,
		}
		t.Cleanup(func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) })
		req := UpgradeRequest{
			DataDir:          dir,
			ProductSemantics: Collaborative,
			VectorBundleDir:  t.TempDir(),
			Manifest:         &m2,
			Vector:           v2,
			Live:             h,
			Activation: boundedstore.UpgradeActivation{
				Kind:          "cli",
				OldExecutable: "old-v1.exe",
				NewExecutable: "new-v2.exe",
			},
		}
		return dir, h, req, m1, v1, owner
	}

	// R9-1: Failed compatible handover MUST restore original ActiveComposition / ActiveKernelGeneration
	// and SourceStoreCompat so strict OpenControlAuthority(AcceptCompatible=false) succeeds;
	// AND RestoreHandoverSourceAdmission MUST fail closed if post-handover business writes exist!
	t.Run("R9_1_FailedCompatibleHandoverRestoresStrictLegacyAdmissionIdentity", func(t *testing.T) {
		dir, h, req, m1, _, owner := seedCompatible(t, false)
		storeID := h.runtime.Streaming().Store.StoreID()
		if err := h.StopUnmanaged(ctx); err != nil {
			t.Fatal(err)
		}

		insBefore, err := boundedstore.InspectDeployment(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		if !insBefore.HasStoreCompat || insBefore.ControlState.ActiveComposition != m1.Identity {
			t.Fatalf("unexpected pre-handover state: %+v", insBefore)
		}

		// Simulate live v1 service running before compatible handover fails at StartProbingService.
		req.Activation.WasServiceRunning = true
		req.Activation.Kind = "desktop_install"
		req.Activation.OldDesktopState = json.RawMessage(`{"executable":"old-v1.exe","desktop":false}`)
		req.Activation.NewDesktopState = json.RawMessage(`{"executable":"new-v2.exe","desktop":true}`)
		pf := &probeFailWrapper{mockLiveHarness: h, once: true}
		req.Live = pf

		if err := boundedstore.WriteHandoverJournal(dir, boundedstore.HandoverJournal{
			Schema:                   boundedstore.HandoverJournalSchema,
			SourceComposition:        insBefore.ControlState.ActiveComposition,
			SourceKernelGeneration:   insBefore.ControlState.ActiveKernelGeneration,
			SourceHasStoreCompat:     insBefore.HasStoreCompat,
			SourceStoreCompat:        insBefore.StoreCompat,
			HasBaselineBusinessSeq:   true,
			BaselineBusinessWriteSeq: insBefore.Stamp.BusinessWriteSeq,
			TargetComposition:        req.Manifest.Identity,
			StoreID:                  storeID,
			Phase:                    "switching",
			Activation:               req.Activation,
		}); err != nil {
			t.Fatal(err)
		}

		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected injected probe failure")
		}
		// Verify original ActiveComposition, ActiveKernelGeneration, and StoreCompat were restored!
		insAfter, err := boundedstore.InspectDeployment(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		if insAfter.ControlState.ActiveComposition != insBefore.ControlState.ActiveComposition ||
			insAfter.ControlState.ActiveKernelGeneration != insBefore.ControlState.ActiveKernelGeneration {
			t.Fatalf("R9-1 admission identity NOT restored: before=(%s,%s) after=(%s,%s)",
				insBefore.ControlState.ActiveComposition, insBefore.ControlState.ActiveKernelGeneration,
				insAfter.ControlState.ActiveComposition, insAfter.ControlState.ActiveKernelGeneration)
		}
		if !insAfter.HasStoreCompat || !reflect.DeepEqual(insAfter.StoreCompat, insBefore.StoreCompat) {
			t.Fatalf("R9-1 store_compat was not restored to pre-handover state: before=%v after=%v", insBefore.StoreCompat, insAfter.StoreCompat)
		}
		// Directly test strict legacy check (AcceptCompatible: false — identical to unmodified 1c14046)!
		budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
		if err != nil {
			t.Fatal(err)
		}
		st, err := boundedstore.OpenDeployment(ctx, dir, boundedstore.DeploymentOptions{Options: boundedstore.Options{Budget: budget, PauseMaintenance: true}})
		if err != nil {
			t.Fatal(err)
		}
		origInitial, err := authorityInitial(m1)
		if err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		if _, err := st.OpenControlAuthority(ctx, origInitial, boundedstore.ControlOpenPolicy{AcceptCompatible: false}); err != nil {
			_ = st.Close()
			t.Fatalf("R9-1 strict legacy OpenControlAuthority(AcceptCompatible=false) still rejected store: %v", err)
		}
		_ = st.Close()

		// Also verify RestoreHandoverSourceAdmission refuses if a REAL post-handover business write occurred!
		rNew, err := openVariantRuntime(t, dir, *req.Manifest, req.Vector)
		if err != nil {
			t.Fatal(err)
		}
		beforeBiz, err := rNew.Streaming().Store.StoreStamp(ctx)
		if err != nil {
			_ = rNew.Close()
			t.Fatal(err)
		}
		if _, err := rNew.Product().Create(owner, contract.CreateInput{Kind: domain.KindGeneral, Content: "real post-handover write blocking identity revert"}); err != nil {
			_ = rNew.Close()
			t.Fatal(err)
		}
		if err := rNew.Close(); err != nil {
			t.Fatal(err)
		}
		if err := boundedstore.RestoreHandoverSourceAdmission(ctx, dir, storeID, insBefore.ControlState.ActiveComposition, insBefore.ControlState.ActiveKernelGeneration, false, nil, true, beforeBiz.BusinessWriteSeq, budget); err == nil {
			t.Fatal("R9-1 RestoreHandoverSourceAdmission must refuse reverting identity after post-handover business writes")
		}
	})

	// R9-2: Partial UpdateEntrypoints failure (shortcut modified, desktop.State save fails) MUST trigger
	// RestoreEntrypoints (NOT skip due to phase still probing!), AND if RestoreEntrypoints also fails,
	// handover.json MUST remain on disk with EntryDirty=true for a fresh session to complete recovery!
	t.Run("R9_2_PartialDesktopEntryFailureRestoresOrRetainsJournal", func(t *testing.T) {
		dir, h, req, _, _, _ := seedCompatible(t, false)
		req.Activation = boundedstore.UpgradeActivation{
			Kind:            "desktop_install",
			OldExecutable:   "old-v1.exe",
			NewExecutable:   "new-v2.exe",
			OldDesktopState: json.RawMessage(`{"revision":1,"executable":"old-v1.exe","desktop":true}`),
			NewDesktopState: json.RawMessage(`{"revision":2,"executable":"new-v2.exe","desktop":true}`),
		}

		// Case 2a: Shortcut mutated before desktop.State save fails -> RestoreEntrypoints MUST run & succeed!
		entryMutated := false
		h.onUpdateEntrypoints = func(j *boundedstore.UpgradeJournal) error {
			entryMutated = true
			return errors.New("injected desktop.State save failure after shortcut written")
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected partial UpdateEntrypoints failure")
		}
		if !entryMutated || !h.entryRestored {
			t.Fatalf("R9-2 partial entrypoint mutation was NOT restored! mutated=%v restored=%v", entryMutated, h.entryRestored)
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected handover.json cleaned after complete rollback, got %v", err)
		}

		// Case 2b: Partial UpdateEntrypoints fails AND RestoreEntrypoints ALSO fails ->
		// handover.json MUST stay on disk with Phase=rolling_back & EntryDirty=true until retry restores it!
		dir2, h2, req2, _, _, _ := seedCompatible(t, false)
		req2.Activation = req.Activation
		h2.onUpdateEntrypoints = func(j *boundedstore.UpgradeJournal) error {
			return errors.New("injected partial shortcut write then save failure")
		}
		failRestore := true
		h2.onRestoreEntrypoints = func(j boundedstore.UpgradeJournal) error {
			if failRestore {
				return errors.New("injected transient shortcut restore failure")
			}
			return nil
		}
		if _, err := ExecuteUpgrade(ctx, req2); err == nil {
			t.Fatal("expected failure")
		}
		hj, err := boundedstore.ReadHandoverJournal(dir2)
		if err != nil {
			t.Fatalf("R9-2 handover.json lost while partial entry restore failed: %v", err)
		}
		if hj.Phase != boundedstore.UpgradePhaseRollingBack || !hj.EntryDirty {
			t.Fatalf("R9-2 expected Phase=rolling_back & EntryDirty=true, got %+v", hj)
		}
		// Fresh session retries RollbackUpgrade once transient error clears -> MUST restore entry & clear handover.json!
		failRestore = false
		rbRes, err := RollbackUpgrade(ctx, req2)
		if err != nil || rbRes.Status != "rolled_back" || !h2.entryRestored {
			t.Fatalf("R9-2 fresh-session rollback recovery failed: res=%+v restored=%v err=%v", rbRes, h2.entryRestored, err)
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir2)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("handover.json survived completed rollback: %v", err)
		}

		// Case 2c: Partial UpdateEntrypoints failure during forward reconciliation from surviving probe!
		dir3, h3, req3, m1_3, _, _ := seedCompatible(t, false)
		req3.Activation = req.Activation
		ins3, err := boundedstore.InspectDeployment(ctx, dir3, boundedstore.InspectOptions{LockHeld: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := h3.StopUnmanaged(ctx); err != nil {
			t.Fatal(err)
		}
		svcID, pid, err := h3.StartProbingService(ctx, "new-v2.exe")
		if err != nil {
			t.Fatal(err)
		}
		if err := boundedstore.WriteHandoverJournal(dir3, boundedstore.HandoverJournal{
			Schema:                   boundedstore.HandoverJournalSchema,
			SourceComposition:        m1_3.Identity,
			SourceKernelGeneration:   ins3.ControlState.ActiveKernelGeneration,
			SourceHasStoreCompat:     ins3.HasStoreCompat,
			SourceStoreCompat:        ins3.StoreCompat,
			HasBaselineBusinessSeq:   true,
			BaselineBusinessWriteSeq: ins3.Stamp.BusinessWriteSeq,
			TargetComposition:        req3.Manifest.Identity,
			StoreID:                  ins3.StoreID,
			Phase:                    "probing",
			StoreTouched:             true,
			Activation: boundedstore.UpgradeActivation{
				Kind:              "desktop_install",
				WasServiceRunning: true,
				OldExecutable:     "old-v1.exe",
				NewExecutable:     "new-v2.exe",
				OldDesktopState:   req.Activation.OldDesktopState,
				NewDesktopState:   req.Activation.NewDesktopState,
				ServiceIdentity:   svcID,
				ProbePID:          pid,
			},
		}); err != nil {
			t.Fatal(err)
		}
		h3.onUpdateEntrypoints = func(j *boundedstore.UpgradeJournal) error {
			return errors.New("injected forward-reconcile partial entry failure")
		}
		if _, err := ExecuteUpgrade(ctx, req3); err == nil {
			t.Fatal("expected forward-reconcile partial entry failure")
		}
		if !h3.entryRestored || h3.probingRuntime != nil {
			t.Fatalf("R9-2 forward-reconcile partial entry failure did not restore entry & stop probe: restored=%v probeAlive=%v", h3.entryRestored, h3.probingRuntime != nil)
		}
	})

	// R9-3: When RestartOldService fails during automatic rollback, cancel, post-publish rollback,
	// or compatible handover rollback, the durable journal MUST remain in Phase=restoring_service
	// with OldExecutable/WasServiceRunning preserved, allowing old binaries to open activeID AND
	// allowing a fresh session to finish old-service recovery without starting a forward upgrade!
	t.Run("R9_3_FailedOldServiceRestartRetainsJournalAndResumesCleanly", func(t *testing.T) {
		// Subcase 3a: rollbackBeforePublish -> RestartOldService fails -> journal kept in restoring_service -> fresh ExecuteUpgrade finishes restart (NOT forward upgrade)!
		dir, h, req, m1, v1, _ := seedCompatible(t, false)
		ins, err := boundedstore.InspectDeployment(ctx, dir, boundedstore.InspectOptions{LockHeld: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.StopUnmanaged(ctx); err != nil {
			t.Fatal(err)
		}
		candID := strings.Repeat("d", 48)
		if err := os.MkdirAll(filepath.Join(dir, "stores", candID), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := boundedstore.WriteIsolationMarker(dir, boundedstore.UpgradingMarkerFormat, candID); err != nil {
			t.Fatal(err)
		}
		j := boundedstore.UpgradeJournal{
			Schema:                 boundedstore.UpgradeJournalSchema,
			ID:                     strings.Repeat("e", 48),
			Mode:                   boundedstore.UpgradeModeExclusiveLegacy,
			Phase:                  boundedstore.UpgradePhaseVerifying,
			SourceID:               ins.StoreID,
			TargetID:               candID,
			SourceComposition:      m1.Identity,
			SourceKernelGeneration: ins.ControlState.ActiveKernelGeneration,
			TargetComposition:      req.Manifest.Identity,
			RollbackSourceState:    boundedstore.RollbackStateRetained,
			EntryState:             boundedstore.EntryStateNotApplicable,
			Copies: []boundedstore.UpgradeCopy{
				{ID: ins.StoreID, Role: boundedstore.CopyRoleSourceRetained, State: boundedstore.CopyStateActive},
				{ID: candID, Role: boundedstore.CopyRoleCandidate, State: boundedstore.CopyStateReady},
			},
			Activation: boundedstore.UpgradeActivation{
				Kind:              "cli",
				WasServiceRunning: true,
				OldExecutable:     "old-v1.exe",
				NewExecutable:     "new-v2.exe",
			},
		}
		if err := boundedstore.WriteUpgradeJournal(dir, j); err != nil {
			t.Fatal(err)
		}

		failRestart := true
		var restartedExe string
		h.onRestartOld = func(exe string) error {
			restartedExe = exe
			if failRestart {
				return errors.New("injected transient old service start failure")
			}
			// Prove old binary CAN open activeID cleanly while upgrade.json is in restoring_service!
			rOld, err := openVariantRuntime(t, dir, m1, v1)
			if err != nil {
				return err
			}
			h.mu.Lock()
			h.runtime = rOld
			h.admitting = true
			h.compositionID = m1.Identity
			h.mu.Unlock()
			return nil
		}
		if err := rollbackBeforePublish(ctx, req, j, nil); err == nil {
			t.Fatal("expected RestartOldService error")
		}
		jKept, err := boundedstore.ReadUpgradeJournal(dir)
		if err != nil {
			t.Fatalf("R9-3 upgrade.json was deleted BEFORE RestartOldService succeeded: %v", err)
		}
		if jKept.Phase != boundedstore.UpgradePhaseRestoringService || jKept.Activation.OldExecutable != "old-v1.exe" || !jKept.Activation.WasServiceRunning {
			t.Fatalf("R9-3 unexpected preserved journal: %+v", jKept)
		}
		// Fresh session calling ExecuteUpgrade MUST finish old-service recovery (Status=rolled_back), NOT forward upgrade!
		failRestart = false
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil || res.Status != "rolled_back" || !res.Finalized || restartedExe != "old-v1.exe" || h.runtime == nil {
			t.Fatalf("R9-3 fresh-session recovery failed: res=%+v exe=%q alive=%v err=%v", res, restartedExe, h.runtime != nil, err)
		}
		if _, err := os.Stat(boundedstore.UpgradeJournalPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("upgrade.json survived completed old-service restart: %v", err)
		}

		// Subcase 3b: Post-publish RollbackUpgrade -> RestartOldService fails -> journal kept in restoring_service -> fresh RollbackUpgrade finishes!
		dir2 := filepath.Join(t.TempDir(), "rb-restart-fail")
		mSrc, vSrc := buildTestManifestVariant(t, "rb3-src", "emb_r93_src_11111111111111111111", 512, "a", "a")
		mDst, vDst := buildTestManifestVariant(t, "rb3-dst", "emb_r93_dst_22222222222222222222", 512, "b", "b")
		rSrc, err := openVariantRuntime(t, dir2, mSrc, vSrc)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rSrc.UserControl().InitializeOwner("o"); err != nil {
			t.Fatal(err)
		}
		h2 := &mockLiveHarness{
			t: t, dataDir: dir2, runtime: rSrc, admitting: true,
			serviceIdentity: "svc-src", compositionID: mSrc.Identity,
			targetManifest: mDst, targetVector: vDst,
		}
		t.Cleanup(func() { _ = h2.StopProbingService(ctx); _ = h2.StopUnmanaged(ctx) })
		req2 := UpgradeRequest{
			DataDir: dir2, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			KeepRollback: true, Manifest: &mDst, Vector: vDst, Live: h2,
			Activation: boundedstore.UpgradeActivation{Kind: "cli", OldExecutable: "old-rb.exe", NewExecutable: "new-rb.exe"},
		}
		if _, err := ExecuteUpgrade(ctx, req2); err != nil {
			t.Fatal(err)
		}
		failRestart2 := true
		h2.onRestartOld = func(exe string) error {
			if failRestart2 {
				return errors.New("injected post-publish old service restart error")
			}
			rBack, err := openVariantRuntime(t, dir2, mSrc, vSrc)
			if err != nil {
				return err
			}
			h2.mu.Lock()
			h2.runtime = rBack
			h2.admitting = true
			h2.compositionID = mSrc.Identity
			h2.mu.Unlock()
			return nil
		}
		if _, err := RollbackUpgrade(ctx, req2); err == nil {
			t.Fatal("expected post-publish RestartOldService error")
		}
		j2, err := boundedstore.ReadUpgradeJournal(dir2)
		if err != nil || j2.Phase != boundedstore.UpgradePhaseRestoringService {
			t.Fatalf("R9-3 post-publish rollback dropped journal before old-service restart: j=%+v err=%v", j2, err)
		}
		failRestart2 = false
		rb2, err := RollbackUpgrade(ctx, req2)
		if err != nil || rb2.Status != "rolled_back" || h2.runtime == nil {
			t.Fatalf("R9-3 retry post-publish RollbackUpgrade failed: res=%+v alive=%v err=%v", rb2, h2.runtime != nil, err)
		}
		if _, err := os.Stat(boundedstore.UpgradeJournalPath(dir2)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("upgrade.json survived post-publish retry: %v", err)
		}

		// Subcase 3c: Compatible handover rollback -> RestartOldService fails -> handover.json kept in restoring_service -> fresh ExecuteUpgrade finishes rollback!
		dir3, h3, req3, m1_3, v1_3, _ := seedCompatible(t, false)
		pf3 := &probeFailWrapper{mockLiveHarness: h3, once: true}
		req3.Live = pf3
		failRestart3 := true
		h3.onRestartOld = func(exe string) error {
			if failRestart3 {
				return errors.New("injected handover old service restart error")
			}
			rBack, err := openVariantRuntime(t, dir3, m1_3, v1_3)
			if err != nil {
				return err
			}
			h3.mu.Lock()
			h3.runtime = rBack
			h3.admitting = true
			h3.compositionID = m1_3.Identity
			h3.mu.Unlock()
			return nil
		}
		if _, err := ExecuteUpgrade(ctx, req3); err == nil {
			t.Fatal("expected handover probe + restart failure")
		}
		hj3, err := boundedstore.ReadHandoverJournal(dir3)
		if err != nil || hj3.Phase != boundedstore.UpgradePhaseRestoringService || hj3.StoreTouched {
			t.Fatalf("R9-3 handover.json expected Phase=restoring_service & StoreTouched=false, got %+v err=%v", hj3, err)
		}
		failRestart3 = false
		res3, err := ExecuteUpgrade(ctx, req3)
		if err != nil || res3.Status != "rolled_back" || h3.runtime == nil {
			t.Fatalf("R9-3 fresh-session handover old-service recovery failed: res=%+v alive=%v err=%v", res3, h3.runtime != nil, err)
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir3)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("handover.json survived completed service restoration: %v", err)
		}
	})

	// Non-blocking minor: RollbackUpgrade with no upgrade.json & no handover.json states factual status for alive=false vs alive=true.
	t.Run("Minor_NoRollbackPointFactualMessage", func(t *testing.T) {
		dir, h, req, _, _, _ := seedCompatible(t, false)
		if err := h.StopUnmanaged(ctx); err != nil {
			t.Fatal(err)
		}
		_, err := RollbackUpgrade(ctx, req)
		if err == nil {
			t.Fatal("expected refusal with no rollback point")
		}
		if strings.Contains(err.Error(), "当前服务保持运行") || strings.Contains(err.Error(), "观察期已结束") {
			t.Fatalf("offline rollback refusal gave misleading message: %v", err)
		}
		if !strings.Contains(err.Error(), "没有可用的升级回退点") {
			t.Fatalf("expected factual no-rollback-point message, got: %v", err)
		}
		_ = dir
	})
}

// TestStep5RegressionsR10 verifies R10-1 (true post-stop quiescent baseline for
// compatible handover rollback) and R10-2 (forward reconciliation on /admit
// response loss across 0-write / N-write / live-target / exited-target / retry).
func TestStep5RegressionsR10(t *testing.T) {
	ctx := context.Background()

	seedCompatible := func(t *testing.T) (string, *mockLiveHarness, UpgradeRequest, composition.Manifest, *testSpaceVector, string) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "r10-compat")
		m1, v1 := buildTestManifestVariant(t, "r10-v1", "emb_r10_shared_111111111111111", 512, "ui-1", "kern-1")
		m2, v2 := buildTestManifestVariant(t, "r10-v2", "emb_r10_shared_111111111111111", 512, "ui-2", "kern-1")
		r1, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		ownerTok, err := r1.UserControl().InitializeOwner("owner")
		if err != nil {
			t.Fatal(err)
		}
		ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
		if _, err := r1.Product().Create(ownerCtx, contract.CreateInput{Kind: domain.KindGeneral, Content: "initial r10 seed note"}); err != nil {
			t.Fatal(err)
		}
		h := &mockLiveHarness{
			t:               t,
			dataDir:         dir,
			runtime:         r1,
			admitting:       true,
			serviceIdentity: "svc-r10-old",
			compositionID:   m1.Identity,
			targetManifest:  m2,
			targetVector:    v2,
		}
		t.Cleanup(func() {
			_ = h.StopProbingService(ctx)
			_ = h.StopUnmanaged(ctx)
		})
		req := UpgradeRequest{
			DataDir:          dir,
			ProductSemantics: Collaborative,
			VectorBundleDir:  t.TempDir(),
			Manifest:         &m2,
			Vector:           v2,
			Live:             h,
			Activation: boundedstore.UpgradeActivation{
				Kind:          "cli",
				OldExecutable: "old-r10.exe",
				NewExecutable: "new-r10.exe",
			},
		}
		return dir, h, req, m1, v1, ownerTok
	}

	// R10-1: A final legitimate write accepted by the old service right before
	// it drains/stops MUST be captured in the post-stop quiescent baseline so
	// subsequent target probe startup failure cleanly preserves that write,
	// restores original admission identity, restarts the old service, and removes handover.json!
	t.Run("R10_1_LastOldServiceWriteBeforeStopDoesNotWedgeRollback", func(t *testing.T) {
		dir, h, req, m1, v1, ownerTok := seedCompatible(t)
		ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
		var lastAssetID string
		h.onStopUnmanaged = func(r *Runtime) error {
			created, err := r.Product().Create(ownerCtx, contract.CreateInput{
				Kind:    domain.KindGeneral,
				Content: "last legitimate write right before old service drains",
			})
			if err != nil {
				return err
			}
			lastAssetID = created.Information.ID
			return nil
		}
		h.onRestartOld = func(exe string) error {
			rBack, err := openVariantRuntime(t, dir, m1, v1)
			if err != nil {
				return err
			}
			h.mu.Lock()
			h.runtime = rBack
			h.admitting = true
			h.compositionID = m1.Identity
			h.serviceIdentity = "svc-r10-old-restored"
			h.mu.Unlock()
			return nil
		}
		req.Live = &probeFailWrapper{mockLiveHarness: h, once: true}

		_, err := ExecuteUpgrade(ctx, req)
		if err == nil {
			t.Fatal("expected target probing failure")
		}
		if lastAssetID == "" {
			t.Fatal("expected last source write to have executed before stop")
		}
		if h.restartOldCount.Load() != 1 {
			t.Fatalf("R10-1 expected old service restarted once after rollback, got %d (err=%v)", h.restartOldCount.Load(), err)
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-1 expected handover.json removed after clean rollback, got err=%v", err)
		}
		// Verify original admission identity restored AND last source write preserved!
		h.mu.Lock()
		rRestored := h.runtime
		h.mu.Unlock()
		if rRestored == nil {
			t.Fatal("R10-1 expected restored old runtime alive")
		}
		got, err := rRestored.Product().ReadInformation(ownerCtx, lastAssetID)
		if err != nil || !strings.Contains(got.Information.Content, "last legitimate write right before old service drains") {
			t.Fatalf("R10-1 last source write missing after rollback: got=%+v err=%v", got, err)
		}
		ins, err := boundedstore.InspectDeployment(ctx, dir, boundedstore.InspectOptions{LockHeld: true})
		if err != nil {
			t.Fatal(err)
		}
		if ins.ControlState.ActiveComposition != m1.Identity {
			t.Fatalf("R10-1 expected original ActiveComposition %s restored, got %s", m1.Identity, ins.ControlState.ActiveComposition)
		}
	})

	// R10-2a: /admit succeeds with 0 new writes, response is dropped, target remains ALIVE ->
	// immediate forward reconciliation succeeds with zero L3 wait, removes handover.json, never rolls back!
	t.Run("R10_2a_AdmitReplyLoss_ZeroWrites_LiveTarget", func(t *testing.T) {
		dir, h, req, _, _, _ := seedCompatible(t)
		dropped := false
		h.onAfterDirectAdmit = func(r *Runtime) error {
			if !dropped {
				dropped = true
				return errors.New("simulated dropped /admit response (0 writes, target alive)")
			}
			return nil
		}
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil {
			t.Fatalf("R10-2a expected forward reconciliation success, got err=%v", err)
		}
		if res.Phase != "direct_switched" || !res.Finalized {
			t.Fatalf("R10-2a unexpected result: %+v", res)
		}
		if h.restartOldCount.Load() != 0 {
			t.Fatalf("R10-2a must not restart old service, got %d", h.restartOldCount.Load())
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-2a expected handover.json removed, got err=%v", err)
		}
	})

	// R10-2b: /admit succeeds + real Product.Create accepted, response is dropped, target remains ALIVE ->
	// immediate forward reconciliation succeeds, preserves accepted write, removes handover.json!
	t.Run("R10_2b_AdmitReplyLoss_WithWrites_LiveTarget", func(t *testing.T) {
		dir, h, req, _, _, ownerTok := seedCompatible(t)
		ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
		var postAdmitID string
		dropped := false
		h.onAfterDirectAdmit = func(r *Runtime) error {
			if !dropped {
				dropped = true
				created, err := r.Product().Create(ownerCtx, contract.CreateInput{
					Kind:    domain.KindGeneral,
					Content: "accepted immediately after target admitted (reply lost)",
				})
				if err != nil {
					return err
				}
				postAdmitID = created.Information.ID
				return errors.New("simulated dropped /admit response (with write, target alive)")
			}
			return nil
		}
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil {
			t.Fatalf("R10-2b expected forward reconciliation success, got err=%v", err)
		}
		if res.Phase != "direct_switched" || !res.Finalized || postAdmitID == "" {
			t.Fatalf("R10-2b unexpected result=%+v postAdmitID=%q", res, postAdmitID)
		}
		h.mu.Lock()
		rLive := h.runtime
		h.mu.Unlock()
		got, err := rLive.Product().ReadInformation(ownerCtx, postAdmitID)
		if err != nil || !strings.Contains(got.Information.Content, "accepted immediately after target admitted") {
			t.Fatalf("R10-2b post-admit write not readable: got=%+v err=%v", got, err)
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-2b expected handover.json removed, got err=%v", err)
		}
	})

	// R10-2c: /admit succeeds with 0 new writes, target EXITS before reply ->
	// durable last_handover_admitted marker ensures forward reconciliation restarts & admits target
	// (NEVER rolls back even across a second retry if restart fails once!).
	t.Run("R10_2c_AdmitReplyLoss_ZeroWrites_TargetExited_AndMultiRetry", func(t *testing.T) {
		dir, h, req, _, _, _ := seedCompatible(t)
		dropped := false
		h.onAfterDirectAdmit = func(r *Runtime) error {
			if !dropped {
				dropped = true
				// Simulate target exiting cleanly after admitting with 0 business writes!
				_ = r.Close()
				h.mu.Lock()
				h.runtime = nil
				h.probingRuntime = nil
				h.admitting = false
				h.mu.Unlock()
				return errors.New("simulated target exit right after /admit (0 writes)")
			}
			return nil
		}
		// Wrap only StartProbingService: call #1 = initial handover probe (succeeds),
		// call #2 = first forward reconcile restart (fails once after latching TargetAdmitted),
		// call #3 = fresh retry forward reconcile (succeeds!).
		req.Live = &probeFailOnCallWrapper{
			mockLiveHarness: h,
			failCallNumber:  2,
		}

		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected first reconcile restart failure to leave journal in forward admitting_handoff")
		}
		hj, err := boundedstore.ReadHandoverJournal(dir)
		if err != nil {
			t.Fatalf("expected handover.json preserved for forward retry, got err=%v", err)
		}
		if !hj.TargetAdmitted || hj.Phase == boundedstore.UpgradePhaseRollingBack {
			t.Fatalf("R10-2c expected TargetAdmitted=true & non-rollback phase, got %+v", hj)
		}
		// RollbackUpgrade MUST refuse because target already admitted!
		if _, err := RollbackUpgrade(ctx, req); !errors.Is(err, ErrRollbackBlockedByPostSwitchWrites) {
			t.Fatalf("R10-2c expected RollbackUpgrade refusal once target admitted, got %v", err)
		}
		// Fresh ExecuteUpgrade retry completes forward reconciliation cleanly!
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil || res.Phase != "direct_switched" || !res.Finalized {
			t.Fatalf("R10-2c retry forward reconciliation failed: res=%+v err=%v", res, err)
		}
		if h.restartOldCount.Load() != 0 {
			t.Fatalf("R10-2c must never restart old service, got %d", h.restartOldCount.Load())
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-2c expected handover.json removed after forward finish, got err=%v", err)
		}
	})

	// R10-2d: /admit succeeds + real Product.Create accepted, target EXITS before reply ->
	// forward reconciliation restarts target, preserves write, removes handover.json, never rolls back!
	t.Run("R10_2d_AdmitReplyLoss_WithWrites_TargetExited", func(t *testing.T) {
		dir, h, req, _, _, ownerTok := seedCompatible(t)
		ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
		var postAdmitID string
		dropped := false
		h.onAfterDirectAdmit = func(r *Runtime) error {
			if !dropped {
				dropped = true
				created, err := r.Product().Create(ownerCtx, contract.CreateInput{
					Kind:    domain.KindGeneral,
					Content: "accepted after target admitted then target exited",
				})
				if err != nil {
					return err
				}
				postAdmitID = created.Information.ID
				_ = r.Close()
				h.mu.Lock()
				h.runtime = nil
				h.probingRuntime = nil
				h.admitting = false
				h.mu.Unlock()
				return errors.New("simulated target exit right after /admit with write")
			}
			return nil
		}
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil || res.Phase != "direct_switched" || !res.Finalized {
			t.Fatalf("R10-2d expected forward reconciliation success, got res=%+v err=%v", res, err)
		}
		if h.restartOldCount.Load() != 0 {
			t.Fatalf("R10-2d must never restart old service, got %d", h.restartOldCount.Load())
		}
		h.mu.Lock()
		rLive := h.runtime
		h.mu.Unlock()
		if rLive == nil {
			t.Fatal("R10-2d expected target runtime alive after forward reconcile")
		}
		got, err := rLive.Product().ReadInformation(ownerCtx, postAdmitID)
		if err != nil || !strings.Contains(got.Information.Content, "accepted after target admitted then target exited") {
			t.Fatalf("R10-2d post-admit write lost: got=%+v err=%v", got, err)
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-2d expected handover.json removed, got err=%v", err)
		}
	})

	// Parallel sibling check: CancelUpgrade and CommitUpgrade MUST NOT falsely return
	// Finalized=true when upgrade.json is absent but runtime/handover.json is still pending!
	t.Run("HandoverPendingRefusesMisleadingCancelAndCommit", func(t *testing.T) {
		dir, h, req, _, _, _ := seedCompatible(t)
		hj := boundedstore.HandoverJournal{
			Schema:            boundedstore.HandoverJournalSchema,
			TargetComposition: req.Manifest.Identity,
			StoreID:           h.runtime.Streaming().Store.StoreID(),
			Phase:             "probing",
			Activation:        req.Activation,
			CreatedAt:         time.Now().UTC().Format(time.RFC3339Nano),
		}
		if err := boundedstore.WriteHandoverJournal(dir, hj); err != nil {
			t.Fatal(err)
		}
		if res, err := CancelUpgrade(ctx, req); err == nil || res.Finalized {
			t.Fatalf("CancelUpgrade falsely reported finalized while handover.json was pending: res=%+v err=%v", res, err)
		}
		if res, err := CommitUpgrade(ctx, req); err == nil || res.Finalized {
			t.Fatalf("CommitUpgrade falsely reported finalized while handover.json was pending: res=%+v err=%v", res, err)
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir)); err != nil {
			t.Fatalf("refused CancelUpgrade/CommitUpgrade altered handover.json: %v", err)
		}
		if h.stopCount.Load() != 0 {
			t.Fatalf("refused CancelUpgrade/CommitUpgrade stopped live service %d times", h.stopCount.Load())
		}
	})
}

type probeFailOnCallWrapper struct {
	*mockLiveHarness
	failCallNumber int
	calls          int
}

func (p *probeFailOnCallWrapper) StartProbingService(ctx context.Context, executable string) (string, int, error) {
	p.calls++
	if p.calls == p.failCallNumber {
		return "", 0, errors.New("injected StartProbingService failure on call")
	}
	return p.mockLiveHarness.StartProbingService(ctx, executable)
}

func TestStep5RegressionsR11(t *testing.T) {
	ctx := context.Background()
	eq := embedding.VerifiedEquivalences()[0]

	// R11-2a: Unknown live executable fails closed BEFORE stopping the running service
	// (both compatible direct handover and Regime B/A upgrades), even if stale desktop.State
	// supplied a fallback OldExecutable.
	t.Run("R11_2a_UnknownLiveExecutableFailsClosedBeforeStop", func(t *testing.T) {
		// Case 1: Compatible direct handover with noExecutable=true and empty OldExecutable.
		dir1 := filepath.Join(t.TempDir(), "r11-2a-handover")
		m1, v1 := buildTestManifestVariant(t, "r11-2a-v1", eq.Source, eq.Dimensions, "ui-1", "k-1")
		m2, v2 := buildTestManifestVariant(t, "r11-2a-v2", eq.Source, eq.Dimensions, "ui-2", "k-1")
		r1, err := openVariantRuntime(t, dir1, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r1.UserControl().InitializeOwner("owner"); err != nil {
			t.Fatal(err)
		}
		h1 := &mockLiveHarness{
			t: t, dataDir: dir1, runtime: r1, admitting: true,
			serviceIdentity: "svc-r11-2a", compositionID: m1.Identity,
			noExecutable: true, targetManifest: m2, targetVector: v2,
		}
		t.Cleanup(func() { _ = h1.StopProbingService(ctx); _ = h1.StopUnmanaged(ctx) })
		req1 := UpgradeRequest{
			DataDir: dir1, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, Live: h1,
			Activation: boundedstore.UpgradeActivation{Kind: "cli", NewExecutable: "new-v2.exe"},
		}
		if _, err := ExecuteUpgrade(ctx, req1); err == nil {
			t.Fatal("R11-2a expected fail-closed error when live service executable cannot be verified")
		}
		if h1.stopCount.Load() != 0 || h1.runtime == nil {
			t.Fatalf("R11-2a stopped live service despite unknown executable! stopCount=%d alive=%v", h1.stopCount.Load(), h1.runtime != nil)
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir1)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R11-2a wrote handover.json despite fail-closed pre-stop refusal: %v", err)
		}

		// Case 2: Even when desktop_install carries a stale OldExecutable, PID > 0 with unverified live executable MUST fail closed!
		req1Stale := req1
		req1Stale.Activation.Kind = "desktop_install"
		req1Stale.Activation.OldExecutable = "stale-desktop-v1.exe"
		if _, err := ExecuteUpgrade(ctx, req1Stale); err == nil {
			t.Fatal("R11-2a expected fail-closed error even with stale desktop OldExecutable when live PID executable is unverified")
		}
		if h1.stopCount.Load() != 0 {
			t.Fatalf("R11-2a stopped live service with unverified PID image: stopCount=%d", h1.stopCount.Load())
		}

		// Case 3: Upgrade-required (Regime B) with noExecutable=true fails closed BEFORE StartSession or StopUnmanaged!
		dir2 := filepath.Join(t.TempDir(), "r11-2a-regime-b")
		m3, v3 := buildTestManifestVariant(t, "r11-2a-v3", eq.Target, eq.Dimensions, "ui-3", "k-2")
		r2, err := openVariantRuntime(t, dir2, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r2.UserControl().InitializeOwner("owner"); err != nil {
			t.Fatal(err)
		}
		h2 := &mockLiveHarness{
			t: t, dataDir: dir2, runtime: r2, admitting: true,
			serviceIdentity: "svc-r11-2a-b", compositionID: m1.Identity,
			noExecutable: true, targetManifest: m3, targetVector: v3,
		}
		t.Cleanup(func() { _ = h2.StopProbingService(ctx); _ = h2.StopUnmanaged(ctx) })
		req2 := UpgradeRequest{
			DataDir: dir2, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m3, Vector: v3, Live: h2,
			Activation: boundedstore.UpgradeActivation{Kind: "cli", NewExecutable: "new-v3.exe"},
		}
		if _, err := ExecuteUpgrade(ctx, req2); err == nil {
			t.Fatal("R11-2a expected Regime B fail-closed error when live service executable is unknown")
		}
		if h2.stopCount.Load() != 0 || h2.runtime == nil {
			t.Fatalf("R11-2a Regime B stopped live service despite unknown executable! stopCount=%d", h2.stopCount.Load())
		}
		if _, err := os.Stat(boundedstore.UpgradeJournalPath(dir2)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R11-2a Regime B created upgrade.json despite fail-closed refusal: %v", err)
		}
	})

	// R11-2b: Actual running live process executable MUST override stale desktop.State.Executable
	// so rollback restarts the exact process that was stopped (not a stale desktop binary).
	t.Run("R11_2b_LiveExecutableOverridesStaleDesktopStateOnRollback", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "r11-2b-override")
		m1, v1 := buildTestManifestVariant(t, "r11-2b-v1", eq.Source, eq.Dimensions, "ui-1", "k-1")
		m2, v2 := buildTestManifestVariant(t, "r11-2b-v2", eq.Source, eq.Dimensions, "ui-2", "k-1")
		r1, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r1.UserControl().InitializeOwner("owner"); err != nil {
			t.Fatal(err)
		}
		const actualCLIExe = `C:\Ownward\actual-cli-v1\ownward.exe`
		const staleDesktopExe = `C:\Ownward\stale-desktop-v1\ownward.exe`
		h := &mockLiveHarness{
			t: t, dataDir: dir, runtime: r1, admitting: true,
			serviceIdentity: "svc-r11-2b", compositionID: m1.Identity,
			executable: actualCLIExe, targetManifest: m2, targetVector: v2,
		}
		t.Cleanup(func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) })
		req := UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, Live: &probeFailWrapper{mockLiveHarness: h, once: true},
			Activation: boundedstore.UpgradeActivation{
				Kind:          "desktop_install",
				OldExecutable: staleDesktopExe,
				NewExecutable: `C:\Ownward\v2\ownward.exe`,
			},
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected probe failure to trigger rollback")
		}
		if h.restartOldCount.Load() != 1 {
			t.Fatalf("expected 1 RestartOldService call, got %d", h.restartOldCount.Load())
		}
		h.mu.Lock()
		gotExe := h.lastRestartedOldExe
		h.mu.Unlock()
		if gotExe != actualCLIExe {
			t.Fatalf("R11-2b rollback restarted %q instead of actual running %q (stale desktop was %q)", gotExe, actualCLIExe, staleDesktopExe)
		}
	})

	// R11-2c: An interrupted handover.json or upgrade.json with WasServiceRunning=true && OldExecutable=""
	// MUST NOT silently delete the journal! It persists Phase=restoring_service and keeps the journal
	// until the old service is observed running again.
	t.Run("R11_2c_InterruptedJournalMissingOldExeRefusesSilentDelete", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "r11-2c-missing-exe")
		m1, v1 := buildTestManifestVariant(t, "r11-2c-v1", eq.Source, eq.Dimensions, "ui-1", "k-1")
		m2, v2 := buildTestManifestVariant(t, "r11-2c-v2", eq.Source, eq.Dimensions, "ui-2", "k-1")
		r1, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		storeID := r1.Streaming().Store.StoreID()
		_ = r1.Close()

		h := &mockLiveHarness{t: t, dataDir: dir, targetManifest: m2, targetVector: v2}
		t.Cleanup(func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) })
		req := UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, Live: h,
			Activation: boundedstore.UpgradeActivation{Kind: "cli"},
		}

		// Part 1: handover.json with WasServiceRunning=true, OldExecutable="".
		hj := boundedstore.HandoverJournal{
			Schema:            boundedstore.HandoverJournalSchema,
			SourceComposition: m1.Identity,
			TargetComposition: m2.Identity,
			StoreID:           storeID,
			Phase:             boundedstore.UpgradePhaseRollingBack,
			Activation: boundedstore.UpgradeActivation{
				Kind:              "cli",
				WasServiceRunning: true,
				OldExecutable:     "",
			},
			CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		if err := boundedstore.WriteHandoverJournal(dir, hj); err != nil {
			t.Fatal(err)
		}
		if _, err := RollbackUpgrade(ctx, req); err == nil {
			t.Fatal("R11-2c expected RollbackUpgrade error when handover.json lacks OldExecutable")
		}
		hjKept, err := boundedstore.ReadHandoverJournal(dir)
		if err != nil || hjKept.Phase != boundedstore.UpgradePhaseRestoringService {
			t.Fatalf("R11-2c handover.json was silently deleted or wrong phase: h=%+v err=%v", hjKept, err)
		}
		// Once user manually restarts the old service, retrying RollbackUpgrade cleanly clears handover.json!
		rOld, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		h.mu.Lock()
		h.runtime = rOld
		h.admitting = true
		h.compositionID = m1.Identity
		h.mu.Unlock()
		if res, err := RollbackUpgrade(ctx, req); err != nil || res.Status != "rolled_back" {
			t.Fatalf("R11-2c expected RollbackUpgrade to finalize once old service is running: res=%+v err=%v", res, err)
		}
		if _, err := os.Stat(boundedstore.HandoverJournalPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected handover.json removed once old service running, got err=%v", err)
		}
		_ = h.StopUnmanaged(ctx)

		// Part 2: upgrade.json with WasServiceRunning=true, OldExecutable="".
		uj := boundedstore.UpgradeJournal{
			Schema:            boundedstore.UpgradeJournalSchema,
			ID:                strings.Repeat("d", 48),
			Mode:              boundedstore.UpgradeModeExclusiveLegacy,
			Phase:             boundedstore.UpgradePhaseRestoringService,
			SourceID:          storeID,
			TargetID:          storeID,
			RollbackTargetID:  storeID,
			SourceComposition: m1.Identity,
			TargetComposition: m2.Identity,
			Activation: boundedstore.UpgradeActivation{
				Kind:              "cli",
				WasServiceRunning: true,
				OldExecutable:     "",
			},
			CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		if err := boundedstore.WriteUpgradeJournal(dir, uj); err != nil {
			t.Fatal(err)
		}
		if _, err := RollbackUpgrade(ctx, req); err == nil {
			t.Fatal("R11-2c expected RollbackUpgrade error when upgrade.json lacks OldExecutable")
		}
		ujKept, err := boundedstore.ReadUpgradeJournal(dir)
		if err != nil || ujKept.Phase != boundedstore.UpgradePhaseRestoringService {
			t.Fatalf("R11-2c upgrade.json was silently deleted or wrong phase: j=%+v err=%v", ujKept, err)
		}
	})

	// R11-3: ExpectedSystemID mismatch during isolated VERIFYING aborts & cleans up
	// candidate copy BEFORE flipping storage.json or calling UpdateEntrypoints!
	t.Run("R11_3_ExpectedSystemIDMismatchRollsBackBeforePublish", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "r11-3-sysid-mismatch")
		m1, v1 := buildTestManifestVariant(t, "r11-3-v1", eq.Source, eq.Dimensions, "ui-1", "k-1")
		m2, v2 := buildTestManifestVariant(t, "r11-3-v2", eq.Target, eq.Dimensions, "ui-2", "k-2")
		r1, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r1.UserControl().InitializeOwner("owner"); err != nil {
			t.Fatal(err)
		}
		realSysID := r1.UserControl().SystemID()
		origStoreID := r1.Streaming().Store.StoreID()
		_ = r1.Close()

		h := &mockLiveHarness{t: t, dataDir: dir, targetManifest: m2, targetVector: v2}
		t.Cleanup(func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) })
		req := UpgradeRequest{
			DataDir:                    dir,
			ProductSemantics:           Collaborative,
			VectorBundleDir:            t.TempDir(),
			ExpectedSystemID:           "ow_wrong_expected_system_id",
			RequireInitializedIdentity: true,
			Manifest:                   &m2,
			Vector:                     v2,
			Live:                       h,
			Activation: boundedstore.UpgradeActivation{
				Kind:          "desktop_install",
				NewExecutable: "new-v2.exe",
			},
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil || !strings.Contains(err.Error(), "身份") {
			t.Fatalf("R11-3 expected system identity mismatch error, got %v (realSysID=%s)", err, realSysID)
		}
		if h.entryUpdatedCount != 0 {
			t.Fatalf("R11-3 UpdateEntrypoints was called %d times despite SystemID mismatch!", h.entryUpdatedCount)
		}
		insAfter, err := boundedstore.InspectDeployment(ctx, dir)
		if err != nil || insAfter.StoreID != origStoreID || insAfter.HasUpgradeJournal || insAfter.MarkerFormat != boundedstore.ActiveMarkerFormat {
			t.Fatalf("R11-3 source store/marker/journal not cleanly restored after mismatch: ins=%+v err=%v", insAfter, err)
		}
		entries, err := os.ReadDir(filepath.Join(dir, "stores"))
		if err != nil || len(entries) != 1 || entries[0].Name() != origStoreID {
			t.Fatalf("R11-3 candidate copy leaked after mismatch rollback: entries=%v err=%v", entries, err)
		}
	})
}

type failStopKeepAliveWrapper struct {
	*mockLiveHarness
	stopErr error
}

func (w *failStopKeepAliveWrapper) StopUnmanaged(ctx context.Context) error {
	w.mockLiveHarness.stopCount.Add(1)
	return w.stopErr
}

func TestStep5RegressionsR12(t *testing.T) {
	ctx := context.Background()
	const secret = "TOP_SECRET_R12_1_PLAINTEXT_MUST_NOT_COMPLETE_WITH_SOURCE"

	seedOfflineCleaningForget := func(t *testing.T) (string, string, composition.Manifest, *testSpaceVector, composition.Manifest, *testSpaceVector) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "r12-1-forget")
		m1, v1 := buildTestManifestVariant(t, "r12-v1", "emb_r12_src_11111111111111111111", 512, "ui-1", "k-1")
		m2, v2 := buildTestManifestVariant(t, "r12-v2", "emb_r12_dst_22222222222222222222", 512, "ui-2", "k-2")
		r1, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := r1.UserControl().InitializeOwner("owner")
		if err != nil {
			t.Fatal(err)
		}
		ownerCtx := informationcontrol.Authenticate(ctx, tok)
		created, err := r1.Product().Create(ownerCtx, contract.CreateInput{
			Kind:    domain.KindGeneral,
			Content: secret,
		})
		if err != nil {
			t.Fatal(err)
		}
		srcID := r1.Streaming().Store.StoreID()
		if err := r1.Close(); err != nil {
			t.Fatal(err)
		}

		// Stage + CommitForget with PauseMaintenance=true so source deterministically stays in state='cleaning' with plaintext present!
		budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
		if err != nil {
			t.Fatal(err)
		}
		srcDB := filepath.Join(dir, "stores", srcID, "ownward.sqlite")
		st, err := boundedstore.Open(ctx, srcDB, boundedstore.Options{
			Budget:           budget,
			LockPath:         filepath.Join(dir, "assets", ".ownward.lock"),
			PauseMaintenance: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.StageForget(ctx, "op-r12-1", []boundedstore.ForgetTarget{{ID: created.Information.ID, Revision: created.Information.Revision}}); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		if err := st.CommitForget(ctx, "op-r12-1"); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
		state, err := st.ForgetState(ctx, "op-r12-1")
		if err != nil || state != "cleaning" {
			_ = st.Close()
			t.Fatalf("expected seeded forget state=cleaning, got %q err=%v", state, err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		rawSrc, err := os.ReadFile(srcDB)
		if err != nil || !strings.Contains(string(rawSrc), secret) {
			t.Fatalf("expected seeded source SQLite to still contain secret plaintext before upgrade: err=%v", err)
		}
		return dir, srcID, m1, v1, m2, v2
	}

	readForgetStateSQL := func(t *testing.T, dbPath string) (string, int) {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var state string
		if err := db.QueryRow("SELECT state FROM forget_operations WHERE id='op-r12-1'").Scan(&state); err != nil {
			t.Fatal(err)
		}
		var assets int
		if err := db.QueryRow("SELECT count(*) FROM assets").Scan(&assets); err != nil {
			t.Fatal(err)
		}
		return state, assets
	}

	// R12-1a: Exact reproduction of Codex's offline cleaning-forget + rebuild + KeepRollback counterexample,
	// plus full lifecycle completion upon subsequent open/DrainMaintenance.
	t.Run("R12_1a_OfflinePendingForgetRebuildKeepRollbackNeverFalseComplete", func(t *testing.T) {
		dir, srcID, _, _, m2, v2 := seedOfflineCleaningForget(t)
		res, err := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			KeepRollback: true, Manifest: &m2, Vector: v2,
			Activation: boundedstore.UpgradeActivation{Kind: "cli"},
		})
		if err != nil || res.Status != "activated" {
			t.Fatalf("expected activated upgrade with KeepRollback, got res=%+v err=%v", res, err)
		}
		ins, err := boundedstore.InspectDeployment(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		if !ins.HasPendingForget {
			t.Fatalf("R12-1a target falsely cleared HasPendingForget while source %s still retained plaintext!", srcID)
		}
		targetDB := filepath.Join(dir, "stores", ins.StoreID, "ownward.sqlite")
		state, assetRows := readForgetStateSQL(t, targetDB)
		if state != "cleaning" || assetRows != 0 {
			t.Fatalf("R12-1a expected target state=cleaning & 0 assets while source retained, got state=%q assets=%d", state, assetRows)
		}
		// Rollback MUST refuse while pending forget remains!
		if _, rbErr := RollbackUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2,
		}); rbErr == nil {
			t.Fatal("expected RollbackUpgrade refusal while pending forget exists")
		}

		// Opening upgraded deployment normally & draining maintenance MUST purge retained source, remove upgrade.json, and ONLY THEN mark complete!
		r2, err := openVariantRuntime(t, dir, m2, v2)
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Close()
		if err := r2.Streaming().Store.DrainMaintenance(ctx); err != nil {
			t.Fatal(err)
		}
		finalState, err := r2.Streaming().Store.ForgetState(ctx, "op-r12-1")
		if err != nil || finalState != "complete" {
			t.Fatalf("expected final forget state=complete after source purge, got %q err=%v", finalState, err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "stores", srcID)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("R12-1a retained source dir %s survived forget completion: %v", srcID, statErr)
		}
		if _, statErr := os.Stat(boundedstore.UpgradeJournalPath(dir)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("R12-1a upgrade.json survived forget completion: %v", statErr)
		}
		_ = filepath.WalkDir(filepath.Join(dir, "stores"), func(path string, d os.DirEntry, wErr error) error {
			if wErr == nil && !d.IsDir() {
				if raw, rErr := os.ReadFile(path); rErr == nil && strings.Contains(string(raw), secret) {
					t.Fatalf("R12-1a secret plaintext survived in %s after complete", path)
				}
			}
			return nil
		})
	})

	// R12-1b: Pre-publish failure (during VERIFYING) and pre-publish CancelUpgrade MUST NEVER
	// let candidate maintenance delete the sole active source store!
	t.Run("R12_1b_PrePublishFailureAndCancelPreserveSoleSource", func(t *testing.T) {
		dir, srcID, m1, v1, m2, v2 := seedOfflineCleaningForget(t)
		// Force failure inside VERIFYING after transformTargetStore ran rebuild + DrainMaintenance!
		if _, err := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			ExpectedSystemID: "ow_force_verify_mismatch", KeepRollback: true,
			Manifest: &m2, Vector: v2,
			Activation: boundedstore.UpgradeActivation{Kind: "cli"},
		}); err == nil {
			t.Fatal("expected VERIFYING failure on ExpectedSystemID mismatch")
		}
		if _, err := os.Stat(filepath.Join(dir, "stores", srcID, "ownward.sqlite")); err != nil {
			t.Fatalf("R12-1b sole active source %s was deleted on pre-publish VERIFYING failure! err=%v", srcID, err)
		}

		// Also verify crash right after upgrading -> CancelUpgrade preserves sole source cleanly,
		// and reopening source completes forget cleanly!
		if _, err := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			KeepRollback: true, Manifest: &m2, Vector: v2,
			FaultHook: func(phase string) error {
				if phase == boundedstore.UpgradePhaseUpgrading {
					return errors.New("crash after upgrading")
				}
				return nil
			},
			Activation: boundedstore.UpgradeActivation{Kind: "cli"},
		}); err == nil {
			t.Fatal("expected injected crash after upgrading")
		}
		if res, err := CancelUpgrade(ctx, UpgradeRequest{DataDir: dir}); err != nil || res.Status != "cancelled" {
			t.Fatalf("CancelUpgrade failed: res=%+v err=%v", res, err)
		}
		r1, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatalf("sole source damaged after pre-publish cancel: %v", err)
		}
		defer r1.Close()
		if err := r1.Streaming().Store.DrainMaintenance(ctx); err != nil {
			t.Fatal(err)
		}
		if st, err := r1.Streaming().Store.ForgetState(ctx, "op-r12-1"); err != nil || st != "complete" {
			t.Fatalf("source could not complete forget after cancel: state=%q err=%v", st, err)
		}
	})

	// R12-1c: Live service probing (AllowProbingOpen=true) defers source purge & forget completion
	// until AdmitLive flips admitting=true, then immediately purges source and completes honestly!
	t.Run("R12_1c_LiveProbingDefersForgetCompletionUntilAdmit", func(t *testing.T) {
		dir, srcID, _, _, m2, v2 := seedOfflineCleaningForget(t)
		h := &mockLiveHarness{t: t, dataDir: dir, targetManifest: m2, targetVector: v2}
		t.Cleanup(func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) })

		var probeSourceExisted bool
		var probeForgetState string
		h.onUpdateEntrypoints = func(j *boundedstore.UpgradeJournal) error {
			// While probing (before AdmitLive), source MUST still exist and forget MUST still be cleaning!
			_, statErr := os.Stat(filepath.Join(dir, "stores", srcID, "ownward.sqlite"))
			probeSourceExisted = statErr == nil
			h.mu.Lock()
			pr := h.probingRuntime
			h.mu.Unlock()
			if pr != nil {
				_ = pr.Streaming().Store.DrainMaintenance(ctx)
				probeForgetState, _ = pr.Streaming().Store.ForgetState(ctx, "op-r12-1")
			}
			return nil
		}
		res, err := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			KeepRollback: true, Manifest: &m2, Vector: v2, Live: h,
			Activation: boundedstore.UpgradeActivation{Kind: "desktop_install", NewExecutable: "new-v2.exe"},
		})
		if err != nil || res.Status != "activated" {
			t.Fatalf("live upgrade failed: res=%+v err=%v", res, err)
		}
		if !probeSourceExisted || probeForgetState != "cleaning" {
			t.Fatalf("R12-1c probing prematurely purged/completed forget before /admit: srcExisted=%v state=%q", probeSourceExisted, probeForgetState)
		}
		// Now that AdmitLive succeeded and called EnableForgetCompletion(), draining live runtime purges source & marks complete!
		h.mu.Lock()
		liveRT := h.runtime
		h.mu.Unlock()
		if err := liveRT.Streaming().Store.DrainMaintenance(ctx); err != nil {
			t.Fatal(err)
		}
		finalState, err := liveRT.Streaming().Store.ForgetState(ctx, "op-r12-1")
		if err != nil || finalState != "complete" {
			t.Fatalf("R12-1c expected complete after admit + drain, got %q err=%v", finalState, err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "stores", srcID)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("R12-1c retained source survived post-admit forget drain: %v", statErr)
		}
	})

	// R12-1d: Default KeepRollback=false offline commit deletes source immediately; target remains
	// honest ('cleaning') until next normal open drains WAL TRUNCATE and marks 'complete'.
	t.Run("R12_1d_OfflineDefaultCommitDeletesSourceThenFinalizesOnOpen", func(t *testing.T) {
		dir, srcID, _, _, m2, v2 := seedOfflineCleaningForget(t)
		res, err := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			KeepRollback: false, Manifest: &m2, Vector: v2,
			Activation: boundedstore.UpgradeActivation{Kind: "cli"},
		})
		if err != nil || res.Status != "committed" || !res.Finalized {
			t.Fatalf("expected committed offline upgrade, got res=%+v err=%v", res, err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "stores", srcID)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected source deleted on default commit, got %v", statErr)
		}
		r2, err := openVariantRuntime(t, dir, m2, v2)
		if err != nil {
			t.Fatal(err)
		}
		defer r2.Close()
		if err := r2.Streaming().Store.DrainMaintenance(ctx); err != nil {
			t.Fatal(err)
		}
		if st, err := r2.Streaming().Store.ForgetState(ctx, "op-r12-1"); err != nil || st != "complete" {
			t.Fatalf("expected complete after normal open drain, got %q err=%v", st, err)
		}
	})

	// R12-2a: Regime A writes durable upgrade.json BEFORE StopUnmanaged!
	// Verifies all 3 crash/recovery states:
	//  1. Crash AFTER StopUnmanaged before L3 -> fresh CancelUpgrade restarts exact oldExe (never phase=none!).
	//  2. Crash AFTER StopUnmanaged before L3 -> fresh ExecuteUpgrade resumes forward cleanly!
	//  3. Crash BEFORE StopUnmanaged ("尚未停") -> fresh CancelUpgrade removes journal with 0 stops/restarts!
	t.Run("R12_2a_RegimeADurableJournalBeforeStopCoversCrashCancelAndResume", func(t *testing.T) {
		seedLegacyLive := func(t *testing.T) (string, *mockLiveHarness, UpgradeRequest, composition.Manifest, *testSpaceVector) {
			dir := filepath.Join(t.TempDir(), "r12-2a-legacy")
			m1, v1 := buildTestManifestVariant(t, "r12-2a-v1", "emb_r122_src_1111111111111111111", 512, "ui-1", "k-1")
			m2, v2 := buildTestManifestVariant(t, "r12-2a-v2", "emb_r122_dst_2222222222222222222", 512, "ui-2", "k-2")
			r1, err := openVariantRuntime(t, dir, m1, v1)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r1.UserControl().InitializeOwner("owner"); err != nil {
				t.Fatal(err)
			}
			h := &mockLiveHarness{
				t: t, dataDir: dir, runtime: r1, admitting: true,
				serviceIdentity: "svc-legacy-r12-2", compositionID: m1.Identity,
				executable:     `C:\LegacyCLI\ownward-v1.exe`,
				legacyProtocol: true,
				targetManifest: m2, targetVector: v2,
			}
			t.Cleanup(func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) })
			req := UpgradeRequest{
				DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
				Manifest: &m2, Vector: v2, Live: h,
				Activation: boundedstore.UpgradeActivation{Kind: "cli", NewExecutable: `C:\NewCLI\ownward-v2.exe`},
			}
			return dir, h, req, m1, v1
		}

		// Subcase 1: Crash right after StopUnmanaged before L3 -> fresh CancelUpgrade recovers exact oldExe!
		dir1, h1, req1, m1_1, v1_1 := seedLegacyLive(t)
		req1Crash := req1
		req1Crash.FaultHook = func(phase string) error {
			if phase == "after_stop_before_l3" {
				return errors.New("simulated process exit right after StopUnmanaged")
			}
			return nil
		}
		if _, err := ExecuteUpgrade(ctx, req1Crash); err == nil {
			t.Fatal("expected injected crash after StopUnmanaged")
		}
		if h1.stopCount.Load() != 1 || h1.runtime != nil {
			t.Fatalf("expected old runtime stopped once before crash, stopCount=%d alive=%v", h1.stopCount.Load(), h1.runtime != nil)
		}
		jDisk, err := boundedstore.ReadUpgradeJournal(dir1)
		if err != nil || jDisk.Phase != boundedstore.UpgradePhaseIsolating || !jDisk.Activation.WasServiceRunning || jDisk.Activation.OldExecutable != `C:\LegacyCLI\ownward-v1.exe` {
			t.Fatalf("R12-2a durable journal missing or incomplete after post-stop crash: j=%+v err=%v", jDisk, err)
		}
		// Brand-new process (fresh harness with zero in-memory state!) calls CancelUpgrade:
		h1Fresh := &mockLiveHarness{t: t, dataDir: dir1, targetManifest: *req1.Manifest, targetVector: req1.Vector}
		t.Cleanup(func() { _ = h1Fresh.StopProbingService(ctx); _ = h1Fresh.StopUnmanaged(ctx) })
		h1Fresh.onRestartOld = func(exe string) error {
			rBack, err := openVariantRuntime(t, dir1, m1_1, v1_1)
			if err != nil {
				return err
			}
			h1Fresh.mu.Lock()
			h1Fresh.runtime = rBack
			h1Fresh.admitting = true
			h1Fresh.compositionID = m1_1.Identity
			h1Fresh.mu.Unlock()
			return nil
		}
		cancelRes, err := CancelUpgrade(ctx, UpgradeRequest{DataDir: dir1, Live: h1Fresh})
		if err != nil || cancelRes.Status != "cancelled" || cancelRes.Phase != "cancelled" || !cancelRes.Finalized {
			t.Fatalf("R12-2a fresh CancelUpgrade failed after post-stop crash: res=%+v err=%v", cancelRes, err)
		}
		if h1Fresh.restartOldCount.Load() != 1 || h1Fresh.lastRestartedOldExe != `C:\LegacyCLI\ownward-v1.exe` || h1Fresh.runtime == nil {
			t.Fatalf("R12-2a fresh CancelUpgrade did not restart exact old executable: count=%d exe=%q alive=%v",
				h1Fresh.restartOldCount.Load(), h1Fresh.lastRestartedOldExe, h1Fresh.runtime != nil)
		}
		if _, statErr := os.Stat(boundedstore.UpgradeJournalPath(dir1)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected upgrade.json removed after cancel recovery, got %v", statErr)
		}

		// Subcase 2: Crash right after StopUnmanaged before L3 -> fresh ExecuteUpgrade resumes forward cleanly!
		dir2, _, req2, _, _ := seedLegacyLive(t)
		req2Crash := req2
		req2Crash.FaultHook = func(phase string) error {
			if phase == "after_stop_before_l3" {
				return errors.New("simulated process exit right after StopUnmanaged")
			}
			return nil
		}
		if _, err := ExecuteUpgrade(ctx, req2Crash); err == nil {
			t.Fatal("expected injected crash")
		}
		h2Fresh := &mockLiveHarness{t: t, dataDir: dir2, targetManifest: *req2.Manifest, targetVector: req2.Vector}
		t.Cleanup(func() { _ = h2Fresh.StopProbingService(ctx); _ = h2Fresh.StopUnmanaged(ctx) })
		req2Resume := req2
		req2Resume.Live = h2Fresh
		res2, err := ExecuteUpgrade(ctx, req2Resume)
		if err != nil || res2.Status != "committed" || !res2.Finalized {
			t.Fatalf("R12-2a forward resume after post-stop crash failed: res=%+v err=%v", res2, err)
		}

		// Subcase 3: Crash BEFORE StopUnmanaged ("尚未停") -> fresh CancelUpgrade removes journal with ZERO stops/restarts!
		dir3, h3, req3, _, _ := seedLegacyLive(t)
		req3Crash := req3
		req3Crash.FaultHook = func(phase string) error {
			if phase == "before_stop_after_journal" {
				return errors.New("simulated crash right after journal before StopUnmanaged")
			}
			return nil
		}
		if _, err := ExecuteUpgrade(ctx, req3Crash); err == nil {
			t.Fatal("expected injected pre-stop crash")
		}
		if h3.stopCount.Load() != 0 || h3.runtime == nil {
			t.Fatalf("expected old service still running before stop, stopCount=%d alive=%v", h3.stopCount.Load(), h3.runtime != nil)
		}
		cancelPre, err := CancelUpgrade(ctx, UpgradeRequest{DataDir: dir3, Live: h3})
		if err != nil || cancelPre.Status != "cancelled" || cancelPre.Phase != "cancelled" {
			t.Fatalf("R12-2a pre-stop cancel failed: res=%+v err=%v", cancelPre, err)
		}
		if h3.stopCount.Load() != 0 || h3.restartOldCount.Load() != 0 || h3.runtime == nil {
			t.Fatalf("R12-2a pre-stop cancel unnecessarily disrupted still-running old service: stops=%d restarts=%d alive=%v",
				h3.stopCount.Load(), h3.restartOldCount.Load(), h3.runtime != nil)
		}
		if _, statErr := os.Stat(boundedstore.UpgradeJournalPath(dir3)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected upgrade.json removed on pre-stop cancel, got %v", statErr)
		}
	})

	// R12-2b: StopUnmanaged returns error AFTER stopping old service -> ExecuteUpgrade immediately
	// recovers old service (or preserves journal if restart also fails), in BOTH Regime A and direct handover!
	// And when StopUnmanaged fails WITHOUT stopping old service, journal is cleaned and old service stays undisturbed.
	t.Run("R12_2b_StopErrorAfterStopAutoRecoversOldServiceInRegimeAAndHandover", func(t *testing.T) {
		runStopErrorCase := func(t *testing.T, compatible bool, actuallyStopped bool) {
			dir := filepath.Join(t.TempDir(), "r12-2b")
			m1, v1 := buildTestManifestVariant(t, "r12-2b-v1", "emb_r122b_src_111111111111111111", 512, "ui-1", "k-1")
			targetSpace := "emb_r122b_dst_222222222222222222"
			if compatible {
				targetSpace = "emb_r122b_src_111111111111111111"
			}
			m2, v2 := buildTestManifestVariant(t, "r12-2b-v2", targetSpace, 512, "ui-2", "k-1")
			r1, err := openVariantRuntime(t, dir, m1, v1)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r1.UserControl().InitializeOwner("owner"); err != nil {
				t.Fatal(err)
			}
			h := &mockLiveHarness{
				t: t, dataDir: dir, runtime: r1, admitting: true,
				serviceIdentity: "svc-r12-2b", compositionID: m1.Identity,
				executable:     `C:\LegacyCLI\r12-2b-old.exe`,
				legacyProtocol: true,
				targetManifest: m2, targetVector: v2,
			}
			t.Cleanup(func() { _ = h.StopProbingService(ctx); _ = h.StopUnmanaged(ctx) })
			var liveClient LiveServiceClient = h
			if actuallyStopped {
				h.onStopUnmanaged = func(r *Runtime) error {
					return errors.New("injected error AFTER stopping old runtime")
				}
				h.onRestartOld = func(exe string) error {
					rBack, err := openVariantRuntime(t, dir, m1, v1)
					if err != nil {
						return err
					}
					h.mu.Lock()
					h.runtime = rBack
					h.admitting = true
					h.compositionID = m1.Identity
					h.mu.Unlock()
					return nil
				}
			} else {
				liveClient = &failStopKeepAliveWrapper{mockLiveHarness: h, stopErr: errors.New("injected stop refusal without stopping")}
			}

			_, err = ExecuteUpgrade(ctx, UpgradeRequest{
				DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
				Manifest: &m2, Vector: v2, Live: liveClient,
				Activation: boundedstore.UpgradeActivation{Kind: "cli", NewExecutable: `C:\NewCLI\r12-2b-new.exe`},
			})
			if err == nil {
				t.Fatal("expected ExecuteUpgrade to return StopUnmanaged error")
			}
			if actuallyStopped {
				if h.restartOldCount.Load() != 1 || h.lastRestartedOldExe != `C:\LegacyCLI\r12-2b-old.exe` || h.runtime == nil {
					t.Fatalf("expected old service auto-restarted after post-stop error: count=%d exe=%q alive=%v",
						h.restartOldCount.Load(), h.lastRestartedOldExe, h.runtime != nil)
				}
			} else {
				if h.restartOldCount.Load() != 0 || h.runtime == nil {
					t.Fatalf("expected still-alive old service untouched on pre-stop error: restarts=%d alive=%v",
						h.restartOldCount.Load(), h.runtime != nil)
				}
			}
			if _, statErr := os.Stat(boundedstore.UpgradeJournalPath(dir)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("upgrade.json leaked after recovery: %v", statErr)
			}
			if _, statErr := os.Stat(boundedstore.HandoverJournalPath(dir)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("handover.json leaked after recovery: %v", statErr)
			}
		}

		t.Run("RegimeA_StoppedThenErr", func(t *testing.T) { runStopErrorCase(t, false, true) })
		t.Run("RegimeA_StillAliveErr", func(t *testing.T) { runStopErrorCase(t, false, false) })
		t.Run("Handover_StoppedThenErr", func(t *testing.T) { runStopErrorCase(t, true, true) })
		t.Run("Handover_StillAliveErr", func(t *testing.T) { runStopErrorCase(t, true, false) })
	})
}

type failProbeStatusWrapper struct {
	*mockLiveHarness
	probeErr error
}

func (f *failProbeStatusWrapper) ProbeStatus(ctx context.Context) (LiveServiceStatus, error) {
	return LiveServiceStatus{}, f.probeErr
}

func TestStep5RegressionsR14(t *testing.T) {
	t.Run("R13_1_CompatibleHandoverProbePendingForgetDeferredUntilAdmit", func(t *testing.T) {
		ctx := context.Background()
		dir := filepath.Join(t.TempDir(), "library")
		m1, v1 := buildTestManifestVariant(t, "r14-probe-old", "emb_r14_same_space", 512, "ui-old", "same-kernel")
		m2, v2 := buildTestManifestVariant(t, "r14-probe-new", "emb_r14_same_space", 512, "ui-new", "same-kernel")
		res := resources{
			openVector: func(string, composition.Manifest) (contract.VectorCapability, error) {
				return v1, nil
			},
		}
		r, err := openBoundedInternal(Request{DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir()}, m1, res, nil, "", true)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := r.UserControl().InitializeOwner("r14 owner")
		if err != nil {
			t.Fatal(err)
		}
		owner := informationcontrol.Authenticate(ctx, tok)
		a, err := r.Product().Create(owner, contract.CreateInput{Kind: domain.KindGeneral, Content: "pending forget during compatible handover"})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Streaming().Store.StageForget(ctx, "r14-probe-pending", []boundedstore.ForgetTarget{{ID: a.Information.ID, Revision: a.Information.Revision}}); err != nil {
			t.Fatal(err)
		}
		if err := r.Streaming().Store.CommitForget(ctx, "r14-probe-pending"); err != nil {
			t.Fatal(err)
		}

		h := &mockLiveHarness{
			t:               t,
			dataDir:         dir,
			runtime:         r,
			admitting:       true,
			serviceIdentity: "r14-original-service",
			compositionID:   m1.Identity,
			executable:      "original.exe",
			targetManifest:  m2,
			targetVector:    v2,
		}
		t.Cleanup(func() {
			_ = h.StopProbingService(context.Background())
			_ = h.StopUnmanaged(context.Background())
		})

		// Phase 1: Entrypoint update fails BEFORE /admit, even when DrainMaintenance is
		// invoked directly on the probing store. business_write_seq MUST NOT advance,
		// forget MUST stay cleaning, and old service MUST recover completely.
		var beforeSeq, afterSeq uint64
		var probeForgetState string
		h.onUpdateEntrypoints = func(j *boundedstore.UpgradeJournal) error {
			h.mu.Lock()
			probe := h.probingRuntime
			h.mu.Unlock()
			hj, e := boundedstore.ReadHandoverJournal(dir)
			if e != nil {
				return e
			}
			beforeSeq = hj.BaselineBusinessWriteSeq
			if e = probe.Streaming().Store.DrainMaintenance(ctx); e != nil {
				return e
			}
			stamp, e := probe.Streaming().Store.StoreStamp(ctx)
			if e != nil {
				return e
			}
			afterSeq = stamp.BusinessWriteSeq
			probeForgetState, _ = probe.Streaming().Store.ForgetState(ctx, "r14-probe-pending")
			return errors.New("injected desktop entry update failure before admit")
		}
		h.onRestartOld = func(string) error {
			back, e := openBoundedInternal(Request{DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir()}, m1, res, nil, "", true)
			if e != nil {
				return e
			}
			h.mu.Lock()
			h.runtime = back
			h.compositionID = m1.Identity
			h.admitting = true
			h.mu.Unlock()
			return nil
		}

		_, upErr := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, Live: h,
			Activation: boundedstore.UpgradeActivation{Kind: "desktop_install", NewExecutable: "target.exe"},
		})
		if upErr == nil {
			t.Fatal("expected injected entry failure")
		}
		if afterSeq != beforeSeq {
			t.Fatalf("unadmitted probing maintenance advanced business_write_seq: before=%d after=%d", beforeSeq, afterSeq)
		}
		if probeForgetState != "cleaning" {
			t.Fatalf("expected unadmitted probe forget state to stay cleaning, got %q", probeForgetState)
		}
		if h.restartOldCount.Load() != 1 || h.runtime == nil {
			t.Fatalf("expected old service fully recovered: restarted=%d runtime=%v", h.restartOldCount.Load(), h.runtime != nil)
		}
		if _, jErr := boundedstore.ReadHandoverJournal(dir); !errors.Is(jErr, os.ErrNotExist) {
			t.Fatalf("expected handover.json removed after clean rollback, got err=%v", jErr)
		}

		// Phase 2: Retry compatible handover WITHOUT entry failure -> /admit succeeds,
		// EnableForgetCompletion lazily starts & wakes background maintenance, and the
		// pending forget drains to complete honestly!
		h.onUpdateEntrypoints = nil
		resUp, err := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, Live: h,
			Activation: boundedstore.UpgradeActivation{Kind: "desktop_install", NewExecutable: "target.exe"},
		})
		if err != nil || !resUp.Finalized {
			t.Fatalf("second compatible handover failed: res=%+v err=%v", resUp, err)
		}
		h.mu.Lock()
		admittedRT := h.runtime
		h.mu.Unlock()
		if admittedRT == nil {
			t.Fatal("expected admitted runtime after handover")
		}
		// Background maintenance was lazily started on admit and should complete the pending forget.
		deadline := time.Now().Add(5 * time.Second)
		var finalState string
		for time.Now().Before(deadline) {
			finalState, err = admittedRT.Streaming().Store.ForgetState(ctx, "r14-probe-pending")
			if err == nil && finalState == "complete" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if finalState != "complete" {
			t.Fatalf("expected lazily started admitted maintenance to complete pending forget, got state=%q err=%v", finalState, err)
		}
	})

	t.Run("R13_3_ResumeActivatingReusesSurvivingProbeBeforeServiceHealthyPersisted", func(t *testing.T) {
		ctx := context.Background()
		dir := filepath.Join(t.TempDir(), "library")
		m1, v1 := buildTestManifestVariant(t, "r14-act-old", "emb_r14_old_space_1111111111111", 512, "ui-old", "kern-v1")
		m2, v2 := buildTestManifestVariant(t, "r14-act-new", "emb_r14_new_space_2222222222222", 512, "ui-new", "kern-v2")
		r, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := r.UserControl().InitializeOwner("r14 owner")
		if err != nil {
			t.Fatal(err)
		}
		owner := informationcontrol.Authenticate(ctx, tok)
		if _, err := r.Product().Create(owner, contract.CreateInput{Kind: domain.KindGeneral, Content: "asset surviving activating crash"}); err != nil {
			t.Fatal(err)
		}

		h := &mockLiveHarness{
			t:               t,
			dataDir:         dir,
			runtime:         r,
			admitting:       true,
			serviceIdentity: "r14-act-src",
			compositionID:   m1.Identity,
			executable:      "old.exe",
			targetManifest:  m2,
			targetVector:    v2,
		}
		t.Cleanup(func() {
			_ = h.StopProbingService(context.Background())
			_ = h.StopUnmanaged(context.Background())
		})
		var startProbeCalls atomic.Int32
		h.onStartProbing = func() {
			startProbeCalls.Add(1)
		}

		// Crash right after StartProbingService returns healthy, BEFORE ServiceHealthy=true is persisted!
		_, err = ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, Live: h,
			Activation: boundedstore.UpgradeActivation{Kind: "desktop_install", NewExecutable: "new.exe"},
			FaultHook: func(phase string) error {
				if phase == "activating_after_probe_before_healthy" {
					return errors.New("simulated crash before ServiceHealthy persisted")
				}
				return nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "simulated crash before ServiceHealthy persisted") {
			t.Fatalf("expected injected crash before ServiceHealthy persisted, got %v", err)
		}
		j, err := boundedstore.ReadUpgradeJournal(dir)
		if err != nil {
			t.Fatalf("expected upgrade.json after crash: %v", err)
		}
		if j.Phase != boundedstore.UpgradePhaseActivating || j.Activation.ServiceHealthy {
			t.Fatalf("expected phase=activating service_healthy=false, got phase=%s healthy=%v", j.Phase, j.Activation.ServiceHealthy)
		}
		if startProbeCalls.Load() != 1 || h.probingRuntime == nil {
			t.Fatalf("expected single surviving probe runtime: calls=%d probing=%v", startProbeCalls.Load(), h.probingRuntime != nil)
		}

		// Retry ExecuteUpgrade: MUST reconcile & reuse the surviving live probe without a second StartProbingService call!
		res, err := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, Live: h,
			Activation: boundedstore.UpgradeActivation{Kind: "desktop_install", NewExecutable: "new.exe"},
		})
		if err != nil || !res.Finalized {
			t.Fatalf("retry ExecuteUpgrade after activating crash failed: res=%+v err=%v", res, err)
		}
		if startProbeCalls.Load() != 1 {
			t.Fatalf("R13-3 violated: retry spawned a duplicate probing service (StartProbingService calls=%d, want 1)", startProbeCalls.Load())
		}
		if _, err := boundedstore.ReadUpgradeJournal(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected committed upgrade.json removed, got err=%v", err)
		}
	})

	t.Run("R14_ProbeStatusErrorFailsClosedAcrossAllOrchestratorEntrypoints", func(t *testing.T) {
		ctx := context.Background()
		dir := filepath.Join(t.TempDir(), "library")
		m1, v1 := buildTestManifestVariant(t, "r14-fc-old", "emb_r14_fc_space_11111111111111", 512, "ui-old", "kern-v1")
		m2, v2 := buildTestManifestVariant(t, "r14-fc-new", "emb_r14_fc_space_11111111111111", 512, "ui-new", "kern-v1")
		r, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		h := &mockLiveHarness{
			t: t, dataDir: dir, runtime: r, admitting: true,
			serviceIdentity: "r14-fc-svc", compositionID: m1.Identity,
			targetManifest: m2, targetVector: v2,
		}
		t.Cleanup(func() { _ = h.StopUnmanaged(context.Background()) })
		wrapped := &failProbeStatusWrapper{mockLiveHarness: h, probeErr: context.Canceled}

		if _, err := ExecuteUpgrade(ctx, UpgradeRequest{DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(), Manifest: &m2, Vector: v2, Live: wrapped}); !errors.Is(err, context.Canceled) {
			t.Fatalf("ExecuteUpgrade did not fail closed on ProbeStatus error: %v", err)
		}
		if _, err := StatusUpgrade(ctx, dir, wrapped); !errors.Is(err, context.Canceled) {
			t.Fatalf("StatusUpgrade did not fail closed on ProbeStatus error: %v", err)
		}
		if _, err := RollbackUpgrade(ctx, UpgradeRequest{DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(), Live: wrapped}); !errors.Is(err, context.Canceled) {
			t.Fatalf("RollbackUpgrade did not fail closed on ProbeStatus error: %v", err)
		}
		if h.stopCount.Load() != 0 || h.runtime == nil {
			t.Fatalf("failed-closed ProbeStatus unexpectedly disrupted live runtime: stopCount=%d alive=%v", h.stopCount.Load(), h.runtime != nil)
		}
	})
}

type r15ManagedReadBeforeProbe struct {
	*mockLiveHarness
	source  string
	removed bool
}

func (h *r15ManagedReadBeforeProbe) StartProbingService(ctx context.Context, _ string) (string, int, error) {
	for i := 0; i < 10; i++ {
		if _, err := ReadControlAt(h.dataDir); err != nil {
			return "", 0, err
		}
		time.Sleep(15 * time.Millisecond)
		if _, err := os.Stat(h.source); errors.Is(err, os.ErrNotExist) {
			h.removed = true
			break
		}
	}
	return "", 0, errors.New("injected managed startup failure after preliminary control read")
}

type r15DirectAdmitDisconnect struct {
	*mockLiveHarness
	receiptErr error
}

func (h *r15DirectAdmitDisconnect) AdmitLive(ctx context.Context, op, target, service string) (boundedstore.AdmitResult, error) {
	if op != "" {
		return h.mockLiveHarness.AdmitLive(ctx, op, target, service)
	}
	h.mu.Lock()
	r := h.probingRuntime
	if r == nil {
		r = h.runtime
	}
	h.mu.Unlock()
	serverCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	err := r.Streaming().Store.AdmitDirectHandover(serverCtx, target, service, service, func() error {
		h.mu.Lock()
		h.runtime = r
		h.probingRuntime = nil
		h.admitting = true
		h.probing = false
		h.mu.Unlock()
		cancel()
		return nil
	})
	h.receiptErr = err
	if err != nil {
		return boundedstore.AdmitResult{}, err
	}
	return boundedstore.AdmitResult{Admitted: true, Finalized: true, Phase: "direct"}, nil
}

func seedR15PendingControlForget(t *testing.T) (string, composition.Manifest, *testSpaceVector, context.Context) {
	t.Helper()
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "library")
	m, v := buildTestManifestVariant(t, "r15-ctrl-pending", "emb_r15_ctrl_pending_1111111111", 512, "access-v1", "kern-v1")
	res := resources{
		openVector: func(string, composition.Manifest) (contract.VectorCapability, error) {
			return v, nil
		},
	}
	r, err := openBoundedInternal(Request{DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir()}, m, res, nil, "", true)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := r.UserControl().InitializeOwner("r15 owner")
	if err != nil {
		t.Fatal(err)
	}
	owner := informationcontrol.Authenticate(ctx, tok)
	a, err := r.Product().Create(owner, contract.CreateInput{Kind: domain.KindGeneral, Content: "r15 pending public forget target"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Product().Create(owner, contract.CreateInput{Kind: domain.KindGeneral, Content: "r15 unrelated surviving note"}); err != nil {
		t.Fatal(err)
	}
	r.Management().Close()
	targets := []contract.AssetVersion{{ID: a.Information.ID, Revision: a.Information.Revision}}
	if _, err := r.UserControl().Propose(owner, contract.ManagementRequest{ID: "r15-public-forget", Operation: "forget", Targets: targets}); err != nil {
		t.Fatal(err)
	}
	if err := r.UserControl().StartForget("r15-public-forget", targets); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return dir, m, v, owner
}

func TestStep5RegressionsR15(t *testing.T) {
	t.Run("R14_1_PreliminaryReadControlPreservesRollbackSourceAndRollbackVerifiesSourceFact", func(t *testing.T) {
		ctx := context.Background()
		dir, m1, v1, _ := seedR15PendingControlForget(t)
		ins, err := boundedstore.InspectDeployment(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		m2, v2 := buildTestManifestVariant(t, "r15-managed-target", "emb_r15_managed_target_22222222", 512, "access-v2", "kern-v2")
		h := &mockLiveHarness{t: t, dataDir: dir, targetManifest: m2, targetVector: v2}
		live := &r15ManagedReadBeforeProbe{mockLiveHarness: h, source: filepath.Join(dir, "stores", ins.StoreID)}
		t.Cleanup(func() {
			_ = h.StopProbingService(context.Background())
			_ = h.StopUnmanaged(context.Background())
		})
		_, upErr := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, KeepRollback: true, Live: live,
			Activation: boundedstore.UpgradeActivation{Kind: "managed_service", NewExecutable: "new.exe"},
		})
		if upErr == nil {
			t.Fatal("expected injected startup failure")
		}
		if live.removed {
			t.Fatal("R14-1 violated: ReadControlAt erased rollback source before probe startup")
		}
		if _, statErr := os.Stat(filepath.Join(live.source, "ownward.sqlite")); statErr != nil {
			t.Fatalf("R14-1 violated: rollback source sqlite missing after failed start: %v", statErr)
		}
		// Verify defense-in-depth: rollbackZeroWriteAfterPublish MUST refuse to delete target
		// when source copy does not exist on disk.
		dir2, _, _, _ := seedR15PendingControlForget(t)
		ins2, err := boundedstore.InspectDeployment(ctx, dir2)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir2, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, KeepRollback: true,
			Activation: boundedstore.UpgradeActivation{Kind: "cli"},
		})
		if err != nil {
			t.Fatal(err)
		}
		j2, err := boundedstore.ReadUpgradeJournal(dir2)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(dir2, "stores", ins2.StoreID)); err != nil {
			t.Fatal(err)
		}
		if rbErr := rollbackZeroWriteAfterPublish(ctx, UpgradeRequest{DataDir: dir2, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir()}, j2); rbErr == nil {
			t.Fatal("expected rollbackZeroWriteAfterPublish to refuse when rollback source is missing")
		}
		if _, statErr := os.Stat(filepath.Join(dir2, "stores", j2.TargetID, "ownward.sqlite")); statErr != nil {
			t.Fatalf("defense-in-depth violated: target store %s deleted despite missing source: %v", j2.TargetID, statErr)
		}
		_ = m1
		_ = v1
	})

	t.Run("R14_2_ProductCleanupRespectsProbeBarrierAndResumesOnAdmit", func(t *testing.T) {
		ctx := context.Background()
		dir, m, v, owner := seedR15PendingControlForget(t)
		res := resources{
			openVector: func(string, composition.Manifest) (contract.VectorCapability, error) {
				return v, nil
			},
		}
		r, err := openBoundedWith(Request{DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(), AllowProbingOpen: true}, m, res)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		stampBefore, err := r.Streaming().Store.StoreStamp(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Give cleanLoop plenty of time to misbehave if not properly paused.
		time.Sleep(200 * time.Millisecond)
		receipt, err := r.Management().Receipt(owner, "r15-public-forget")
		if err != nil {
			t.Fatal(err)
		}
		if receipt.Status == "completed" {
			t.Fatalf("R14-2 violated: unadmitted probing runtime marked public receipt completed (status=%s)", receipt.Status)
		}
		if err := r.Streaming().CleanForgotten(); !errors.Is(err, contract.ErrForgetCleanupDeferred) {
			t.Fatalf("expected CleanForgotten to return ErrForgetCleanupDeferred while probing, got %v", err)
		}
		stampAfter, err := r.Streaming().Store.StoreStamp(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if stampAfter.BusinessWriteSeq != stampBefore.BusinessWriteSeq {
			t.Fatalf("unadmitted probing runtime advanced business_write_seq: before=%d after=%d", stampBefore.BusinessWriteSeq, stampAfter.BusinessWriteSeq)
		}

		// Now admit: EnableForgetCompletion MUST resume BOTH storage maintenance AND product cleanLoop!
		r.Streaming().Store.EnableForgetCompletion()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			receipt, err = r.Management().Receipt(owner, "r15-public-forget")
			if err != nil {
				t.Fatal(err)
			}
			fState, _ := r.Streaming().Store.ForgetState(ctx, "r15-public-forget")
			if receipt.Status == "completed" && fState == "complete" {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		fState, _ := r.Streaming().Store.ForgetState(ctx, "r15-public-forget")
		t.Fatalf("admitted runtime did not converge both storage and product forget completion: receipt=%s storage=%s", receipt.Status, fState)
	})

	t.Run("R14_3_DirectAdmissionDisconnectCompletesReceiptAndMaintenance", func(t *testing.T) {
		ctx := context.Background()
		dir := filepath.Join(t.TempDir(), "library")
		m1, v1 := buildTestManifestVariant(t, "r15-admit-old", "emb_r15_admit_same_111111111111", 512, "access-old", "kern")
		m2, v2 := buildTestManifestVariant(t, "r15-admit-new", "emb_r15_admit_same_111111111111", 512, "access-new", "kern")
		res := resources{
			openVector: func(string, composition.Manifest) (contract.VectorCapability, error) {
				return v1, nil
			},
		}
		r, err := openBoundedInternal(Request{DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir()}, m1, res, nil, "", true)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := r.UserControl().InitializeOwner("r15 owner")
		if err != nil {
			t.Fatal(err)
		}
		a, err := r.Product().Create(informationcontrol.Authenticate(ctx, tok), contract.CreateInput{Kind: domain.KindGeneral, Content: "r15 admission disconnect forget target"})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Streaming().Store.StageForget(ctx, "r15-admit-forget", []boundedstore.ForgetTarget{{ID: a.Information.ID, Revision: a.Information.Revision}}); err != nil {
			t.Fatal(err)
		}
		if err := r.Streaming().Store.CommitForget(ctx, "r15-admit-forget"); err != nil {
			t.Fatal(err)
		}
		h := &mockLiveHarness{
			t: t, dataDir: dir, runtime: r, admitting: true,
			serviceIdentity: "r15-old-svc", compositionID: m1.Identity, executable: "old.exe",
			targetManifest: m2, targetVector: v2,
		}
		live := &r15DirectAdmitDisconnect{mockLiveHarness: h}
		t.Cleanup(func() {
			_ = h.StopProbingService(context.Background())
			_ = h.StopUnmanaged(context.Background())
		})
		resUp, upErr := ExecuteUpgrade(ctx, UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, Live: live,
			Activation: boundedstore.UpgradeActivation{Kind: "cli", NewExecutable: "new.exe"},
		})
		if upErr != nil || !resUp.Finalized {
			t.Fatalf("R14-3 expected clean admission despite client disconnect after flip: res=%+v err=%v", resUp, upErr)
		}
		if err := h.runtime.Streaming().Store.DrainMaintenance(ctx); err != nil {
			t.Fatal(err)
		}
		state, err := h.runtime.Streaming().Store.ForgetState(ctx, "r15-admit-forget")
		if err != nil || state != "complete" {
			t.Fatalf("R14-3 violated: forget stuck at %q (err=%v) after client disconnect during admit", state, err)
		}
		ins, err := h.runtime.Streaming().Store.InspectLiveStore(ctx, dir)
		if err != nil || ins.StoreCompat["last_handover_admitted"] != "true" {
			t.Fatalf("R14-3 violated: durable handover receipt missing after post-flip disconnect: compat=%v err=%v", ins.StoreCompat, err)
		}
	})
}

func TestStep5RegressionsR16(t *testing.T) {
	t.Run("R15_2_DesktopAdoptionOfCLIPublishingUpdatesEntrypointsBeforeCommit", func(t *testing.T) {
		ctx := context.Background()
		dir := filepath.Join(t.TempDir(), "library")
		m1, v1 := buildTestManifestVariant(t, "r16-adopt-old", "emb_r16_adopt_old_111111111111", 512, "old", "old")
		m2, v2 := buildTestManifestVariant(t, "r16-adopt-new", "emb_r16_adopt_new_222222222222", 512, "new", "new")
		r, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.UserControl().InitializeOwner("r16 owner"); err != nil {
			t.Fatal(err)
		}
		sourceID := r.Streaming().Store.StoreID()
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}

		// Step 1: CLI upgrade crashes at publishing_between_pointers (EntryState="not_applicable").
		req := UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2,
			Activation: boundedstore.UpgradeActivation{Kind: "cli", NewExecutable: "target.exe"},
			FaultHook: func(phase string) error {
				if phase == "publishing_between_pointers" {
					return errors.New("interrupted CLI publication")
				}
				return nil
			},
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected interrupted CLI publication")
		}
		jPre, err := boundedstore.ReadUpgradeJournal(dir)
		if err != nil || jPre.Phase != boundedstore.UpgradePhasePublishing || jPre.EntryState != boundedstore.EntryStateNotApplicable {
			t.Fatalf("unexpected CLI publishing fixture: err=%v phase=%s entry=%s", err, jPre.Phase, jPre.EntryState)
		}

		// Step 2: Adopt via desktop_install with failing UpdateEntrypoints -> MUST attempt UpdateEntrypoints
		// BEFORE /admit and MUST retain rollback source on failure!
		h := &mockLiveHarness{t: t, dataDir: dir, targetManifest: m2, targetVector: v2}
		t.Cleanup(func() {
			_ = h.StopProbingService(context.Background())
			_ = h.StopUnmanaged(context.Background())
		})
		entryAttempts := 0
		h.onUpdateEntrypoints = func(*boundedstore.UpgradeJournal) error {
			entryAttempts++
			return errors.New("desktop entry update denied")
		}
		req.FaultHook = nil
		req.Live = h
		req.Activation = boundedstore.UpgradeActivation{
			Kind:            "desktop_install",
			NewExecutable:   "target.exe",
			NewDesktopState: json.RawMessage(`{"executable":"target.exe","binding":{"system":"","data":""}}`),
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("R15-2 violated: expected UpdateEntrypoints failure to block commit")
		}
		if entryAttempts != 1 {
			t.Fatalf("R15-2 violated: expected UpdateEntrypoints called before commit, got attempts=%d", entryAttempts)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "stores", sourceID, "ownward.sqlite")); statErr != nil {
			t.Fatalf("R15-2 violated: rollback source deleted before entrypoint update succeeded: %v", statErr)
		}
		jMid, err := boundedstore.ReadUpgradeJournal(dir)
		if err != nil || jMid.EntryState != boundedstore.EntryStatePending || jMid.RollbackSourceState != boundedstore.RollbackStateRetained {
			t.Fatalf("expected pending entry & retained source after failed adoption: err=%v j=%+v", err, jMid)
		}

		// Step 3: Retry without entry error -> succeeds, updates entrypoints, admits, and commits cleanly!
		h.onUpdateEntrypoints = nil
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil || !res.Finalized || h.entryUpdatedCount == 0 {
			t.Fatalf("desktop adoption retry failed: res=%+v updates=%d err=%v", res, h.entryUpdatedCount, err)
		}
		if _, err := boundedstore.ReadUpgradeJournal(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected upgrade.json removed after commit, got %v", err)
		}
	})
}

func TestStep5RegressionsR17(t *testing.T) {
	t.Run("R16_2_AdmittingDesktopAdoptionPersistsMetadataAndRestoresOnRollback", func(t *testing.T) {
		ctx := context.Background()
		dir := filepath.Join(t.TempDir(), "library")
		m1, v1 := buildTestManifestVariant(t, "r17-admitting-old", "emb_r17_admit_old_111111111111", 512, "old", "old")
		m2, v2 := buildTestManifestVariant(t, "r17-admitting-new", "emb_r17_admit_new_222222222222", 512, "new", "new")
		r, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.UserControl().InitializeOwner("r17 owner"); err != nil {
			t.Fatal(err)
		}
		sourceID := r.Streaming().Store.StoreID()

		h := &mockLiveHarness{t: t, dataDir: dir, runtime: r, admitting: true, serviceIdentity: "r17-old-live", compositionID: m1.Identity, targetManifest: m2, targetVector: v2}
		t.Cleanup(func() {
			_ = h.StopProbingService(context.Background())
			_ = h.StopUnmanaged(context.Background())
		})
		h.onRestartOld = func(string) error {
			old, err := openVariantRuntime(t, dir, m1, v1)
			if err != nil {
				return err
			}
			h.mu.Lock()
			h.runtime = old
			h.compositionID = m1.Identity
			h.admitting = true
			h.mu.Unlock()
			return nil
		}

		// Step 1: CLI upgrade with KeepRollback=true interrupts right at admitting_handoff.
		req := UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, KeepRollback: true, Live: h,
			Activation: boundedstore.UpgradeActivation{Kind: "cli", NewExecutable: "new.exe"},
			FaultHook: func(phase string) error {
				if phase == boundedstore.UpgradePhaseAdmitting {
					return errors.New("interrupted before admit")
				}
				return nil
			},
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected fault at admitting_handoff")
		}
		jPre, err := boundedstore.ReadUpgradeJournal(dir)
		if err != nil || jPre.Phase != boundedstore.UpgradePhaseAdmitting || jPre.Activation.Kind != "cli" {
			t.Fatalf("unexpected pre-adoption journal: err=%v j=%+v", err, jPre)
		}

		// Step 2: First desktop adoption attempt fails UpdateEntrypoints -> MUST durably
		// record desktop metadata + EntryState=pending BEFORE failing and MUST retain rollback source!
		req.FaultHook = nil
		req.Activation = boundedstore.UpgradeActivation{
			Kind:            "desktop_install",
			NewExecutable:   "new.exe",
			OldDesktopState: json.RawMessage(`{"executable":"old.exe"}`),
			NewDesktopState: json.RawMessage(`{"executable":"new.exe"}`),
		}
		h.onUpdateEntrypoints = func(*boundedstore.UpgradeJournal) error {
			return errors.New("injected desktop shortcut failure")
		}
		if _, err := ExecuteUpgrade(ctx, req); err == nil {
			t.Fatal("expected failed UpdateEntrypoints to block admission")
		}
		jFail, err := boundedstore.ReadUpgradeJournal(dir)
		if err != nil || jFail.Activation.Kind != "desktop_install" || len(jFail.Activation.OldDesktopState) == 0 || jFail.EntryState != boundedstore.EntryStatePending {
			t.Fatalf("R16-2 violated: failed admitting adoption did not durably persist desktop metadata/pending: err=%v j=%+v", err, jFail)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "stores", sourceID, "ownward.sqlite")); statErr != nil {
			t.Fatalf("rollback source deleted despite failed entry update: %v", statErr)
		}

		// Step 3: Retry without entry fault -> updates entrypoints, persists Kind/snapshots + EntryState=updated
		// through live service's upgradeJournalMu, admits to activated!
		h.onUpdateEntrypoints = nil
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil || res.Status != "activated" || h.entryUpdatedCount != 1 {
			t.Fatalf("admitting desktop adoption retry failed: res=%+v updates=%d err=%v", res, h.entryUpdatedCount, err)
		}
		jAct, err := boundedstore.ReadUpgradeJournal(dir)
		if err != nil || jAct.Phase != boundedstore.UpgradePhaseActivated || jAct.Activation.Kind != "desktop_install" || len(jAct.Activation.OldDesktopState) == 0 || len(jAct.Activation.NewDesktopState) == 0 || jAct.EntryState != boundedstore.EntryStateUpdated {
			t.Fatalf("R16-2 violated: activated journal lost desktop adoption metadata: err=%v j=%+v", err, jAct)
		}

		// Step 4: Rollback during observation window -> MUST restore desktop entrypoints!
		rb, rbErr := RollbackUpgrade(ctx, req)
		if rbErr != nil || rb.Status != "rolled_back" || !h.entryRestored {
			t.Fatalf("R16-2 violated: observation rollback did not restore desktop entrypoints: rb=%+v restored=%v err=%v", rb, h.entryRestored, rbErr)
		}
	})
}

func TestStep5RegressionsR18(t *testing.T) {
	t.Run("R17_3_CompatibleHandoverDesktopAdoptionUpdatesEntrypointsBeforeAdmission", func(t *testing.T) {
		ctx := context.Background()
		dir := filepath.Join(t.TempDir(), "library")
		m1, v1 := buildTestManifestVariant(t, "r18-direct-old", "emb_r18_direct_same", 512, "old-ui", "kernel")
		m2, v2 := buildTestManifestVariant(t, "r18-direct-new", "emb_r18_direct_same", 512, "new-ui", "kernel")
		r, err := openVariantRuntime(t, dir, m1, v1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.UserControl().InitializeOwner("r18 owner"); err != nil {
			t.Fatal(err)
		}
		systemID := r.UserControl().SystemID()
		ins, err := r.Streaming().Store.InspectLiveStore(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		h := &mockLiveHarness{t: t, dataDir: dir, runtime: r, admitting: true, compositionID: m1.Identity, serviceIdentity: "r18-old-live", targetManifest: m2, targetVector: v2}
		t.Cleanup(func() {
			_ = h.StopProbingService(context.Background())
			_ = h.StopUnmanaged(context.Background())
		})
		h.onRestartOld = func(string) error {
			old, err := openVariantRuntime(t, dir, m1, v1)
			if err != nil {
				return err
			}
			h.mu.Lock()
			h.runtime = old
			h.compositionID = m1.Identity
			h.admitting = true
			h.mu.Unlock()
			return nil
		}
		if err := h.StopUnmanaged(ctx); err != nil {
			t.Fatal(err)
		}
		svc, pid, err := h.StartProbingService(ctx, "new.exe")
		if err != nil {
			t.Fatal(err)
		}
		oldExe := filepath.Join(t.TempDir(), "old.exe")
		newExe := filepath.Join(t.TempDir(), "new.exe")
		hj := boundedstore.HandoverJournal{
			Schema:                   boundedstore.HandoverJournalSchema,
			SourceComposition:        m1.Identity,
			SourceKernelGeneration:   ins.ControlState.ActiveKernelGeneration,
			SourceHasStoreCompat:     ins.HasStoreCompat,
			SourceStoreCompat:        ins.StoreCompat,
			HasBaselineBusinessSeq:   true,
			BaselineBusinessWriteSeq: ins.Stamp.BusinessWriteSeq,
			TargetComposition:        m2.Identity,
			StoreID:                  ins.StoreID,
			StoreTouched:             true,
			Phase:                    "probing",
			Activation: boundedstore.UpgradeActivation{
				Kind:              "cli",
				WasServiceRunning: true,
				OldExecutable:     oldExe,
				NewExecutable:     newExe,
				ServiceIdentity:   svc,
				ProbePID:          pid,
			},
		}
		if err := boundedstore.WriteHandoverJournal(dir, hj); err != nil {
			t.Fatal(err)
		}
		oldState := json.RawMessage(`{"schema":"ownward.desktop/v1","revision":1,"release":"old","executable":"old.exe","binding":{"system":"` + systemID + `","data":"` + filepath.ToSlash(dir) + `"}}`)
		newState := json.RawMessage(`{"schema":"ownward.desktop/v1","revision":2,"release":"new","executable":"new.exe","binding":{"system":"` + systemID + `","data":"` + filepath.ToSlash(dir) + `"}}`)

		// Attempt 1: UpdateEntrypoints fails -> MUST NOT admit target; must roll back cleanly!
		entryAttempts := 0
		h.onUpdateEntrypoints = func(*boundedstore.UpgradeJournal) error {
			entryAttempts++
			return errors.New("desktop entry update refused")
		}
		req := UpgradeRequest{
			DataDir: dir, ProductSemantics: Collaborative, VectorBundleDir: t.TempDir(),
			Manifest: &m2, Vector: v2, Live: h,
			Activation: boundedstore.UpgradeActivation{
				Kind:             "desktop_install",
				NewExecutable:    newExe,
				DesktopStatePath: filepath.Join(t.TempDir(), "desktop.json"),
				OldDesktopState:  oldState,
				NewDesktopState:  newState,
			},
		}
		if res, upErr := ExecuteUpgrade(ctx, req); upErr == nil || res.Finalized {
			t.Fatalf("R17-3 violated: compatible handover admitted despite UpdateEntrypoints failure: res=%+v err=%v", res, upErr)
		}
		if entryAttempts != 1 || !h.entryRestored {
			t.Fatalf("R17-3 violated: expected UpdateEntrypoints called once and restored on rollback, got attempts=%d restored=%v", entryAttempts, h.entryRestored)
		}

		// Attempt 2: Retry without entry error -> updates entrypoints BEFORE /admit and finalizes cleanly!
		h.onUpdateEntrypoints = nil
		res, err := ExecuteUpgrade(ctx, req)
		if err != nil || !res.Finalized || h.entryUpdatedCount == 0 {
			t.Fatalf("compatible desktop adoption retry failed: res=%+v updates=%d err=%v", res, h.entryUpdatedCount, err)
		}
	})
}

func TestExecuteUpgradeRecoversLargeHotJournalAtProductionBudgetAndRejectsIllegalHotJournal(t *testing.T) {
	ctx := context.Background()
	eq := embedding.VerifiedEquivalences()[0]
	mV1, vecV1 := buildTestManifestVariant(t, "v1-hot-journal", eq.Source, eq.Dimensions, "ui-1", "kern-1")

	// Case A: Valid v1 deployment with 384 * 64 KiB (24 MiB) payload chunks + 27.6 MiB hot -journal (> 20 MiB budget).
	dataDir := filepath.Join(t.TempDir(), "valid-hotjrnl")
	r1, err := openVariantRuntime(t, dataDir, mV1, vecV1)
	if err != nil {
		t.Fatal(err)
	}
	ownerTok, err := r1.UserControl().InitializeOwner("owner")
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
	created, err := r1.Product().Create(ownerCtx, contract.CreateInput{Kind: domain.KindGeneral, Content: "Committed note surviving power loss"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r1.Kernel().Maintain(ownerCtx, false); err != nil {
		t.Fatal(err)
	}
	if err := r1.Close(); err != nil {
		t.Fatal(err)
	}

	ptrID, err := boundedstore.ReadStoragePointerID(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	srcDB := filepath.Join(dataDir, "stores", ptrID, "ownward.sqlite")
	stagingDB := filepath.Join(t.TempDir(), "staging.sqlite")
	srcBytes, err := os.ReadFile(srcDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagingDB, srcBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", filepath.ToSlash(stagingDB))
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec("PRAGMA journal_mode=DELETE; PRAGMA cache_size=4; BEGIN; INSERT INTO payloads(id,operation,state,content_bytes,details_bytes) VALUES('p_big','p_big','published',25165824,0); WITH RECURSIVE a(n) AS (VALUES(0) UNION ALL SELECT n+1 FROM a WHERE n<383) INSERT INTO content_chunks(payload,part,ordinal,bytes) SELECT 'p_big',0,n,zeroblob(65536) FROM a; COMMIT;"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if _, err := raw.Exec("BEGIN IMMEDIATE; UPDATE content_chunks SET bytes=randomblob(length(bytes)) WHERE payload='p_big';"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	dirtyMain, mErr := os.ReadFile(stagingDB)
	hotJrnl, jErr := os.ReadFile(stagingDB + "-journal")
	_, _ = raw.Exec("ROLLBACK")
	_ = raw.Close()
	if mErr != nil || jErr != nil || int64(len(hotJrnl)) <= 20*resourcebudget.MiB {
		t.Fatalf("expected > 20 MiB hot journal, got len=%d mErr=%v jErr=%v", len(hotJrnl), mErr, jErr)
	}
	_ = os.Remove(srcDB + "-wal")
	_ = os.Remove(srcDB + "-shm")
	if err := os.WriteFile(srcDB, dirtyMain, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcDB+"-journal", hotJrnl, 0o600); err != nil {
		t.Fatal(err)
	}

	// Ordinary open MUST report ErrNeedsExclusiveRecovery without mutating srcDB or -journal!
	if rFail, oErr := openVariantRuntime(t, dataDir, mV1, vecV1); oErr == nil {
		_ = rFail.Close()
		t.Fatal("expected ordinary open on hot-journal deployment to return ErrNeedsExclusiveRecovery")
	} else if !errors.Is(oErr, boundedstore.ErrNeedsExclusiveRecovery) {
		t.Fatalf("expected ErrNeedsExclusiveRecovery, got %v", oErr)
	}

	// Formal ExecuteUpgrade recovers natively inside registered isolated copy at 20 MiB production budget!
	upRes, err := ExecuteUpgrade(ctx, UpgradeRequest{
		DataDir:          dataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  t.TempDir(),
		Manifest:         &mV1,
		Vector:           vecV1,
	})
	if err != nil || !upRes.Finalized {
		t.Fatalf("ExecuteUpgrade native hot-journal recovery failed: res=%+v err=%v", upRes, err)
	}
	rRecovered, err := openVariantRuntime(t, dataDir, mV1, vecV1)
	if err != nil {
		t.Fatalf("open after ExecuteUpgrade recovery failed: %v", err)
	}
	readBack, err := rRecovered.Product().Read(ownerCtx, created.Information.ID)
	if err != nil || readBack.Content != "Committed note surviving power loss" {
		_ = rRecovered.Close()
		t.Fatalf("recovered note mismatch: got=%+v err=%v", readBack, err)
	}
	if err := rRecovered.Close(); err != nil {
		t.Fatal(err)
	}

	// Case B: Illegal format=7 deployment with hot -journal -> ExecuteUpgrade rejects after isolated copy rollback,
	// removes candidate + upgrade.json, restores ActiveMarkerFormat, and leaves SourceID main DB + -journal 100% untouched!
	badDataDir := filepath.Join(t.TempDir(), "illegal-hotjrnl")
	rBadSeed, err := openVariantRuntime(t, badDataDir, mV1, vecV1)
	if err != nil {
		t.Fatal(err)
	}
	if err := rBadSeed.Close(); err != nil {
		t.Fatal(err)
	}
	badID, err := boundedstore.ReadStoragePointerID(badDataDir)
	if err != nil {
		t.Fatal(err)
	}
	badSrcDB := filepath.Join(badDataDir, "stores", badID, "ownward.sqlite")
	badStage := filepath.Join(t.TempDir(), "bad-stage.sqlite")
	badSeedBytes, err := os.ReadFile(badSrcDB)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badStage, badSeedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	rawBad, err := sql.Open("sqlite", filepath.ToSlash(badStage))
	if err != nil {
		t.Fatal(err)
	}
	rawBad.SetMaxOpenConns(1)
	if _, err := rawBad.Exec("PRAGMA journal_mode=DELETE; UPDATE store_meta SET value=7 WHERE key='format';"); err != nil {
		_ = rawBad.Close()
		t.Fatal(err)
	}
	if _, err := rawBad.Exec("PRAGMA cache_size=1; BEGIN EXCLUSIVE; UPDATE store_meta SET value=1 WHERE key='format'; CREATE TABLE spill_bad(id INT PRIMARY KEY, pad BLOB); INSERT INTO spill_bad VALUES(1, zeroblob(32768)), (2, zeroblob(32768));"); err != nil {
		_ = rawBad.Close()
		t.Fatal(err)
	}
	badMainBefore, _ := os.ReadFile(badStage)
	badJrnlBefore, _ := os.ReadFile(badStage + "-journal")
	_, _ = rawBad.Exec("ROLLBACK")
	_ = rawBad.Close()
	_ = os.Remove(badSrcDB + "-wal")
	_ = os.Remove(badSrcDB + "-shm")
	if err := os.WriteFile(badSrcDB, badMainBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badSrcDB+"-journal", badJrnlBefore, 0o600); err != nil {
		t.Fatal(err)
	}

	_, badUpErr := ExecuteUpgrade(ctx, UpgradeRequest{
		DataDir:          badDataDir,
		ProductSemantics: Collaborative,
		VectorBundleDir:  t.TempDir(),
		Manifest:         &mV1,
		Vector:           vecV1,
	})
	if badUpErr == nil || !strings.Contains(badUpErr.Error(), "不支持的数据库格式") {
		t.Fatalf("expected unsupported format rejection on illegal hot-journal ExecuteUpgrade, got %v", badUpErr)
	}
	badMainAfter, _ := os.ReadFile(badSrcDB)
	badJrnlAfter, _ := os.ReadFile(badSrcDB + "-journal")
	if string(badMainBefore) != string(badMainAfter) || string(badJrnlBefore) != string(badJrnlAfter) {
		t.Fatalf("illegal hot-journal ExecuteUpgrade mutated source main DB or -journal!")
	}
	if _, jStatErr := boundedstore.ReadUpgradeJournal(badDataDir); !errors.Is(jStatErr, os.ErrNotExist) {
		t.Fatalf("expected upgrade.json cleaned up after illegal source rejection, got %v", jStatErr)
	}
	storeEntries, _ := os.ReadDir(filepath.Join(badDataDir, "stores"))
	if len(storeEntries) != 1 || storeEntries[0].Name() != badID {
		t.Fatalf("expected only original SourceID directory remaining in stores/, got %v", storeEntries)
	}

	// Case C: Valid v1 SQLite belonging to ANOTHER deployment (storage_migration.id != SourceID) + hot -journal ->
	// ExecuteUpgrade MUST reject before SanitizeUpgradeTarget/Publishing, keep storage.json + SourceID + -journal
	// untouched, and remove candidate + upgrade.json!
	otherSrcDir := filepath.Join(t.TempDir(), "other-source")
	rOther, err := openVariantRuntime(t, otherSrcDir, mV1, vecV1)
	if err != nil {
		t.Fatal(err)
	}
	if err := rOther.Close(); err != nil {
		t.Fatal(err)
	}
	otherID, err := boundedstore.ReadStoragePointerID(otherSrcDir)
	if err != nil {
		t.Fatal(err)
	}
	otherDBBytes, err := os.ReadFile(filepath.Join(otherSrcDir, "stores", otherID, "ownward.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	wrongOwnerRoot := filepath.Join(t.TempDir(), "wrong-owner-hotjrnl")
	rWrongSeed, err := openVariantRuntime(t, wrongOwnerRoot, mV1, vecV1)
	if err != nil {
		t.Fatal(err)
	}
	if err := rWrongSeed.Close(); err != nil {
		t.Fatal(err)
	}
	wrongPtrID, err := boundedstore.ReadStoragePointerID(wrongOwnerRoot)
	if err != nil {
		t.Fatal(err)
	}
	wrongStage := filepath.Join(t.TempDir(), "wrong-owner-stage.sqlite")
	if err := os.WriteFile(wrongStage, otherDBBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	rawWrong, err := sql.Open("sqlite", filepath.ToSlash(wrongStage))
	if err != nil {
		t.Fatal(err)
	}
	rawWrong.SetMaxOpenConns(1)
	if _, err := rawWrong.Exec("PRAGMA journal_mode=DELETE; PRAGMA cache_size=1; BEGIN IMMEDIATE; UPDATE store_meta SET value=value+1 WHERE key='run_epoch'; CREATE TABLE spill_wrong(id INT PRIMARY KEY, pad BLOB); INSERT INTO spill_wrong VALUES(1, zeroblob(65536)), (2, zeroblob(65536));"); err != nil {
		_ = rawWrong.Close()
		t.Fatal(err)
	}
	wrongMainBefore, _ := os.ReadFile(wrongStage)
	wrongJrnlBefore, _ := os.ReadFile(wrongStage + "-journal")
	_, _ = rawWrong.Exec("ROLLBACK")
	_ = rawWrong.Close()

	wrongSrcDB := filepath.Join(wrongOwnerRoot, "stores", wrongPtrID, "ownward.sqlite")
	_ = os.Remove(wrongSrcDB + "-wal")
	_ = os.Remove(wrongSrcDB + "-shm")
	if err := os.WriteFile(wrongSrcDB, wrongMainBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrongSrcDB+"-journal", wrongJrnlBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, wErr := ExecuteUpgrade(ctx, UpgradeRequest{
		DataDir:          wrongOwnerRoot,
		ProductSemantics: Collaborative,
		VectorBundleDir:  t.TempDir(),
		Manifest:         &mV1,
		Vector:           vecV1,
	}); wErr == nil || !errors.Is(wErr, ErrIncompatibleStore) {
		t.Fatalf("expected ErrIncompatibleStore on wrong-owner hot-journal store, got %v", wErr)
	}
	afterWrongPtr, _ := boundedstore.ReadStoragePointerID(wrongOwnerRoot)
	if afterWrongPtr != wrongPtrID {
		t.Fatalf("wrong-owner hot-journal ExecuteUpgrade switched storage.json: %s -> %s", wrongPtrID, afterWrongPtr)
	}
	wrongMainAfter, _ := os.ReadFile(wrongSrcDB)
	wrongJrnlAfter, _ := os.ReadFile(wrongSrcDB + "-journal")
	if string(wrongMainBefore) != string(wrongMainAfter) || string(wrongJrnlBefore) != string(wrongJrnlAfter) {
		t.Fatalf("wrong-owner hot-journal ExecuteUpgrade mutated source main DB or -journal!")
	}
	if _, jErr := boundedstore.ReadUpgradeJournal(wrongOwnerRoot); !errors.Is(jErr, os.ErrNotExist) {
		t.Fatalf("expected upgrade.json removed after wrong-owner rejection, got %v", jErr)
	}

	// Case D: Valid physical structure + unsupported store_compat.storage_format + hot -journal ->
	// ExecuteUpgrade MUST reject before SanitizeUpgradeTarget/Publishing, keep storage.json + SourceID + -journal
	// untouched, and remove candidate + upgrade.json!
	unkContractRoot := filepath.Join(t.TempDir(), "unknown-contract-hotjrnl")
	rUnkSeed, err := openVariantRuntime(t, unkContractRoot, mV1, vecV1)
	if err != nil {
		t.Fatal(err)
	}
	if err := rUnkSeed.Close(); err != nil {
		t.Fatal(err)
	}
	unkPtrID, err := boundedstore.ReadStoragePointerID(unkContractRoot)
	if err != nil {
		t.Fatal(err)
	}
	unkSrcDB := filepath.Join(unkContractRoot, "stores", unkPtrID, "ownward.sqlite")
	unkStage := filepath.Join(t.TempDir(), "unk-stage.sqlite")
	unkSeedBytes, _ := os.ReadFile(unkSrcDB)
	if err := os.WriteFile(unkStage, unkSeedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	rawUnk, err := sql.Open("sqlite", filepath.ToSlash(unkStage))
	if err != nil {
		t.Fatal(err)
	}
	rawUnk.SetMaxOpenConns(1)
	if _, err := rawUnk.Exec("PRAGMA journal_mode=DELETE; UPDATE store_compat SET value='synthetic-unsupported-storage-contract' WHERE key='storage_format';"); err != nil {
		_ = rawUnk.Close()
		t.Fatal(err)
	}
	if _, err := rawUnk.Exec("PRAGMA cache_size=1; BEGIN IMMEDIATE; UPDATE store_meta SET value=value+1 WHERE key='run_epoch'; CREATE TABLE spill_unk(id INT PRIMARY KEY, pad BLOB); INSERT INTO spill_unk VALUES(1, zeroblob(65536)), (2, zeroblob(65536));"); err != nil {
		_ = rawUnk.Close()
		t.Fatal(err)
	}
	unkMainBefore, _ := os.ReadFile(unkStage)
	unkJrnlBefore, _ := os.ReadFile(unkStage + "-journal")
	_, _ = rawUnk.Exec("ROLLBACK")
	_ = rawUnk.Close()

	_ = os.Remove(unkSrcDB + "-wal")
	_ = os.Remove(unkSrcDB + "-shm")
	if err := os.WriteFile(unkSrcDB, unkMainBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unkSrcDB+"-journal", unkJrnlBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, uErr := ExecuteUpgrade(ctx, UpgradeRequest{
		DataDir:          unkContractRoot,
		ProductSemantics: Collaborative,
		VectorBundleDir:  t.TempDir(),
		Manifest:         &mV1,
		Vector:           vecV1,
	}); uErr == nil || !errors.Is(uErr, ErrIncompatibleStore) {
		t.Fatalf("expected ErrIncompatibleStore on unknown-contract hot-journal store, got %v", uErr)
	}
	afterUnkPtr, _ := boundedstore.ReadStoragePointerID(unkContractRoot)
	if afterUnkPtr != unkPtrID {
		t.Fatalf("unknown-contract hot-journal ExecuteUpgrade switched storage.json: %s -> %s", unkPtrID, afterUnkPtr)
	}
	unkMainAfter, _ := os.ReadFile(unkSrcDB)
	unkJrnlAfter, _ := os.ReadFile(unkSrcDB + "-journal")
	if string(unkMainBefore) != string(unkMainAfter) || string(unkJrnlBefore) != string(unkJrnlAfter) {
		t.Fatalf("unknown-contract hot-journal ExecuteUpgrade mutated source main DB or -journal!")
	}
	if _, jErr := boundedstore.ReadUpgradeJournal(unkContractRoot); !errors.Is(jErr, os.ErrNotExist) {
		t.Fatalf("expected upgrade.json removed after unknown-contract rejection, got %v", jErr)
	}
}
