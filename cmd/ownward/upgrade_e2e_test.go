package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/localowner"
	"github.com/HJSunDev/ownward/internal/adapter/ownerwindow"
	"github.com/HJSunDev/ownward/internal/adapter/remote"
	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/composition"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/desktop"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

func openTestRuntimeForCmd(t *testing.T, dataDir string) (*assembly.Runtime, string) {
	t.Helper()
	bundle := filepath.Join("..", "..", "bin", "embedding")
	absBundle, err := filepath.Abs(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(absBundle, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}
	r, err := assembly.Open(assembly.Request{
		DataDir:          dataDir,
		ProductSemantics: assembly.Collaborative,
		VectorBundleDir:  absBundle,
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := r.UserControl().InitializeOwner("owner")
	if err != nil {
		_ = r.Close()
		t.Fatal(err)
	}
	return r, tok
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func TestHTTPProbeGateRejectsAllRoutesUntilAdmit(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "probe-gate-data")
	r, _ := openTestRuntimeForCmd(t, dataDir)
	defer r.Close()

	runtimeDir := filepath.Join(dataDir, "runtime")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	probingDesc := filepath.Join(runtimeDir, "mcp-service.probing.json")
	finalDesc := filepath.Join(runtimeDir, "mcp-service.json")
	tok := "probe-gate-bearer-token-0123456789"
	svcID := "svc-probe-test-id"
	compID := r.Composition().Composition

	t.Setenv(sharedMCPDescriptorEnvironment, probingDesc)
	t.Setenv(sharedMCPFinalDescriptorEnvironment, finalDesc)
	t.Setenv(sharedMCPTokenEnvironment, tok)
	t.Setenv(sharedMCPIdentityEnvironment, svcID)
	t.Setenv(sharedMCPCompositionEnvironment, compID)

	admitting := &atomic.Bool{}
	admitting.Store(false)
	secured := &controlHTTPServer{
		server:          productServer(r),
		control:         r.UserControl(),
		product:         r.Management(),
		kernel:          r.UnderlyingKernel(),
		runtime:         r,
		generation:      r.OperationGeneration,
		dataDir:         dataDir,
		admitting:       admitting,
		serviceIdentity: svcID,
	}
	var err error
	secured.window, err = newOwnerWindow(r, dataDir)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runHTTPMCP(ctx, secured, "127.0.0.1:0", tok, pw)
	}()

	var ep struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(pr).Decode(&ep); err != nil {
		t.Fatal(err)
	}

	// While probing: final mcp-service.json & owner-window.json MUST NOT exist!
	if _, err := os.Stat(finalDesc); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mcp-service.json leaked before /admit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "owner-window.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owner-window.json leaked before /admit: %v", err)
	}
	d, err := readSharedMCPDescriptor(probingDesc)
	if err != nil {
		t.Fatalf("probing descriptor missing: %v", err)
	}

	// 1. Allowed probe routes return 200 with admitting=false.
	st, err := probeSharedMCPStatus(ctx, d)
	if err != nil || st.Admitting || st.UpgradeProtocol != "v1" || st.ServiceIdentity != svcID {
		t.Fatalf("unexpected probing status: %+v err=%v", st, err)
	}
	var ins boundedstore.DeploymentInspection
	if err := localDescriptorJSONCall(ctx, d, http.MethodGet, controlPrefix+"inspect", nil, nil, &ins); err != nil || !ins.StructureValid {
		t.Fatalf("inspect during probing failed: %+v err=%v", ins, err)
	}

	// 2. ALL business / MCP / owner-window routes MUST return 503 Service Unavailable!
	check503 := func(method, path string, withBearer bool) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, ep.Endpoint+path, strings.NewReader(`{}`))
		if withBearer {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 on %s %s while probing, got %d", method, path, resp.StatusCode)
		}
	}
	check503(http.MethodPost, "/capabilities", true)
	check503(http.MethodPost, controlPrefix+"draft-work", true)
	check503(http.MethodPost, controlPrefix+"enroll", true)
	check503(http.MethodGet, ownerwindow.Prefix, false)

	// 3. Call /__ownward/control/admit -> flips admitting=true, publishes mcp-service.json, removes probing.json!
	var admitRes boundedstore.AdmitResult
	if err := localDescriptorJSONCall(ctx, d, http.MethodPost, controlPrefix+"admit", nil, map[string]string{
		"op_id":            "",
		"target_store_id":  r.Streaming().Store.StoreID(),
		"service_identity": svcID,
	}, &admitRes); err != nil || !admitRes.Admitted {
		t.Fatalf("/admit failed: res=%+v err=%v", admitRes, err)
	}
	if _, err := os.Stat(finalDesc); err != nil {
		t.Fatalf("mcp-service.json was not published after /admit: %v", err)
	}
	if _, err := os.Stat(probingDesc); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probing descriptor was not removed after /admit: %v", err)
	}
	stAfter, err := probeSharedMCPStatus(ctx, d)
	if err != nil || !stAfter.Admitting {
		t.Fatalf("expected admitting=true after /admit, got %+v err=%v", stAfter, err)
	}
	// Browser owner-window no longer returns 503!
	resp, err := http.Get(ep.Endpoint + ownerwindow.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusServiceUnavailable {
		t.Fatal("owner-window still returned 503 after /admit")
	}

	cancel()
	<-done
}

func TestManagedServiceFixedPortProbeGateAndClientReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}
	dc, err := assembly.CurrentDataContract(assembly.Collaborative)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundleDir)
	if err != nil {
		t.Fatal(err)
	}

	svcRoot := filepath.Join(t.TempDir(), "managed-svc")
	dataDir := filepath.Join(svcRoot, "data")
	addr := freeLoopbackAddr(t)
	endpoint := "https://" + addr

	rInit, ownerTok := openTestRuntimeForCmd(t, dataDir)
	sysID := rInit.UserControl().SystemID()
	_ = rInit.Close()

	id, err := remote.NewIdentity(endpoint, verified.Composition)
	if err != nil {
		t.Fatal(err)
	}
	id.Location.SystemID = sysID
	id.Location.Compatibility = dc.CompatibilityDigest()
	inst := installation{
		Root:     svcRoot,
		DataDir:  dataDir,
		Listen:   addr,
		Name:     "OwnwardTestManaged",
		Location: id.Location,
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "runtime"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := inst.vault().Save(sysID, "owner", ownerTok); err != nil {
		t.Fatal(err)
	}
	if err := inst.vault().Save(ownerRecoveryScope(dataDir), "owner-recovery", connectionID()); err != nil {
		t.Fatal(err)
	}
	if err := inst.save(); err != nil {
		t.Fatal(err)
	}

	// Arm fixed-port probing gate flag BEFORE starting serveInstallationReady!
	flagPath := filepath.Join(dataDir, "runtime", serviceProbingFlagFile)
	if err := os.WriteFile(flagPath, []byte("probing\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Override executable's sibling embedding lookup by running with a temporary runtime opener?
	// Note: serveInstallationReady calls currentVectorBundleDirectory(), which looks beside os.Executable().
	// For in-process go test binaries, use serviceHost directly with h.open wired to absBundle!
	cert, err := id.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, srvCancel := context.WithCancel(ctx)
	defer srvCancel()
	gate := &atomic.Bool{}
	gate.Store(false)
	h := &serviceHost{
		settings:      inst,
		identity:      id,
		life:          srvCtx,
		quit:          srvCancel,
		jobs:          map[string]*migrationJob{},
		admittingGate: gate,
	}
	h.open = func() (*assembly.Runtime, error) {
		return assembly.Open(assembly.Request{DataDir: dataDir, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundleDir})
	}
	// Temporarily skip startManagedLocal if test binary lacks sibling embedding; wire local admit directly on gate + verify fixed HTTPS port!
	h.settings.Name = ""
	if err := h.activateRuntime(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if h.runtime != nil {
			_ = h.runtime.Close()
		}
	}()

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequestClientCert,
	}
	go func() { _ = httpSrv.Serve(tls.NewListener(ln, tlsCfg)) }()
	defer httpSrv.Close()

	client, err := remote.Client(inst.Location, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. While admittingGate == false, ALL external HTTPS routes on the fixed port MUST return 503!
	for _, route := range []string{"/remote/identity", "/capabilities", "/remote/enrollment/list", "/remote/migration/status"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+route, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("HTTPS request to %s failed: %v", route, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("fixed-port HTTPS route %s leaked status %d while probing (expected 503)", route, resp.StatusCode)
		}
	}

	// 2. Flip admittingGate = true (simulating /__ownward/control/admit) -> ZERO restart, same fixed port immediately serves 200!
	gate.Store(true)
	var idResp struct {
		Location      contract.Location `json:"location"`
		Compatibility string            `json:"compatibility"`
	}
	if err := remoteCall(ctx, client, inst.Location, "/remote/identity", "", nil, &idResp); err != nil {
		t.Fatalf("/remote/identity failed after admit: %v", err)
	}
	if idResp.Location.ServiceID != inst.Location.ServiceID || idResp.Location.SystemID != sysID || idResp.Compatibility != dc.CompatibilityDigest() {
		t.Fatalf("unexpected /remote/identity after admit: %+v", idResp)
	}

	// 3. New remote client auto-reconnects when server's Composition changed but Compatibility matches!
	oldClientLoc := inst.Location
	oldClientLoc.Composition = "previous-compatible-composition-digest"
	clientVault := localowner.Vault{Root: t.TempDir()}
	hc, err := newRemoteHost(ctx, connectionMaterial{Location: oldClientLoc, EnrollmentID: "enr-compat-1"}, clientVault)
	if err != nil || hc == nil {
		t.Fatalf("new remote client failed auto-reconnect on matching Compatibility digest: %v", err)
	}

	// 4. Remote client REJECTS when BOTH Composition AND Compatibility mismatch!
	incompatLoc := inst.Location
	incompatLoc.Composition = "other-incompat-composition"
	incompatLoc.Compatibility = "compat:00000000000000000000000000000000"
	if _, err := newRemoteHost(ctx, connectionMaterial{Location: incompatLoc, EnrollmentID: "enr-incompat-1"}, clientVault); err == nil {
		t.Fatal("remote client accepted mismatched Composition AND mismatched Compatibility!")
	}
}

func TestRemoteHandoffCrossCompositionCompatibleAndIncompatible(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}
	dc, err := assembly.CurrentDataContract(assembly.Collaborative)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundleDir)
	if err != nil {
		t.Fatal(err)
	}

	// Setup Source managed host with composition = verified.Composition.
	srcRoot := filepath.Join(t.TempDir(), "src-svc")
	srcData := filepath.Join(srcRoot, "data")
	srcAddr := freeLoopbackAddr(t)
	srcRT, ownerTok := openTestRuntimeForCmd(t, srcData)
	sysID := srcRT.UserControl().SystemID()
	ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
	if _, err := srcRT.Product().Create(ownerCtx, contract.CreateInput{Kind: domain.KindGeneral, Content: "cross-composition remote handoff payload"}); err != nil {
		_ = srcRT.Close()
		t.Fatal(err)
	}
	_ = srcRT.Close()

	srcID, err := remote.NewIdentity("https://"+srcAddr, verified.Composition)
	if err != nil {
		t.Fatal(err)
	}
	srcID.Location.SystemID = sysID
	srcID.Location.Compatibility = dc.CompatibilityDigest()
	srcInst := installation{Root: srcRoot, DataDir: srcData, Listen: srcAddr, Location: srcID.Location}
	srcCert, err := srcID.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	srcHost := &serviceHost{
		settings: srcInst,
		identity: srcID,
		life:     ctx,
		quit:     cancel,
		jobs:     map[string]*migrationJob{},
	}
	srcHost.open = func() (*assembly.Runtime, error) {
		return assembly.Open(assembly.Request{DataDir: srcData, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundleDir})
	}
	if err := srcHost.activateRuntime(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if srcHost.runtime != nil {
			_ = srcHost.runtime.Close()
		}
	}()
	srcLn, err := net.Listen("tcp", srcAddr)
	if err != nil {
		t.Fatal(err)
	}
	srcSrv := &http.Server{Handler: srcHost, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = srcSrv.Serve(tls.NewListener(srcLn, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{srcCert}, ClientAuth: tls.RequestClientCert}))
	}()
	defer srcSrv.Close()

	// Case A: Incompatible VectorSpace receiver -> MUST fail cleanly at /remote/migration/prepare BEFORE freezing or retiring source!
	badRoot := filepath.Join(t.TempDir(), "bad-target")
	if err := os.MkdirAll(badRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	badAddr := freeLoopbackAddr(t)
	badDC := dc
	badDC.VectorSpace = "emb_incompatible_remote_space_999999"
	badID, err := remote.NewIdentity("https://"+badAddr, "other-incompat-composition")
	if err != nil {
		t.Fatal(err)
	}
	badID.Location.SystemID = sysID
	badID.Location.Compatibility = badDC.CompatibilityDigest()
	badInst := installation{Root: badRoot, DataDir: filepath.Join(badRoot, "data"), Listen: badAddr, Location: badID.Location, Source: &srcInst.Location}
	badCert, err := badID.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	badHost := &serviceHost{
		settings:           badInst,
		identity:           badID,
		life:               ctx,
		quit:               cancel,
		jobs:               map[string]*migrationJob{},
		targetDataContract: &badDC,
	}
	badLn, err := net.Listen("tcp", badAddr)
	if err != nil {
		t.Fatal(err)
	}
	badSrv := &http.Server{Handler: badHost, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = badSrv.Serve(tls.NewListener(badLn, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{badCert}, ClientAuth: tls.RequestClientCert}))
	}()
	defer badSrv.Close()

	srcClient, err := remote.Client(srcInst.Location, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := remoteCall(ctx, srcClient, srcInst.Location, "/remote/migration/prepare", ownerTok, map[string]any{
		"id":     "handoff-incompat-0001",
		"target": badInst.Location,
	}, nil); err == nil {
		t.Fatal("incompatible vector space remote handoff was accepted at prepare!")
	}
	// Verify source was NEVER frozen or retired!
	stAfterReject := srcHost.runtime.UserControl().State()
	if stAfterReject.Access != nil && stAfterReject.Access.Handoff != nil && (stAfterReject.Access.Handoff.Phase == "frozen" || stAfterReject.Access.Handoff.Phase == "retired") {
		t.Fatalf("source froze or retired after incompatible prepare rejection: %+v", stAfterReject.Access.Handoff)
	}

	// Case B: Different Composition but compatible DataContract -> prepare MUST SUCCEED cleanly!
	goodRoot := filepath.Join(t.TempDir(), "good-target")
	if err := os.MkdirAll(goodRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	goodAddr := freeLoopbackAddr(t)
	goodID, err := remote.NewIdentity("https://"+goodAddr, "other-compatible-composition")
	if err != nil {
		t.Fatal(err)
	}
	goodID.Location.SystemID = sysID
	goodID.Location.Compatibility = dc.CompatibilityDigest()
	goodInst := installation{Root: goodRoot, DataDir: filepath.Join(goodRoot, "data"), Listen: goodAddr, Location: goodID.Location, Source: &srcInst.Location}
	goodCert, err := goodID.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	goodHost := &serviceHost{
		settings:           goodInst,
		identity:           goodID,
		life:               ctx,
		quit:               cancel,
		jobs:               map[string]*migrationJob{},
		targetDataContract: &dc,
	}
	goodLn, err := net.Listen("tcp", goodAddr)
	if err != nil {
		t.Fatal(err)
	}
	goodSrv := &http.Server{Handler: goodHost, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = goodSrv.Serve(tls.NewListener(goodLn, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{goodCert}, ClientAuth: tls.RequestClientCert}))
	}()
	defer goodSrv.Close()

	var prepared contract.Handoff
	if err := remoteCall(ctx, srcClient, srcInst.Location, "/remote/migration/prepare", ownerTok, map[string]any{
		"id":     "handoff-compat-0002",
		"target": goodInst.Location,
	}, &prepared); err != nil {
		t.Fatalf("compatible cross-composition remote handoff prepare failed: %v", err)
	}
	if prepared.ID != "handoff-compat-0002" || prepared.Target.ServiceID != goodInst.Location.ServiceID {
		t.Fatalf("unexpected prepared handoff: %+v", prepared)
	}
}

func TestEmpiricalUpgradeAndRebuildMeasurements(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "empirical-corpus")
	budget, err := resourcebudget.New(64*resourcebudget.MiB, 8*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	dc1 := boundedstore.CurrentDataContract("emp-cap", "emb_emp_v1", 512)
	s, err := boundedstore.OpenDeployment(ctx, dataDir, boundedstore.DeploymentOptions{
		Options: boundedstore.Options{Budget: budget},
		Initialize: func(ctx context.Context, st *boundedstore.Store, _ string) error {
			_, e := st.OpenControlAuthority(ctx, contract.ControlState{
				Schema:                 contract.ControlStateSchema,
				Revision:               1,
				ActiveComposition:      "emp-v1",
				ActiveKernelGeneration: "emp-k1",
			}, boundedstore.ControlOpenPolicy{AcceptCompatible: true, DataContract: &dc1})
			return e
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.InitializeGeneration(ctx, "emb_emp_v1"); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	// Seed 40 documents including long documents (~24 KiB each).
	longChunk := strings.Repeat("Ownward architecture empirical verification paragraph with unique tokens. ", 300)
	now := time.Now().UTC()
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("emp-%03d", i)
		text := fmt.Sprintf("Document %03d short summary.", i)
		if i%5 == 0 {
			text = fmt.Sprintf("Long Document %03d:\n%s", i, longChunk)
		}
		op := contract.OperationIdentity{ID: "op-" + id, System: "emp", Principal: "p", Generation: 1, Kind: "ownward_create", Digest: id}
		key, err := boundedstore.OperationKey(op)
		if err != nil {
			t.Fatal(err)
		}
		p, err := s.Stage(ctx, key, boundedstore.StringSource(text), nil)
		if err != nil {
			t.Fatal(err)
		}
		w := boundedstore.AssetWrite{Meta: contract.AssetMeta{ID: id, Revision: 1, CreatedAt: now, UpdatedAt: now, Kind: domain.KindGeneral}, Payload: p}
		if err := s.Publish(ctx, contract.MutationReceipt{Operation: op, Results: []contract.MutationOutcome{{Asset: contract.AssetVersion{ID: id, Revision: 1}}}}, []boundedstore.AssetWrite{w}); err != nil {
			t.Fatal(err)
		}
	}
	storeID := s.StoreID()
	srcDB := filepath.Join(dataDir, "stores", storeID, "ownward.sqlite")
	var beforeBytes int64
	if info, err := os.Stat(srcDB); err == nil {
		beforeBytes = info.Size()
	}

	// Measure barrier preemption latency under controlWork!
	bCtx, release, err := s.BeginRebuildBarrier(ctx, "cand-emp")
	if err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	preemptStart := time.Now()
	if err := s.StageForget(ctx, "emp-forget-preempt", []boundedstore.ForgetTarget{{ID: "emp-001", Revision: 1}}); err != nil {
		release()
		_ = s.Close()
		t.Fatal(err)
	}
	preemptLatency := time.Since(preemptStart)
	if bCtx.Err() == nil {
		release()
		_ = s.Close()
		t.Fatal("controlWork did not preempt rebuild barrier context")
	}
	release()
	_ = s.Close()

	// Measure quiescent copy + sanitize pause duration and peak RSS/disk.
	var memBefore, memAfter runtime.MemStats
	runtime.ReadMemStats(&memBefore)
	copyStart := time.Now()
	dstDir := filepath.Join(dataDir, "stores", "cccccccccccccccccccccccccccccccccccccccccccccccc")
	if _, err := boundedstore.CopyQuiescentStore(ctx, filepath.Join(dataDir, "stores", storeID), dstDir, budget, false); err != nil {
		t.Fatal(err)
	}
	copyElapsed := time.Since(copyStart)
	var dstBytes int64
	if info, err := os.Stat(filepath.Join(dstDir, "ownward.sqlite")); err == nil {
		dstBytes = info.Size()
	}
	runtime.ReadMemStats(&memAfter)
	_ = os.RemoveAll(dstDir)
	_ = embedding.ManifestSchema

	t.Logf("EMPIRICAL: corpus_docs=40 src_db_bytes=%d copy_db_bytes=%d quiescent_copy_pause=%s control_barrier_preempt_latency=%s heap_alloc_mb=%.2f",
		beforeBytes, dstBytes, copyElapsed, preemptLatency, float64(memAfter.HeapAlloc)/(1024*1024))
}

func TestManagedServiceUpgradeInspectsBeforeStopAndRollsBackToOldExe(t *testing.T) {
	// R8-8a: parseServiceExecutable handles Windows quoted paths with spaces, unquoted paths, and empty input.
	cases := []struct {
		in   string
		want string
	}{
		{`"C:\Program Files\Ownward v1\ownward.exe" service-run --data-dir "C:\ProgramData\Ownward"`, `C:\Program Files\Ownward v1\ownward.exe`},
		{`C:\Ownward\v1\ownward.exe service-run --data-dir C:\Ownward\svc`, `C:\Ownward\v1\ownward.exe`},
		{`   "D:\Apps\My Ownward\bin\ownward.exe"   service-run --data-dir D:\Data`, `D:\Apps\My Ownward\bin\ownward.exe`},
		{`   `, ``},
		{`"unterminated.exe`, ``},
	}
	for _, tc := range cases {
		if got := parseServiceExecutable(tc.in); got != tc.want {
			t.Fatalf("parseServiceExecutable(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	ctx := context.Background()
	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}
	dc, err := assembly.CurrentDataContract(assembly.Collaborative)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundleDir)
	if err != nil {
		t.Fatal(err)
	}

	seedManaged := func(t *testing.T) (installation, remote.Identity) {
		t.Helper()
		svcRoot := filepath.Join(t.TempDir(), "managed-r8-8")
		dataDir := filepath.Join(svcRoot, "data")
		rInit, _ := openTestRuntimeForCmd(t, dataDir)
		sysID := rInit.UserControl().SystemID()
		_ = rInit.Close()

		id, err := remote.NewIdentity("https://127.0.0.1:4443", "old-comp-digest-v1")
		if err != nil {
			t.Fatal(err)
		}
		id.Location.SystemID = sysID
		id.Location.Compatibility = dc.CompatibilityDigest()
		inst := installation{
			Root:     svcRoot,
			DataDir:  dataDir,
			Listen:   "127.0.0.1:4443",
			Name:     "OwnwardR88Test",
			Location: id.Location,
		}
		idData, err := json.Marshal(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := inst.vault().Save("installation", "identity", string(idData)); err != nil {
			t.Fatal(err)
		}
		if err := inst.save(); err != nil {
			t.Fatal(err)
		}
		return inst, id
	}

	// R8-8b: Inspect runs BEFORE stop; rollback on probe start failure NEVER calls hooks.install (newExe)
	// and restores EXACT oldExe + oldCfg when WasRunning=true!
	t.Run("InspectBeforeStopAndRollbackToExactOldExeWhenRunning", func(t *testing.T) {
		inst, id := seedManaged(t)
		oldExe := `C:\Program Files\Ownward Old\ownward.exe`
		newExe := `C:\Program Files\Ownward New\ownward.exe`

		var events []string
		var configureExes []string
		var upgradeExes []string
		installCalls := 0
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				events = append(events, "inspect")
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: oldExe}, nil
			},
			stop: func(s installation) error {
				events = append(events, "stop")
				return nil
			},
			configure: func(s installation, exe string) error {
				events = append(events, "configure:"+exe)
				configureExes = append(configureExes, exe)
				return nil
			},
			upgrade: func(s installation, exe string) error {
				events = append(events, "upgrade:"+exe)
				upgradeExes = append(upgradeExes, exe)
				if exe == newExe {
					return errors.New("injected new service probe start failure")
				}
				return nil
			},
			install: func(s installation) error {
				installCalls++
				return errors.New("hooks.install must NEVER be called during rollback")
			},
		}

		_, _, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundleDir, newExe, false, hooks, io.Discard)
		if err == nil {
			t.Fatal("expected injected new service start failure")
		}
		if len(events) < 2 || events[0] != "inspect" || events[1] != "stop" {
			t.Fatalf("R8-8 expected inspect strictly before stop, got event sequence: %v", events)
		}
		if installCalls != 0 {
			t.Fatalf("R8-8 hooks.install was called %d times on rollback (would overwrite SCM with newExe!)", installCalls)
		}
		if len(configureExes) != 1 || configureExes[0] != oldExe {
			t.Fatalf("R8-8 expected configure rollback to exact oldExe %q, got %v", oldExe, configureExes)
		}
		if len(upgradeExes) != 2 || upgradeExes[0] != newExe || upgradeExes[1] != oldExe {
			t.Fatalf("R8-8 expected upgrade calls [newExe, oldExe], got %v", upgradeExes)
		}
		reloaded, _, err := loadInstallation(inst.Root)
		if err != nil {
			t.Fatal(err)
		}
		if reloaded.Location.Composition != "old-comp-digest-v1" {
			t.Fatalf("R8-8 installation settings not restored to original composition: got %q", reloaded.Location.Composition)
		}
	})

	// R8-8c: When WasRunning=false, rollback restores oldCfg & SCM oldExe via configure WITHOUT starting service!
	t.Run("RollbackPreservesStoppedStateWhenNotRunning", func(t *testing.T) {
		inst, id := seedManaged(t)
		oldExe := `C:\Ownward\old-stopped\ownward.exe`
		newExe := `C:\Ownward\new-candidate\ownward.exe`

		var configureExes []string
		var upgradeExes []string
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: false, Executable: oldExe}, nil
			},
			stop: func(s installation) error { return nil },
			configure: func(s installation, exe string) error {
				configureExes = append(configureExes, exe)
				return nil
			},
			upgrade: func(s installation, exe string) error {
				upgradeExes = append(upgradeExes, exe)
				return errors.New("injected new service start failure")
			},
			install: func(s installation) error {
				return errors.New("must not be called")
			},
		}
		if _, _, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundleDir, newExe, false, hooks, io.Discard); err == nil {
			t.Fatal("expected failure")
		}
		if len(configureExes) != 1 || configureExes[0] != oldExe {
			t.Fatalf("expected configure called with oldExe %q, got %v", oldExe, configureExes)
		}
		if len(upgradeExes) != 1 || upgradeExes[0] != newExe {
			t.Fatalf("expected stopped service NOT started on rollback, got upgrade calls: %v", upgradeExes)
		}
	})

	// R8-8d: Incompatible future store fails BEFORE calling hooks.stop!
	t.Run("IncompatibleStoreRejectedBeforeStoppingService", func(t *testing.T) {
		inst, id := seedManaged(t)
		ins, err := boundedstore.InspectDeployment(ctx, inst.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(inst.DataDir, "stores", ins.StoreID, "ownward.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE store_meta SET value=99 WHERE key='format'; PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()

		stopCalls := 0
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: `C:\Ownward\old\ownward.exe`}, nil
			},
			stop: func(s installation) error {
				stopCalls++
				return nil
			},
			upgrade: func(s installation, exe string) error { return nil },
		}
		if _, _, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundleDir, `C:\Ownward\new\ownward.exe`, false, hooks, io.Discard); !errors.Is(err, assembly.ErrIncompatibleStore) {
			t.Fatalf("expected ErrIncompatibleStore, got %v", err)
		}
		if stopCalls != 0 {
			t.Fatalf("R8-8 incompatible store called hooks.stop %d times instead of failing closed before stop!", stopCalls)
		}
	})
}

func TestRealCLIBackupRestoreCreateRebuildAndRefusedRollback(t *testing.T) {
	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}

	newExe := os.Getenv("OWNWARD_CURRENT_RELEASE_EXE")
	if newExe == "" {
		outDir := filepath.Join(t.TempDir(), "cli-release")
		cmd := exec.Command("go", "run", "./cmd/ownward-release", "--build", "--version", "r8-cli-test", "--embedding", bundleDir, "--output", outDir)
		cmd.Dir = filepath.Join("..", "..")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build current release bundle failed: %v\n%s", err, string(out))
		}
		newExe = filepath.Join(outDir, "bin", "ownward.exe")
	}

	isoEnv := func(cfgDir string) []string {
		base := os.Environ()
		filtered := make([]string, 0, len(base)+4)
		for _, kv := range base {
			k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
			if k == "APPDATA" || k == "XDG_CONFIG_HOME" || k == "OWNWARD_DATA_DIR" || k == "LOCALAPPDATA" {
				continue
			}
			filtered = append(filtered, kv)
		}
		return append(filtered,
			"APPDATA="+cfgDir,
			"LOCALAPPDATA="+cfgDir,
			"XDG_CONFIG_HOME="+cfgDir,
			"OWNWARD_DATA_DIR=",
		)
	}
	runBin := func(t *testing.T, cfgDir string, args ...string) ([]byte, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		c := exec.CommandContext(ctx, newExe, args...)
		c.Env = isoEnv(cfgDir)
		return c.CombinedOutput()
	}

	// R8-2: Real CLI backup -> restore -> read -> search -> create -> rebuild -> upgrade --plan!
	t.Run("R8_2_RealCLIBackupRestoreCreateRebuild", func(t *testing.T) {
		cfgDir := t.TempDir()
		srcData := filepath.Join(t.TempDir(), "src-data")
		dstData := filepath.Join(t.TempDir(), "restored-data")
		archive := filepath.Join(t.TempDir(), "cli-backup.zip")

		if out, err := runBin(t, cfgDir, "setup", "--data-dir", srcData); err != nil {
			t.Fatalf("setup failed: %v\n%s", err, string(out))
		}
		createOut, err := runBin(t, cfgDir, "create", "--data-dir", srcData, "--content", "unique alpha backup verification content")
		if err != nil {
			t.Fatalf("create short failed: %v\n%s", err, string(createOut))
		}
		var created struct {
			Information struct {
				ID string `json:"id"`
			} `json:"information"`
		}
		if err := json.Unmarshal(createOut, &created); err != nil || created.Information.ID == "" {
			t.Fatalf("parse create output failed: %v\n%s", err, string(createOut))
		}
		longPayload := strings.Repeat("long backup asset paragraph for stripped restore verification. ", 40)
		if out, err := runBin(t, cfgDir, "create", "--data-dir", srcData, "--content", longPayload); err != nil {
			t.Fatalf("create long failed: %v\n%s", err, string(out))
		}
		if out, err := runBin(t, cfgDir, "backup", "--data-dir", srcData, "--output", archive); err != nil {
			t.Fatalf("backup failed: %v\n%s", err, string(out))
		}
		// Restore into fresh empty directory!
		if out, err := runBin(t, cfgDir, "restore", "--data-dir", dstData, "--backup", archive); err != nil {
			t.Fatalf("R8-2 real CLI restore failed: %v\n%s", err, string(out))
		}
		// Verify read, search, create (new write), rebuild, and upgrade --plan ALL succeed in restored dir!
		readOut, err := runBin(t, cfgDir, "read", "--data-dir", dstData, "--id", created.Information.ID)
		if err != nil || !strings.Contains(string(readOut), "unique alpha backup verification content") {
			t.Fatalf("read after restore failed: err=%v out=%s", err, string(readOut))
		}
		searchOut, err := runBin(t, cfgDir, "search", "--data-dir", dstData, "--query", "alpha backup verification")
		if err != nil || !strings.Contains(string(searchOut), created.Information.ID) {
			t.Fatalf("search after restore failed: err=%v out=%s", err, string(searchOut))
		}
		if out, err := runBin(t, cfgDir, "create", "--data-dir", dstData, "--content", "new note created after stripped backup restore"); err != nil {
			t.Fatalf("R8-2 create after restore failed: %v\n%s", err, string(out))
		}
		if out, err := runBin(t, cfgDir, "rebuild", "--data-dir", dstData); err != nil {
			t.Fatalf("R8-2 rebuild after restore failed: %v\n%s", err, string(out))
		}
		planOut, err := runBin(t, cfgDir, "upgrade", "--plan", "--data-dir", dstData)
		if err != nil || !strings.Contains(string(planOut), `"direct_open"`) {
			t.Fatalf("upgrade --plan after restore failed: err=%v out=%s", err, string(planOut))
		}
	})

	// R8-4: Refused `ownward upgrade --rollback` on a real live service MUST NOT stop the healthy service!
	t.Run("R8_4_RealCLIRefusedRollbackKeepsLiveServiceAlive", func(t *testing.T) {
		cfgDir := t.TempDir()
		dataDir := filepath.Join(t.TempDir(), "live-rollback-refusal")
		if out, err := runBin(t, cfgDir, "setup", "--data-dir", dataDir); err != nil {
			t.Fatalf("setup failed: %v\n%s", err, string(out))
		}
		descPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
		if err := os.MkdirAll(filepath.Dir(descPath), 0o700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		srvCmd := exec.CommandContext(ctx, newExe, "mcp-http", "--data-dir", dataDir, "--listen", "127.0.0.1:0")
		srvCmd.Env = append(isoEnv(cfgDir),
			sharedMCPDescriptorEnvironment+"="+descPath,
			sharedMCPTokenEnvironment+"=r84-test-token-0123456789abcdef",
			sharedMCPIdentityEnvironment+"=r84-live-svc-id",
		)
		var srvBuf bytes.Buffer
		srvCmd.Stdout = &srvBuf
		srvCmd.Stderr = &srvBuf
		if err := srvCmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if d, err := readSharedMCPDescriptor(descPath); err == nil {
				_ = shutdownSharedMCP(context.Background(), d)
			}
			_ = srvCmd.Process.Kill()
			_ = srvCmd.Wait()
		}()

		var liveDesc *sharedMCPDescriptor
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if d, err := readSharedMCPDescriptor(descPath); err == nil {
				if st, pErr := probeSharedMCPStatus(ctx, d); pErr == nil && st.Admitting {
					liveDesc = d
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		if liveDesc == nil {
			t.Fatalf("live mcp-http failed to become ready:\n%s", srvBuf.String())
		}
		pidBefore := liveDesc.PID

		// Run `ownward upgrade --rollback` with NO observation window -> MUST fail AND keep exact same PID alive!
		rbOut, err := runBin(t, cfgDir, "upgrade", "--rollback", "--data-dir", dataDir)
		if err == nil {
			t.Fatalf("expected rollback refusal with no upgrade.json, got success:\n%s", string(rbOut))
		}
		dAfter, err := readSharedMCPDescriptor(descPath)
		if err != nil {
			t.Fatalf("R8-4 refused rollback removed mcp-service.json: %v", err)
		}
		stAfter, err := probeSharedMCPStatus(ctx, dAfter)
		if err != nil || !stAfter.Admitting || dAfter.PID != pidBefore {
			t.Fatalf("R8-4 refused rollback disrupted live healthy service! pidBefore=%d pidAfter=%d st=%+v err=%v", pidBefore, dAfter.PID, stAfter, err)
		}
	})
}

// TestR10_3_OnlineSessionHeadersSurviveClientReplacement verifies that when a
// fresh CLI process (brand-new localLiveServiceClient instance) resumes an
// active Regime B online upgrade session, session & fence headers are restored
// cleanly for ManifestPage / ReadEmbeddingInput while server-side revocation
// enforcement remains strict.
func TestR10_3_OnlineSessionHeadersSurviveClientReplacement(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "r10-3-session")
	r, ownerTok := openTestRuntimeForCmd(t, dataDir)
	defer r.Close()

	ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
	created, err := r.Product().Create(ownerCtx, contract.CreateInput{
		Kind:    domain.KindGeneral,
		Content: "online upgrade session header survival asset",
	})
	if err != nil {
		t.Fatal(err)
	}

	var admitting atomic.Bool
	admitting.Store(true)
	svcID := "svc-r10-3-session-test"
	token := "r10-3-bearer-token-0123456789abcdef"
	ctrl := &controlHTTPServer{
		runtime:         r,
		dataDir:         dataDir,
		admitting:       &admitting,
		serviceIdentity: svcID,
	}
	var lastSeenSess, lastSeenFence atomic.Value
	mux := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == sharedMCPStatusPath {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"service_identity": svcID,
				"upgrade_protocol": "v1",
				"admitting":        "true",
				"store_id":         r.Streaming().Store.StoreID(),
			})
			return
		}
		if req.URL.Path == controlPrefix+"upgrade/manifest-page" || req.URL.Path == controlPrefix+"upgrade/embedding-input" {
			lastSeenSess.Store(req.Header.Get(upgradeSessionHeader))
			lastSeenFence.Store(req.Header.Get(upgradeFenceHeader))
		}
		if ctrl.handleLocalLifecycleControl(w, req, req.Context()) {
			return
		}
		http.NotFound(w, req)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: bearerTokenHandler(mux, token), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	descPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
	if err := os.MkdirAll(filepath.Dir(descPath), 0o700); err != nil {
		t.Fatal(err)
	}
	desc := sharedMCPDescriptor{
		Schema:          "ownward.shared-mcp/v1",
		Endpoint:        "http://" + ln.Addr().String(),
		BearerToken:     token,
		ServiceIdentity: svcID,
		DataIdentity:    "r10-3-data-identity",
		PID:             os.Getpid(),
		StartedAt:       time.Now().UTC().Format(time.RFC3339Nano),
	}
	descBytes, err := json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(descPath, descBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Client #1 starts the online upgrade session and verifies ManifestPage succeeds.
	c1 := newLocalLiveServiceClient(dataDir, "target-comp-r10-3", io.Discard, nil)
	startReq := boundedstore.UpgradeJournal{
		Schema:                 boundedstore.UpgradeJournalSchema,
		ID:                     "0123456789abcdef0123456789abcdef0123456789abcdef",
		Mode:                   boundedstore.UpgradeModeCollaborativeOnline,
		SourceID:               r.Streaming().Store.StoreID(),
		TargetComposition:      "target-comp-r10-3",
		TargetKernelGeneration: "kern-r10-3",
		CreatedAt:              time.Now().UTC().Format(time.RFC3339Nano),
	}
	sess, err := c1.StartSession(ctx, startReq)
	if err != nil {
		t.Fatalf("client #1 StartSession failed: %v", err)
	}
	items1, _, _, err := c1.ManifestPage(ctx, "", 16)
	if err != nil || len(items1) == 0 {
		t.Fatalf("client #1 ManifestPage failed: items=%d err=%v", len(items1), err)
	}

	// Client #2 (brand-new instance simulating a fresh CLI process after restart):
	// AdvanceProgress hydrates session headers; subsequent ManifestPage & ReadEmbeddingInput MUST succeed!
	c2 := newLocalLiveServiceClient(dataDir, "target-comp-r10-3", io.Discard, nil)
	if err := c2.AdvanceProgress(ctx, sess.SessionID, sess.FenceToken, boundedstore.UpgradePhasePrepared, boundedstore.CopyStateReady); err != nil {
		t.Fatalf("client #2 AdvanceProgress failed: %v", err)
	}
	items2, _, _, err := c2.ManifestPage(ctx, "", 16)
	if err != nil || len(items2) == 0 {
		t.Fatalf("R10-3 client #2 ManifestPage failed after AdvanceProgress: items=%d err=%v", len(items2), err)
	}
	if gotSess, _ := lastSeenSess.Load().(string); gotSess != sess.SessionID {
		t.Fatalf("R10-3 client #2 sent session header %q, want %q", gotSess, sess.SessionID)
	}
	if gotFence, _ := lastSeenFence.Load().(string); gotFence != sess.FenceToken {
		t.Fatalf("R10-3 client #2 sent fence header %q, want %q", gotFence, sess.FenceToken)
	}
	embIn, err := c2.ReadEmbeddingInput(ctx, created.Information.ID, created.Information.Revision)
	if err != nil || !strings.Contains(embIn.RawShortText, "online upgrade session header survival asset") {
		t.Fatalf("R10-3 client #2 ReadEmbeddingInput failed: got=%+v err=%v", embIn, err)
	}

	// Client #3 (brand-new instance WITHOUT calling AdvanceProgress first):
	// Lazy hydration from durable upgrade.json MUST ALSO carry valid session headers!
	c3 := newLocalLiveServiceClient(dataDir, "target-comp-r10-3", io.Discard, nil)
	items3, _, _, err := c3.ManifestPage(ctx, "", 16)
	if err != nil || len(items3) == 0 {
		t.Fatalf("R10-3 client #3 lazy-hydrated ManifestPage failed: items=%d err=%v", len(items3), err)
	}

	// Client #4 with explicit ResumeSession (the path used by assembly.runRegimeBOnlineAndSwitch):
	c4 := newLocalLiveServiceClient(dataDir, "target-comp-r10-3", io.Discard, nil)
	c4.ResumeSession(sess.SessionID, sess.FenceToken)
	if _, _, _, err := c4.ManifestPage(ctx, "", 16); err != nil {
		t.Fatalf("R10-3 client #4 ResumeSession ManifestPage failed: %v", err)
	}

	// Server-side fence validation MUST STILL fail closed when a real Forget revokes the session!
	if err := r.Streaming().Store.StageForget(ctx, "forget-r10-3", []boundedstore.ForgetTarget{{ID: created.Information.ID, Revision: created.Information.Revision}}); err != nil {
		t.Fatalf("StageForget failed: %v", err)
	}
	if err := r.Streaming().Store.CommitForget(ctx, "forget-r10-3"); err != nil {
		t.Fatalf("CommitForget failed: %v", err)
	}
	if _, _, _, err := c4.ManifestPage(ctx, "", 16); !errors.Is(err, boundedstore.ErrSessionRevoked) {
		t.Fatalf("R10-3 expected ErrSessionRevoked after session revocation, got %v", err)
	}
}

// TestR10_4_And_R10_5_ManagedObservationWindowAndLifecycle verifies:
//   - R10-4: Repeated managed upgrade during an open observation window
//     (UpgradePhaseActivated) refuses WITHOUT calling hooks.stop!
//   - R10-5: Formal managed rollback & commit paths (including managed-root
//     auto-detection from dataDir) enforce read-only post-write refusal without
//     stopping healthy service, restore exact old config/identity/SCM/pointer on
//     zero-write rollback (both running & stopped), and finalize cleanly on commit!
func TestR10_4_And_R10_5_ManagedObservationWindowAndLifecycle(t *testing.T) {
	ctx := context.Background()
	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}
	dc, err := assembly.CurrentDataContract(assembly.Collaborative)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundleDir)
	if err != nil {
		t.Fatal(err)
	}

	seedActivatedWindow := func(t *testing.T, wasRunning bool) (installation, installation, remote.Identity, string, string, string, string) {
		t.Helper()
		svcRoot := filepath.Join(t.TempDir(), "managed-window")
		dataDir := filepath.Join(svcRoot, "data")
		rInit, ownerTok := openTestRuntimeForCmd(t, dataDir)
		sysID := rInit.UserControl().SystemID()
		srcID := rInit.Streaming().Store.StoreID()
		_ = rInit.Close()

		// Create sibling upgraded copy (targetID) simulating a completed format 5 -> 6 upgrade
		// with --keep-rollback observation window still open!
		targetID := "fedcba9876543210fedcba9876543210fedcba9876543210"
		budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := boundedstore.CopyQuiescentStore(ctx, filepath.Join(dataDir, "stores", srcID), filepath.Join(dataDir, "stores", targetID), budget, false); err != nil {
			t.Fatal(err)
		}
		stTarget, err := boundedstore.Open(ctx, filepath.Join(dataDir, "stores", targetID, "ownward.sqlite"), boundedstore.Options{
			Budget:           budget,
			LockPath:         filepath.Join(dataDir, "runtime", "seed-stage.lock"),
			PauseMaintenance: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		targetInitial := contract.ControlState{
			Schema:                 contract.ControlStateSchema,
			Revision:               1,
			ActiveComposition:      verified.Composition,
			ActiveKernelGeneration: "ownward-kernel/v1",
		}
		if _, err := stTarget.SanitizeUpgradeTarget(ctx, targetID, targetInitial, dc); err != nil {
			_ = stTarget.Close()
			t.Fatal(err)
		}
		if err := stTarget.Close(); err != nil {
			t.Fatal(err)
		}
		if err := boundedstore.WriteStoragePointer(dataDir, targetID); err != nil {
			t.Fatal(err)
		}
		if err := boundedstore.WriteIsolationMarker(dataDir, boundedstore.ActiveMarkerFormat, targetID); err != nil {
			t.Fatal(err)
		}
		insTarget, err := boundedstore.InspectDeployment(ctx, dataDir)
		if err != nil {
			t.Fatal(err)
		}

		oldComp := "1111111111111111111111111111111111111111111111111111111111111111"
		oldExe := `C:\Ownward\v1\ownward.exe`
		newExe := `C:\Ownward\v2\ownward.exe`

		id, err := remote.NewIdentity("https://127.0.0.1:4443", oldComp)
		if err != nil {
			t.Fatal(err)
		}
		id.Location.SystemID = sysID
		id.Location.Compatibility = dc.CompatibilityDigest()
		originCfg := installation{
			Root:     svcRoot,
			DataDir:  dataDir,
			Listen:   "127.0.0.1:4443",
			Name:     "OwnwardR10Managed",
			Location: id.Location,
		}
		originBytes, err := json.Marshal(originCfg)
		if err != nil {
			t.Fatal(err)
		}

		// Current vault settings reflect the activated target composition (preserving ServiceID/SystemID/TLS!).
		activeCfg := originCfg
		activeCfg.Location.Composition = verified.Composition
		activeID := id
		activeID.Location = activeCfg.Location
		if err := saveManagedInstallationConfig(activeCfg, activeID); err != nil {
			t.Fatal(err)
		}

		journal := boundedstore.UpgradeJournal{
			Schema:                    boundedstore.UpgradeJournalSchema,
			ID:                        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Mode:                      boundedstore.UpgradeModeExclusiveLegacy,
			Phase:                     boundedstore.UpgradePhaseActivated,
			SourceID:                  srcID,
			TargetID:                  targetID,
			SourceFormat:              1,
			TargetFormat:              1,
			SourceComposition:         oldComp,
			TargetComposition:         verified.Composition,
			SourceKernelGeneration:    "ownward-kernel/v1",
			TargetKernelGeneration:    "ownward-kernel/v1",
			SourceContract:            dc,
			TargetContract:            dc,
			Reasons:                   []string{assembly.ReasonFormatUpgrade},
			RollbackSourceState:       boundedstore.RollbackStateRetained,
			EntryState:                boundedstore.EntryStateUpdated,
			KeepRollback:              true,
			SwitchBaselineBusinessSeq: insTarget.Stamp.BusinessWriteSeq,
			Copies: []boundedstore.UpgradeCopy{
				{ID: srcID, Role: boundedstore.CopyRoleSourceRetained, State: boundedstore.CopyStateActive},
				{ID: targetID, Role: boundedstore.CopyRoleCandidate, State: boundedstore.CopyStateReady},
			},
			Activation: boundedstore.UpgradeActivation{
				Kind:              "managed_service",
				WasServiceRunning: wasRunning,
				Admitted:          true,
				OldExecutable:     oldExe,
				NewExecutable:     newExe,
				ServiceRoot:       svcRoot,
				OldServiceConfig:  json.RawMessage(originBytes),
			},
			CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		}
		if err := boundedstore.WriteUpgradeJournal(dataDir, journal); err != nil {
			t.Fatal(err)
		}
		return originCfg, activeCfg, activeID, ownerTok, srcID, targetID, oldExe
	}

	// R10-4: Repeated upgradeManagedInstallation while UpgradePhaseActivated is open
	// MUST refuse WITHOUT calling hooks.stop!
	t.Run("R10_4_RepeatedManagedUpgradeDoesNotStopObservationService", func(t *testing.T) {
		_, activeCfg, activeID, _, _, _, _ := seedActivatedWindow(t, true)
		stopCalls, upgradeCalls, configureCalls := 0, 0, 0
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: `C:\Ownward\v2\ownward.exe`}, nil
			},
			stop: func(s installation) error {
				stopCalls++
				return nil
			},
			configure: func(s installation, exe string) error {
				configureCalls++
				return nil
			},
			upgrade: func(s installation, exe string) error {
				upgradeCalls++
				return nil
			},
		}
		_, _, err := upgradeManagedInstallation(ctx, activeCfg, activeID, verified, dc, bundleDir, `C:\Ownward\v2\ownward.exe`, false, hooks, io.Discard)
		if err == nil {
			t.Fatal("R10-4 expected refusal when observation window is still open")
		}
		if stopCalls != 0 || upgradeCalls != 0 || configureCalls != 0 {
			t.Fatalf("R10-4 repeated upgrade disrupted live observation service: stop=%d upgrade=%d configure=%d", stopCalls, upgradeCalls, configureCalls)
		}
	})

	// R10-5a: detectManagedServiceRoot resolves managed root from upgrade.json even when offline,
	// AND rollbackManagedInstallation refuses irreversible post-switch writes BEFORE stopping healthy service!
	t.Run("R10_5a_PostSwitchWriteRefusalDoesNotStopManagedService", func(t *testing.T) {
		_, activeCfg, activeID, ownerTok, _, _, _ := seedActivatedWindow(t, true)
		jIrrev, err := boundedstore.ReadUpgradeJournal(activeCfg.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		jIrrev.SourceContract.VectorSpace = "emb_prev_space_v1"
		jIrrev.Reasons = []string{assembly.ReasonFormatUpgrade}
		if err := boundedstore.WriteUpgradeJournal(activeCfg.DataDir, jIrrev); err != nil {
			t.Fatal(err)
		}
		if gotRoot := detectManagedServiceRoot(ctx, activeCfg.DataDir, nil); gotRoot != activeCfg.Root {
			t.Fatalf("R10-5 detectManagedServiceRoot(dataDir) = %q, want %q", gotRoot, activeCfg.Root)
		}
		if gotRoot := detectManagedServiceRoot(ctx, activeCfg.Root, nil); gotRoot != activeCfg.Root {
			t.Fatalf("R10-5 detectManagedServiceRoot(serviceRoot) = %q, want %q", gotRoot, activeCfg.Root)
		}
		// Perform a real business write on the upgraded store (format 5->6 is irreversible).
		rPost, err := assembly.Open(assembly.Request{DataDir: activeCfg.DataDir, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundleDir})
		if err != nil {
			t.Fatal(err)
		}
		ownerCtx := informationcontrol.Authenticate(ctx, ownerTok)
		if _, err := rPost.Product().Create(ownerCtx, contract.CreateInput{Kind: domain.KindGeneral, Content: "irreversible post-switch managed write"}); err != nil {
			_ = rPost.Close()
			t.Fatal(err)
		}
		_ = rPost.Close()

		stopCalls, upgradeCalls, configureCalls := 0, 0, 0
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: `C:\Ownward\v2\ownward.exe`}, nil
			},
			stop: func(s installation) error {
				stopCalls++
				return nil
			},
			configure: func(s installation, exe string) error {
				configureCalls++
				return nil
			},
			upgrade: func(s installation, exe string) error {
				upgradeCalls++
				return nil
			},
		}
		_, _, err = rollbackManagedInstallation(ctx, activeCfg, activeID, verified, dc, bundleDir, hooks, io.Discard)
		if !errors.Is(err, assembly.ErrRollbackBlockedByPostSwitchWrites) {
			t.Fatalf("R10-5a expected ErrRollbackBlockedByPostSwitchWrites, got %v", err)
		}
		if stopCalls != 0 || upgradeCalls != 0 || configureCalls != 0 {
			t.Fatalf("R10-5a refused rollback disrupted healthy managed service: stop=%d upgrade=%d configure=%d", stopCalls, upgradeCalls, configureCalls)
		}
	})

	// R10-5b: Zero-write managed rollback while service is running restores storage pointer,
	// vault config & identity (preserving ServiceID/SystemID/TLS), SCM BinaryPathName,
	// restarts exact oldExe, deletes target copy & upgrade.json!
	t.Run("R10_5b_ZeroWriteManagedRollbackRunningService", func(t *testing.T) {
		originCfg, activeCfg, activeID, _, srcID, targetID, oldExe := seedActivatedWindow(t, true)
		var stopCalls int
		var configureExes, upgradeExes []string
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: `C:\Ownward\v2\ownward.exe`}, nil
			},
			stop: func(s installation) error {
				stopCalls++
				return nil
			},
			configure: func(s installation, exe string) error {
				configureExes = append(configureExes, exe)
				return nil
			},
			upgrade: func(s installation, exe string) error {
				upgradeExes = append(upgradeExes, exe)
				return nil
			},
		}
		restored, res, err := rollbackManagedInstallation(ctx, activeCfg, activeID, verified, dc, bundleDir, hooks, io.Discard)
		if err != nil || res.Status != "rolled_back" || !res.Finalized {
			t.Fatalf("R10-5b rollbackManagedInstallation failed: res=%+v err=%v", res, err)
		}
		if stopCalls != 1 {
			t.Fatalf("R10-5b expected stopCalls=1, got %d", stopCalls)
		}
		if len(configureExes) != 1 || configureExes[0] != oldExe {
			t.Fatalf("R10-5b expected configure with exact oldExe %q, got %v", oldExe, configureExes)
		}
		if len(upgradeExes) != 1 || upgradeExes[0] != oldExe {
			t.Fatalf("R10-5b expected restart with exact oldExe %q, got %v", oldExe, upgradeExes)
		}
		loadedCfg, loadedID, err := loadInstallation(activeCfg.Root)
		if err != nil {
			t.Fatalf("R10-5b loadInstallation after rollback failed: %v", err)
		}
		if loadedCfg.Location.Composition != originCfg.Location.Composition || restored.Location.Composition != originCfg.Location.Composition {
			t.Fatalf("R10-5b vault composition not restored: loaded=%q restored=%q want=%q", loadedCfg.Location.Composition, restored.Location.Composition, originCfg.Location.Composition)
		}
		if loadedID.Location.ServiceID != activeID.Location.ServiceID || loadedID.Location.SystemID != activeID.Location.SystemID || loadedID.Location.Certificate != activeID.Location.Certificate || loadedID.PrivateKey != activeID.PrivateKey {
			t.Fatalf("R10-5b ServiceID/SystemID/TLS identity mutated during rollback")
		}
		insAfter, err := boundedstore.InspectDeployment(ctx, activeCfg.DataDir)
		if err != nil || insAfter.StoreID != srcID || insAfter.HasUpgradeJournal {
			t.Fatalf("R10-5b expected restored store %s & clean journal, got %+v err=%v", srcID, insAfter, err)
		}
		if _, err := os.Stat(filepath.Join(activeCfg.DataDir, "stores", targetID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-5b target copy %s survived rollback: %v", targetID, err)
		}
	})

	// R10-5c: Zero-write managed rollback when service was stopped (`WasServiceRunning=false`)
	// restores pointer/vault/SCM binary WITHOUT calling stop or starting the stopped service!
	t.Run("R10_5c_ZeroWriteManagedRollbackStoppedService", func(t *testing.T) {
		originCfg, activeCfg, activeID, _, srcID, targetID, oldExe := seedActivatedWindow(t, false)
		stopCalls := 0
		var configureExes, upgradeExes []string
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: false, Executable: `C:\Ownward\v2\ownward.exe`}, nil
			},
			stop: func(s installation) error {
				stopCalls++
				return nil
			},
			configure: func(s installation, exe string) error {
				configureExes = append(configureExes, exe)
				return nil
			},
			upgrade: func(s installation, exe string) error {
				upgradeExes = append(upgradeExes, exe)
				return nil
			},
		}
		_, res, err := rollbackManagedInstallation(ctx, activeCfg, activeID, verified, dc, bundleDir, hooks, io.Discard)
		if err != nil || res.Status != "rolled_back" || !res.Finalized {
			t.Fatalf("R10-5c stopped rollback failed: res=%+v err=%v", res, err)
		}
		if stopCalls != 0 || len(upgradeExes) != 0 {
			t.Fatalf("R10-5c stopped service must not be stopped or restarted: stop=%d upgrade=%v", stopCalls, upgradeExes)
		}
		if len(configureExes) != 1 || configureExes[0] != oldExe {
			t.Fatalf("R10-5c expected configure with %q, got %v", oldExe, configureExes)
		}
		loadedCfg, _, err := loadInstallation(activeCfg.Root)
		if err != nil || loadedCfg.Location.Composition != originCfg.Location.Composition {
			t.Fatalf("R10-5c vault composition not restored: %+v err=%v", loadedCfg, err)
		}
		if _, err := os.Stat(filepath.Join(activeCfg.DataDir, "stores", targetID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-5c target copy survived: %v", err)
		}
		insAfter, err := boundedstore.InspectDeployment(ctx, activeCfg.DataDir)
		if err != nil || insAfter.StoreID != srcID || insAfter.HasUpgradeJournal {
			t.Fatalf("R10-5c unexpected store state: %+v err=%v", insAfter, err)
		}
	})

	// R10-5d: commitManagedInstallation finalizes observation window and physically deletes old source copy!
	t.Run("R10_5d_ManagedCommitDeletesRetainedSourceAndJournal", func(t *testing.T) {
		_, activeCfg, activeID, _, srcID, targetID, _ := seedActivatedWindow(t, true)
		res, err := commitManagedInstallation(ctx, activeCfg, activeID, verified, dc, bundleDir, defaultManagedOSHooks(), io.Discard)
		if err != nil || res.Status != "committed" || !res.Finalized {
			t.Fatalf("R10-5d commitManagedInstallation failed: res=%+v err=%v", res, err)
		}
		if _, err := os.Stat(filepath.Join(activeCfg.DataDir, "stores", srcID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-5d old source copy %s survived commit: %v", srcID, err)
		}
		insAfter, err := boundedstore.InspectDeployment(ctx, activeCfg.DataDir)
		if err != nil || insAfter.StoreID != targetID || insAfter.HasUpgradeJournal {
			t.Fatalf("R10-5d unexpected post-commit store state: %+v err=%v", insAfter, err)
		}
	})

	// R10-5e: cancelManagedInstallation (and upgrade --cancel managed routing) cleanly deletes
	// pre-switch candidate copies, restores retired-v1, and restarts exact oldExe via SCM hooks!
	t.Run("R10_5e_ManagedCancelDeletesCandidateAndRestartsOldExe", func(t *testing.T) {
		originCfg, activeCfg, activeID, _, srcID, targetID, oldExe := seedActivatedWindow(t, true)
		// Convert seeded journal into a pre-switch interrupted `upgrading` state with active pointer still on srcID!
		if err := boundedstore.WriteStoragePointer(activeCfg.DataDir, srcID); err != nil {
			t.Fatal(err)
		}
		if err := boundedstore.WriteIsolationMarker(activeCfg.DataDir, boundedstore.UpgradingMarkerFormat, targetID); err != nil {
			t.Fatal(err)
		}
		j, err := boundedstore.ReadUpgradeJournal(activeCfg.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		j.Phase = boundedstore.UpgradePhaseUpgrading
		j.Activation.Admitted = false
		if err := boundedstore.WriteUpgradeJournal(activeCfg.DataDir, j); err != nil {
			t.Fatal(err)
		}
		if err := saveManagedInstallationConfig(originCfg, activeID); err != nil {
			t.Fatal(err)
		}

		stopCalls := 0
		var upgradeExes []string
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: false, Executable: oldExe}, nil
			},
			stop: func(s installation) error {
				stopCalls++
				return nil
			},
			upgrade: func(s installation, exe string) error {
				upgradeExes = append(upgradeExes, exe)
				return nil
			},
		}
		_, res, err := cancelManagedInstallation(ctx, originCfg, activeID, verified, bundleDir, hooks, io.Discard)
		if err != nil || res.Status != "cancelled" || !res.Finalized {
			t.Fatalf("R10-5e cancelManagedInstallation failed: res=%+v err=%v", res, err)
		}
		if stopCalls != 0 {
			t.Fatalf("R10-5e expected stopCalls=0 on stopped pre-switch cancel, got %d", stopCalls)
		}
		if len(upgradeExes) != 1 || upgradeExes[0] != oldExe {
			t.Fatalf("R10-5e expected oldExe %q restarted via SCM, got %v", oldExe, upgradeExes)
		}
		if _, err := os.Stat(filepath.Join(activeCfg.DataDir, "stores", targetID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-5e candidate copy %s survived cancel: %v", targetID, err)
		}
		insAfter, err := boundedstore.InspectDeployment(ctx, activeCfg.DataDir)
		if err != nil || insAfter.StoreID != srcID || insAfter.HasUpgradeJournal || insAfter.MarkerFormat != boundedstore.ActiveMarkerFormat {
			t.Fatalf("R10-5e unexpected post-cancel store state: %+v err=%v", insAfter, err)
		}
	})
}

// TestR10_6_FirstTimeDesktopEntryCompensationAndPreexistingProtection verifies
// that first-time desktop_install over an existing CLI/MCP library (empty
// OldDesktopState) cleanly removes newly created shortcuts and state on rollback
// while protecting any pre-existing user entries recorded in PreexistingDesktopEntries.
func TestR10_6_FirstTimeDesktopEntryCompensationAndPreexistingProtection(t *testing.T) {
	ctx := context.Background()
	fakeExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("RemovesAllNewlyCreatedShortcutsAndStateWhenNoOldState", func(t *testing.T) {
		base := t.TempDir()
		p := desktop.Paths{
			Root:     filepath.Join(base, "program"),
			State:    filepath.Join(base, "state", "installation.json"),
			Programs: filepath.Join(base, "programs"),
			Desktop:  filepath.Join(base, "desktop"),
		}
		preexisting, preBackups := snapshotPreexistingDesktopEntries(p)
		if len(preexisting) != 0 || len(preBackups) != 0 {
			t.Fatalf("expected empty preexisting snapshot, got entries=%v backups=%d", preexisting, len(preBackups))
		}
		if err := desktop.CreateShortcuts(p, fakeExe, true); err != nil {
			t.Fatalf("real CreateShortcuts failed: %v", err)
		}
		progLink := desktopLauncherPath(p.Programs, false)
		deskLink := desktopLauncherPath(p.Desktop, true)
		if _, err := os.Lstat(progLink); err != nil {
			t.Fatalf("expected Programs launcher created at %s: %v", progLink, err)
		}
		if _, err := os.Lstat(deskLink); err != nil {
			t.Fatalf("expected Desktop launcher created at %s: %v", deskLink, err)
		}
		nextState := desktop.State{Revision: 1, Release: "r10-6", Executable: fakeExe, Desktop: true}
		nextBytes, err := json.Marshal(nextState)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate partial state file also written before later failure (or missing state file).
		if err := desktop.Save(p.State, nextState); err != nil {
			t.Fatal(err)
		}

		client := newLocalLiveServiceClient(filepath.Join(base, "data"), "comp-r10-6", io.Discard, &p)
		journal := boundedstore.UpgradeJournal{
			EntryState: boundedstore.EntryStateUpdated,
			Activation: boundedstore.UpgradeActivation{
				Kind:                      "desktop_install",
				NewExecutable:             fakeExe,
				DesktopStatePath:          p.State,
				OldDesktopState:           nil,
				NewDesktopState:           json.RawMessage(nextBytes),
				PreexistingDesktopEntries: preexisting,
				PreexistingDesktopBackups: preBackups,
			},
		}
		if err := client.RestoreEntrypoints(ctx, journal); err != nil {
			t.Fatalf("R10-6 RestoreEntrypoints failed: %v", err)
		}
		for _, path := range []string{progLink, deskLink, p.State} {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("R10-6 newly created desktop entry %s survived rollback: err=%v", path, err)
			}
		}
	})

	t.Run("PreservesAndRestoresOverwrittenPreexistingUserEntry", func(t *testing.T) {
		base := t.TempDir()
		p := desktop.Paths{
			Root:     filepath.Join(base, "program"),
			State:    filepath.Join(base, "state", "installation.json"),
			Programs: filepath.Join(base, "programs"),
			Desktop:  filepath.Join(base, "desktop"),
		}
		if err := os.MkdirAll(p.Desktop, 0o700); err != nil {
			t.Fatal(err)
		}
		deskLink := desktopLauncherPath(p.Desktop, true)
		origContent := []byte("preexisting-user-entry")
		if err := os.WriteFile(deskLink, origContent, 0o600); err != nil {
			t.Fatal(err)
		}
		preexisting, preBackups := snapshotPreexistingDesktopEntries(p)
		if !isPreexistingDesktopEntry(preexisting, deskLink) {
			t.Fatalf("expected preexisting desktop entry recorded, got %v", preexisting)
		}
		if err := desktop.CreateShortcuts(p, fakeExe, true); err != nil {
			t.Fatalf("real CreateShortcuts failed: %v", err)
		}
		progLink := desktopLauncherPath(p.Programs, false)
		nextBytes, err := json.Marshal(desktop.State{Revision: 1, Release: "r10-6", Executable: fakeExe, Desktop: true})
		if err != nil {
			t.Fatal(err)
		}
		client := newLocalLiveServiceClient(filepath.Join(base, "data"), "comp-r10-6", io.Discard, &p)
		journal := boundedstore.UpgradeJournal{
			EntryState: boundedstore.EntryStateUpdated,
			Activation: boundedstore.UpgradeActivation{
				Kind:                      "desktop_install",
				NewExecutable:             fakeExe,
				DesktopStatePath:          p.State,
				OldDesktopState:           nil,
				NewDesktopState:           json.RawMessage(nextBytes),
				PreexistingDesktopEntries: preexisting,
				PreexistingDesktopBackups: preBackups,
			},
		}
		if err := client.RestoreEntrypoints(ctx, journal); err != nil {
			t.Fatalf("R10-6 RestoreEntrypoints with preexisting failed: %v", err)
		}
		if _, err := os.Lstat(progLink); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R10-6 newly created Programs launcher %s survived rollback: err=%v", progLink, err)
		}
		gotBytes, err := os.ReadFile(deskLink)
		if err != nil {
			t.Fatalf("R10-6 preexisting user Desktop launcher %s was wrongly deleted: %v", deskLink, err)
		}
		if !bytes.Equal(gotBytes, origContent) {
			t.Fatalf("R10-6 overwritten preexisting Desktop launcher was not restored byte-for-byte: got %d bytes, want %q", len(gotBytes), string(origContent))
		}
	})

	// Horizontal sibling check: desktop installAt refuses while an UpgradePhaseActivated
	// observation window is open, leaving shortcuts and desktop.State untouched.
	t.Run("DesktopInstallRefusesWhileObservationWindowOpen", func(t *testing.T) {
		bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
			t.Skipf("本地向量包不可用，跳过: %v", err)
		}
		newExe := os.Getenv("OWNWARD_CURRENT_RELEASE_EXE")
		if newExe == "" {
			t.Skip("set OWNWARD_CURRENT_RELEASE_EXE to test full release-root installAt")
		}
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		rInit, _ := openTestRuntimeForCmd(t, dataDir)
		srcID := rInit.Streaming().Store.StoreID()
		_ = rInit.Close()

		dc, err := assembly.CurrentDataContract(assembly.Collaborative)
		if err != nil {
			t.Fatal(err)
		}
		verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundleDir)
		if err != nil {
			t.Fatal(err)
		}
		j := boundedstore.UpgradeJournal{
			Schema:              boundedstore.UpgradeJournalSchema,
			ID:                  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Mode:                boundedstore.UpgradeModeExclusiveLegacy,
			Phase:               boundedstore.UpgradePhaseActivated,
			SourceID:            srcID,
			TargetID:            srcID,
			SourceFormat:        1,
			TargetFormat:        1,
			TargetComposition:   verified.Composition,
			SourceContract:      dc,
			TargetContract:      dc,
			RollbackSourceState: boundedstore.RollbackStateRetained,
			EntryState:          boundedstore.EntryStateUpdated,
			KeepRollback:        true,
			Activation:          boundedstore.UpgradeActivation{Kind: "desktop_install", Admitted: true},
			CreatedAt:           time.Now().UTC().Format(time.RFC3339Nano),
		}
		if err := boundedstore.WriteUpgradeJournal(dataDir, j); err != nil {
			t.Fatal(err)
		}
		p := desktop.Paths{
			Root:     filepath.Join(base, "program"),
			State:    filepath.Join(base, "state", "installation.json"),
			Programs: filepath.Join(base, "programs"),
			Desktop:  filepath.Join(base, "desktop"),
		}
		var out bytes.Buffer
		err = installAt(ctx, []string{"--data-dir", dataDir}, &out, io.Discard, newExe, p)
		if err == nil || !strings.Contains(err.Error(), "升级观察期") {
			t.Fatalf("expected observation-window refusal from installAt, got err=%v out=%s", err, out.String())
		}
		if _, sErr := os.Lstat(p.State); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("installAt created desktop.State despite open observation window: %v", sErr)
		}
		if _, sErr := os.Lstat(desktopLauncherPath(p.Programs, false)); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("installAt created shortcut despite open observation window: %v", sErr)
		}
	})
}

// TestR11_2_NoDesktopStateRealLegacy1c14046ServiceRecovery verifies R11-2 end-to-end:
//  1. resolveLiveServiceExecutable discovers a live process executable from OS PID metadata
//     even when /__ownward/service omits "executable" and no desktop.State exists.
//  2. With a real running unmodified 1c14046 service and ZERO manual OldExecutable or
//     desktop.State supplied (exact runUpgrade CLI wiring), a broken target probe triggers
//     automatic rollback that restarts the real 1c14046 binary, removes handover.json, and
//     restores full read/write operation on the legacy service.
func TestR11_2_NoDesktopStateRealLegacy1c14046ServiceRecovery(t *testing.T) {
	t.Run("ResolveLiveServiceExecutableSelfPID", func(t *testing.T) {
		selfExe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		got := resolveLiveServiceExecutable(os.Getpid(), "")
		if got == "" {
			t.Fatal("resolveLiveServiceExecutable(os.Getpid(), \"\") returned empty path")
		}
		same := filepath.Clean(got) == filepath.Clean(selfExe)
		if runtime.GOOS == "windows" {
			same = strings.EqualFold(filepath.Clean(got), filepath.Clean(selfExe))
		}
		if !same {
			// On macOS/Linux symlinks (/var -> /private/var) may differ; compare resolved paths.
			rGot, _ := filepath.EvalSymlinks(got)
			rSelf, _ := filepath.EvalSymlinks(selfExe)
			if rGot == "" || rGot != rSelf {
				t.Fatalf("resolveLiveServiceExecutable(self) = %q, want %q", got, selfExe)
			}
		}
	})

	legacyExe := os.Getenv("OWNWARD_LEGACY_1C14046_EXE")
	if legacyExe == "" {
		t.Skip("set OWNWARD_LEGACY_1C14046_EXE to run real unmodified 1c14046 no-desktop recovery test")
	}
	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundleDir)
	if err != nil {
		t.Fatal(err)
	}

	isoEnv := func(cfgDir string) []string {
		base := os.Environ()
		out := make([]string, 0, len(base)+4)
		for _, kv := range base {
			k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0])
			if k == "APPDATA" || k == "XDG_CONFIG_HOME" || k == "OWNWARD_DATA_DIR" || (runtime.GOOS == "darwin" && k == "HOME") {
				continue
			}
			out = append(out, kv)
		}
		out = append(out, "APPDATA="+cfgDir, "XDG_CONFIG_HOME="+cfgDir)
		if runtime.GOOS == "darwin" {
			out = append(out, "HOME="+cfgDir)
		}
		return out
	}
	runLegacy := func(cfgDir string, args ...string) ([]byte, error) {
		c := exec.Command(legacyExe, args...)
		c.Env = isoEnv(cfgDir)
		return c.CombinedOutput()
	}

	cfgDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "r11-2-no-desktop-legacy")
	if out, err := runLegacy(cfgDir, "setup", "--data-dir", dataDir); err != nil {
		t.Fatalf("1c14046 setup failed: %v\n%s", err, string(out))
	}
	createOut, err := runLegacy(cfgDir, "create", "--data-dir", dataDir, "--content", "r11-2 note on pure cli legacy service")
	if err != nil {
		t.Fatalf("1c14046 create failed: %v\n%s", err, string(createOut))
	}
	var created struct {
		Information struct {
			ID string `json:"id"`
		} `json:"information"`
	}
	if err := json.Unmarshal(createOut, &created); err != nil || created.Information.ID == "" {
		t.Fatalf("parse create output failed: %v\n%s", err, string(createOut))
	}

	// Start real unmodified 1c14046 shared service with ZERO desktop.State on disk.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "r11-2-legacy-boot", Version: "1"}, nil)
	bootCmd := exec.Command(legacyExe, "mcp", "--data-dir", dataDir)
	bootCmd.Env = isoEnv(cfgDir)
	sess, err := client.Connect(ctx, &mcp.CommandTransport{Command: bootCmd}, nil)
	if err != nil {
		t.Fatalf("1c14046 mcp connect failed: %v", err)
	}
	_ = sess.Close()

	descPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
	legacyDesc, err := readSharedMCPDescriptor(descPath)
	if err != nil {
		t.Fatalf("expected live 1c14046 mcp-service.json: %v", err)
	}
	defer func() {
		if cur, rErr := readSharedMCPDescriptor(descPath); rErr == nil {
			_ = shutdownSharedMCP(context.Background(), cur)
		}
	}()

	// Exact runUpgrade CLI wiring: desktopPaths=nil, OldExecutable="".
	live := newLocalLiveServiceClient(dataDir, verified.Composition, io.Discard, nil)
	stBefore, err := live.ProbeStatus(ctx)
	if err != nil || !stBefore.Alive || stBefore.PID != legacyDesc.PID {
		t.Fatalf("ProbeStatus failed on live 1c14046 service: st=%+v err=%v", stBefore, err)
	}
	if !strings.EqualFold(filepath.Clean(stBefore.Executable), filepath.Clean(legacyExe)) {
		t.Fatalf("R11-2 ProbeStatus did not discover unmodified 1c14046 executable via OS PID lookup: got %q, want %q", stBefore.Executable, legacyExe)
	}

	// Trigger real target probe failure -> MUST automatically restart real 1c14046 and clear handover.json!
	brokenTargetExe := filepath.Join(t.TempDir(), "nonexistent-target-ownward.exe")
	_, upErr := assembly.ExecuteUpgrade(ctx, assembly.UpgradeRequest{
		DataDir:          dataDir,
		ProductSemantics: assembly.Collaborative,
		VectorBundleDir:  bundleDir,
		Activation: boundedstore.UpgradeActivation{
			Kind:          "cli",
			NewExecutable: brokenTargetExe,
		},
		Live: live,
	})
	if upErr == nil {
		t.Fatal("expected ExecuteUpgrade failure for nonexistent target executable")
	}
	if _, err := os.Stat(boundedstore.HandoverJournalPath(dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("R11-2 handover.json survived rollback (upgrade err=%v): stat err=%v", upErr, err)
	}
	restartedDesc, err := readSharedMCPDescriptor(descPath)
	if err != nil {
		t.Fatalf("R11-2 legacy 1c14046 mcp-service.json missing after rollback (upgrade err=%v): %v", upErr, err)
	}
	if restartedDesc.PID == legacyDesc.PID {
		t.Fatalf("expected new PID for restarted 1c14046 service, still got old PID %d", restartedDesc.PID)
	}
	stAfter, err := live.ProbeStatus(ctx)
	if err != nil || !stAfter.Alive || !stAfter.Admitting || !strings.EqualFold(filepath.Clean(stAfter.Executable), filepath.Clean(legacyExe)) {
		t.Fatalf("R11-2 restarted service is not the live admitting 1c14046 binary: st=%+v err=%v", stAfter, err)
	}
	// Prove live restarted 1c14046 shared service actively serves real MCP clients on the restarted PID!
	verifyClient := mcp.NewClient(&mcp.Implementation{Name: "r11-2-legacy-verify", Version: "1"}, nil)
	verifyCmd := exec.Command(legacyExe, "mcp", "--data-dir", dataDir)
	verifyCmd.Env = isoEnv(cfgDir)
	verifySess, err := verifyClient.Connect(ctx, &mcp.CommandTransport{Command: verifyCmd}, nil)
	if err != nil {
		t.Fatalf("1c14046 mcp connect to restarted service failed: %v", err)
	}
	if _, err := verifySess.ListTools(ctx, &mcp.ListToolsParams{}); err != nil {
		_ = verifySess.Close()
		t.Fatalf("1c14046 ListTools on restarted service failed: %v", err)
	}
	_ = verifySess.Close()
	if afterMCPDesc, err := readSharedMCPDescriptor(descPath); err != nil || afterMCPDesc.PID != restartedDesc.PID {
		t.Fatalf("restarted 1c14046 PID changed during MCP check: before=%d after=%+v err=%v", restartedDesc.PID, afterMCPDesc, err)
	}
	// Shut down restarted 1c14046 service cleanly and verify direct CLI read & create succeed!
	if err := shutdownSharedMCP(context.Background(), restartedDesc); err != nil {
		t.Fatalf("shutdown restarted 1c14046 failed: %v", err)
	}
	deadlineStop := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadlineStop) {
		if stStop, _ := live.ProbeStatus(ctx); !stStop.Alive {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if readOut, err := runLegacy(cfgDir, "read", "--data-dir", dataDir, "--id", created.Information.ID); err != nil || !strings.Contains(string(readOut), "r11-2 note on pure cli legacy service") {
		t.Fatalf("1c14046 read after restart failed: err=%v out=%s", err, string(readOut))
	}
	if writeOut, err := runLegacy(cfgDir, "create", "--data-dir", dataDir, "--content", "r11-2 post-rollback write on restored 1c14046"); err != nil {
		t.Fatalf("1c14046 create after restart failed: err=%v out=%s", err, string(writeOut))
	}
}

// TestR11_3_InstallExclusiveRecoveryReachableAndVerifiesSystemID verifies R11-3:
// When ReadLocalIdentity returns ErrNeedsExclusiveRecovery:
//  1. install (without --upgrade) returns needs_input/phase=upgrade (both bound and unbound)
//     and modifies zero files.
//  2. install --upgrade (bound matching SystemID) reaches isolated recovery/upgrade, verifies
//     SystemID, upgrades the store, and updates desktop.State + shortcuts.
//  3. install --upgrade (bound mismatched SystemID) refuses BEFORE mutating storage.json,
//     desktop.State, or shortcuts, leaving the original state untouched.
//  4. install --upgrade (unbound) reaches isolated recovery/upgrade, discovers the authentic
//     SystemID, and saves a valid desktop.State + shortcuts.
func TestR11_3_InstallExclusiveRecoveryReachableAndVerifiesSystemID(t *testing.T) {
	newExe := os.Getenv("OWNWARD_CURRENT_RELEASE_EXE")
	if newExe == "" {
		t.Skip("set OWNWARD_CURRENT_RELEASE_EXE to test desktop installAt exclusive recovery")
	}
	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}
	ctx := context.Background()

	seedFormat5Store := func(t *testing.T) (string, string, string) {
		t.Helper()
		dataDir := filepath.Join(t.TempDir(), "r11-3-store")
		r, _ := openTestRuntimeForCmd(t, dataDir)
		sysID := r.UserControl().SystemID()
		storeID := r.Streaming().Store.StoreID()
		_ = r.Close()
		db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(dataDir, "stores", storeID, "ownward.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT OR REPLACE INTO generations(id,space,state) VALUES('gen-prev','emb_79f072bf21c0c0f5226fa4fe6f1946a5','active'); INSERT OR REPLACE INTO derived_state(singleton,generation,epoch) VALUES(1,'gen-prev',1); INSERT OR REPLACE INTO store_compat(key,value) VALUES('derived_state_mode','populated'); PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()
		return dataDir, sysID, storeID
	}

	withExclusiveRecoveryFirstRead := func(t *testing.T) {
		t.Helper()
		orig := readLocalIdentityFunc
		t.Cleanup(func() { readLocalIdentityFunc = orig })
		readLocalIdentityFunc = func(c context.Context, dataDir string) (contract.ControlState, error) {
			return contract.ControlState{}, boundedstore.ErrNeedsExclusiveRecovery
		}
	}

	makePaths := func(t *testing.T) desktop.Paths {
		t.Helper()
		base := t.TempDir()
		t.Setenv("APPDATA", base)
		t.Setenv("XDG_CONFIG_HOME", base)
		t.Setenv("OWNWARD_DATA_DIR", "")
		if runtime.GOOS == "darwin" {
			t.Setenv("HOME", base)
		}
		return desktop.Paths{
			Root:     filepath.Join(base, "program"),
			State:    filepath.Join(base, "state", "desktop.json"),
			Programs: filepath.Join(base, "programs"),
			Desktop:  filepath.Join(base, "desktop"),
		}
	}

	t.Run("NeedsUpgradePromptWithoutFlag_BoundAndUnbound", func(t *testing.T) {
		dataDir, sysID, _ := seedFormat5Store(t)
		withExclusiveRecoveryFirstRead(t)

		// Unbound without --upgrade -> needs_input / phase=upgrade (NOT select_data!).
		pUnbound := makePaths(t)
		var out1 bytes.Buffer
		if err := installAt(ctx, []string{"--data-dir", dataDir}, &out1, io.Discard, newExe, pUnbound); err != nil {
			t.Fatalf("unbound installAt without --upgrade returned error: %v", err)
		}
		var res1 entryResult
		if err := json.Unmarshal(out1.Bytes(), &res1); err != nil || res1.Status != "needs_input" || res1.Phase != "upgrade" || !res1.ChangesFormat {
			t.Fatalf("R11-3 unbound expected needs_input/upgrade, got err=%v raw=%s", err, out1.String())
		}
		if _, err := os.Lstat(pUnbound.State); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unbound installAt created state before --upgrade: %v", err)
		}

		// Bound without --upgrade -> needs_input / phase=upgrade (NOT "资料暂不可用"!).
		pBound := makePaths(t)
		origState := desktop.State{
			Revision:   3,
			Release:    "old-rel",
			Executable: newExe,
			Binding:    &desktop.Binding{System: sysID, Data: dataDir},
		}
		if err := desktop.Save(pBound.State, origState); err != nil {
			t.Fatal(err)
		}
		var out2 bytes.Buffer
		if err := installAt(ctx, []string{"--data-dir", dataDir}, &out2, io.Discard, newExe, pBound); err != nil {
			t.Fatalf("bound installAt without --upgrade returned error: %v", err)
		}
		var res2 entryResult
		if err := json.Unmarshal(out2.Bytes(), &res2); err != nil || res2.Status != "needs_input" || res2.Phase != "upgrade" || !res2.ChangesFormat {
			t.Fatalf("R11-3 bound expected needs_input/upgrade, got err=%v raw=%s", err, out2.String())
		}
		afterState, err := desktop.Load(pBound.State)
		if err != nil || afterState.Revision != 3 || afterState.Release != "old-rel" {
			t.Fatalf("bound installAt modified desktop.State without --upgrade: %+v err=%v", afterState, err)
		}
	})

	t.Run("BoundMatchingSystemIDUpgradesAndUpdatesEntries", func(t *testing.T) {
		dataDir, sysID, _ := seedFormat5Store(t)
		withExclusiveRecoveryFirstRead(t)
		p := makePaths(t)
		if err := desktop.Save(p.State, desktop.State{
			Revision:   2,
			Release:    "old-rel",
			Executable: newExe,
			Binding:    &desktop.Binding{System: sysID, Data: dataDir},
		}); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		if err := installAt(ctx, []string{"--upgrade", "--data-dir", dataDir}, &out, &diag, newExe, p); err != nil {
			t.Fatalf("R11-3 bound matching --upgrade failed: %v\nout=%s\ndiag=%s", err, out.String(), diag.String())
		}
		if cur, rErr := readSharedMCPDescriptor(filepath.Join(dataDir, "runtime", "mcp-service.json")); rErr == nil {
			defer shutdownSharedMCP(context.Background(), cur)
		}
		st, err := desktop.Load(p.State)
		if err != nil || st.Revision != 3 || st.Binding == nil || st.Binding.System != sysID {
			t.Fatalf("R11-3 desktop.State not properly updated: st=%+v err=%v", st, err)
		}
		insAfter, err := boundedstore.InspectDeployment(ctx, dataDir)
		if err != nil || insAfter.SQLiteFormat != boundedstore.CurrentSQLiteFormat || insAfter.HasUpgradeJournal {
			t.Fatalf("R11-3 expected finalized format-%d store, got ins=%+v err=%v", boundedstore.CurrentSQLiteFormat, insAfter, err)
		}
	})

	t.Run("BoundMismatchedSystemIDRefusesBeforeMutatingEntries", func(t *testing.T) {
		dataDir, _, origStoreID := seedFormat5Store(t)
		withExclusiveRecoveryFirstRead(t)
		p := makePaths(t)
		origState := desktop.State{
			Revision:   5,
			Release:    "old-bound-rel",
			Executable: newExe,
			Binding:    &desktop.Binding{System: "ow_mismatched_system_binding", Data: dataDir},
		}
		if err := desktop.Save(p.State, origState); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		err := installAt(ctx, []string{"--upgrade", "--data-dir", dataDir}, &out, &diag, newExe, p)
		if err == nil || !strings.Contains(err.Error(), "身份") {
			t.Fatalf("R11-3 expected SystemID mismatch refusal, got err=%v out=%s diag=%s", err, out.String(), diag.String())
		}
		afterState, lErr := desktop.Load(p.State)
		if lErr != nil || afterState.Revision != 5 || afterState.Release != "old-bound-rel" || afterState.Binding.System != "ow_mismatched_system_binding" {
			t.Fatalf("R11-3 mismatched upgrade mutated desktop.State: %+v err=%v", afterState, lErr)
		}
		if _, sErr := os.Lstat(desktopLauncherPath(p.Programs, false)); !errors.Is(sErr, os.ErrNotExist) {
			t.Fatalf("R11-3 mismatched upgrade created shortcuts despite mismatch: %v", sErr)
		}
		insAfter, iErr := boundedstore.InspectDeployment(ctx, dataDir)
		if iErr != nil || insAfter.StoreID != origStoreID || insAfter.SQLiteFormat != 5 || insAfter.HasUpgradeJournal {
			t.Fatalf("R11-3 mismatched upgrade did not cleanly preserve original store: ins=%+v err=%v", insAfter, iErr)
		}
	})

	t.Run("UnboundDiscoversSystemIDAndCompletesInstall", func(t *testing.T) {
		dataDir, sysID, _ := seedFormat5Store(t)
		withExclusiveRecoveryFirstRead(t)
		p := makePaths(t)
		var out, diag bytes.Buffer
		if err := installAt(ctx, []string{"--upgrade", "--data-dir", dataDir}, &out, &diag, newExe, p); err != nil {
			t.Fatalf("R11-3 unbound --upgrade failed: %v\nout=%s\ndiag=%s", err, out.String(), diag.String())
		}
		if cur, rErr := readSharedMCPDescriptor(filepath.Join(dataDir, "runtime", "mcp-service.json")); rErr == nil {
			defer shutdownSharedMCP(context.Background(), cur)
		}
		st, err := desktop.Load(p.State)
		if err != nil || st.Binding == nil || st.Binding.System != sysID || !sameDataDirectory(st.Binding.Data, dataDir) {
			t.Fatalf("R11-3 unbound --upgrade did not save valid discovered SystemID=%q: st=%+v err=%v", sysID, st, err)
		}
	})
}

// TestR11_4_ManagedServiceResumedRollbackReportsRolledBackStatus verifies R11-4:
// When `service-install --upgrade` resumes an interrupted managed rollback, the
// top-level JSON status MUST be "rolled_back" (never hardcoded "upgraded") and
// must omit "legacy_client_guide".
func TestR11_4_ManagedServiceResumedRollbackReportsRolledBackStatus(t *testing.T) {
	ctx := context.Background()
	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundleDir)
	if err != nil {
		t.Fatal(err)
	}
	dc, err := assembly.CurrentDataContract(assembly.Collaborative)
	if err != nil {
		t.Fatal(err)
	}

	svcRoot := filepath.Join(t.TempDir(), "r11-4-managed")
	dataDir := filepath.Join(svcRoot, "data")
	rInit, _ := openTestRuntimeForCmd(t, dataDir)
	sysID := rInit.UserControl().SystemID()
	srcID := rInit.Streaming().Store.StoreID()
	_ = rInit.Close()

	oldComp := "1111111111111111111111111111111111111111111111111111111111111111"
	oldExe := `C:\Ownward\r11-4-v1\ownward.exe`
	id, err := remote.NewIdentity("https://127.0.0.1:4443", oldComp)
	if err != nil {
		t.Fatal(err)
	}
	id.Location.SystemID = sysID
	id.Location.Compatibility = dc.CompatibilityDigest()
	originCfg := installation{
		Root:     svcRoot,
		DataDir:  dataDir,
		Listen:   "127.0.0.1:4443",
		Name:     "OwnwardR11_4",
		Location: id.Location,
	}
	originBytes, err := json.Marshal(originCfg)
	if err != nil {
		t.Fatal(err)
	}
	activeCfg := originCfg
	activeCfg.Location.Composition = verified.Composition
	activeID := id
	activeID.Location = activeCfg.Location
	if err := saveManagedInstallationConfig(activeCfg, activeID); err != nil {
		t.Fatal(err)
	}

	j := boundedstore.UpgradeJournal{
		Schema:              boundedstore.UpgradeJournalSchema,
		ID:                  "cccccccccccccccccccccccccccccccccccccccccccccccc",
		Mode:                boundedstore.UpgradeModeExclusiveLegacy,
		Phase:               boundedstore.UpgradePhaseRollingBack,
		SourceID:            srcID,
		TargetID:            srcID,
		RollbackTargetID:    srcID,
		SourceComposition:   oldComp,
		TargetComposition:   verified.Composition,
		SourceContract:      dc,
		TargetContract:      dc,
		RollbackSourceState: boundedstore.RollbackStateRetained,
		EntryState:          boundedstore.EntryStateUpdated,
		Copies: []boundedstore.UpgradeCopy{
			{ID: srcID, Role: boundedstore.CopyRoleSourceRetained, State: boundedstore.CopyStateActive},
		},
		Activation: boundedstore.UpgradeActivation{
			Kind:              "managed_service",
			WasServiceRunning: true,
			OldExecutable:     oldExe,
			ServiceRoot:       svcRoot,
			OldServiceConfig:  json.RawMessage(originBytes),
		},
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := boundedstore.WriteUpgradeJournal(dataDir, j); err != nil {
		t.Fatal(err)
	}

	origHooks := defaultManagedOSHooksFunc
	origBundle := serviceInstallVectorBundleFunc
	t.Cleanup(func() {
		defaultManagedOSHooksFunc = origHooks
		serviceInstallVectorBundleFunc = origBundle
	})
	serviceInstallVectorBundleFunc = func() (string, error) { return bundleDir, nil }
	var restartedExe string
	defaultManagedOSHooksFunc = func() managedOSHooks {
		return managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: false, Executable: oldExe}, nil
			},
			stop:      func(s installation) error { return nil },
			configure: func(s installation, exe string) error { return nil },
			upgrade: func(s installation, exe string) error {
				restartedExe = exe
				return nil
			},
		}
	}

	var stdout, stderr bytes.Buffer
	if err := runAccessCommand(ctx, []string{
		"service-install",
		"--data-dir", svcRoot,
		"--endpoint", "https://127.0.0.1:4443",
		"--listen", "127.0.0.1:4443",
		"--name", "OwnwardR11_4",
		"--upgrade",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("R11-4 runAccessCommand failed: %v\nstderr=%s", err, stderr.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		t.Fatalf("parse runAccessCommand JSON failed: %v\nout=%s", err, stdout.String())
	}
	if resp["status"] != "rolled_back" {
		t.Fatalf("R11-4 top-level status = %v, want \"rolled_back\"; full=%s", resp["status"], stdout.String())
	}
	if _, hasGuide := resp["legacy_client_guide"]; hasGuide {
		t.Fatalf("R11-4 unexpected legacy_client_guide on rolled_back response: %s", stdout.String())
	}
	if restartedExe != oldExe {
		t.Fatalf("R11-4 expected oldExe %q restarted, got %q", oldExe, restartedExe)
	}
	restoredCfg, _, err := loadInstallation(svcRoot)
	if err != nil || restoredCfg.Location.Composition != oldComp {
		t.Fatalf("R11-4 vault config not restored to oldComp: cfg=%+v err=%v", restoredCfg, err)
	}
	if _, err := os.Stat(boundedstore.UpgradeJournalPath(dataDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("R11-4 upgrade.json survived resumed rollback: %v", err)
	}
}

// TestR12_2_ManagedServiceDurablyLogsBeforeStopAndRecoversOnCancel verifies R12-2
// on the managed service sibling path (`service_install.go`):
//  1. Both Regime A (format 5->6) AND compatible handover durably write upgrade.json /
//     handover.json (with Kind="managed_service", ServiceRoot, OldExecutable,
//     WasServiceRunning, OldServiceConfig) STRICTLY BEFORE hooks.stop is called!
//  2. If the upgrade aborts right after hooks.stop (simulating process exit),
//     detectManagedServiceRoot locates ServiceRoot from the journal and a fresh
//     cancel/rollback invocation restores vault config + restarts exact oldExe + clears journal!
func TestR12_2_ManagedServiceDurablyLogsBeforeStopAndRecoversOnCancel(t *testing.T) {
	ctx := context.Background()
	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "manifest.json")); err != nil {
		t.Skipf("本地向量包不可用，跳过: %v", err)
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundleDir)
	if err != nil {
		t.Fatal(err)
	}
	dc, err := assembly.CurrentDataContract(assembly.Collaborative)
	if err != nil {
		t.Fatal(err)
	}

	seedManaged := func(t *testing.T, format5 bool) (installation, remote.Identity, string) {
		t.Helper()
		svcRoot := filepath.Join(t.TempDir(), "r12-2-managed")
		dataDir := filepath.Join(svcRoot, "data")
		rInit, _ := openTestRuntimeForCmd(t, dataDir)
		sysID := rInit.UserControl().SystemID()
		srcID := rInit.Streaming().Store.StoreID()
		_ = rInit.Close()
		if format5 {
			db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(dataDir, "stores", srcID, "ownward.sqlite")))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT OR REPLACE INTO generations(id,space,state) VALUES('gen-prev','emb_79f072bf21c0c0f5226fa4fe6f1946a5','active'); INSERT OR REPLACE INTO derived_state(singleton,generation,epoch) VALUES(1,'gen-prev',1); INSERT OR REPLACE INTO store_compat(key,value) VALUES('derived_state_mode','populated'); PRAGMA wal_checkpoint(TRUNCATE);"); err != nil {
				_ = db.Close()
				t.Fatal(err)
			}
			_ = db.Close()
		}
		oldComp := "2222222222222222222222222222222222222222222222222222222222222222"
		id, err := remote.NewIdentity("https://127.0.0.1:4443", oldComp)
		if err != nil {
			t.Fatal(err)
		}
		id.Location.SystemID = sysID
		id.Location.Compatibility = dc.CompatibilityDigest()
		inst := installation{
			Root:     svcRoot,
			DataDir:  dataDir,
			Listen:   "127.0.0.1:4443",
			Name:     "OwnwardR12_2",
			Location: id.Location,
		}
		if err := saveManagedInstallationConfig(inst, id); err != nil {
			t.Fatal(err)
		}
		return inst, id, oldComp
	}

	t.Run("RegimeA_UpgradeJournalWrittenBeforeHooksStopAndRecoversOnFreshCancel", func(t *testing.T) {
		inst, id, oldComp := seedManaged(t, true)
		oldExe := `C:\Ownward\r12-2-old\ownward.exe`
		newExe := `C:\Ownward\r12-2-new\ownward.exe`

		var journalExistedAtStop bool
		var journalAtStop boundedstore.UpgradeJournal
		stopCalled := false
		// Simulate process abort right inside hooks.stop AFTER service is stopped (by making
		// restart fail on first attempt so journal stays preserved, mimicking hard crash right after stop!).
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: oldExe}, nil
			},
			stop: func(s installation) error {
				stopCalled = true
				j, jErr := boundedstore.ReadUpgradeJournal(inst.DataDir)
				journalExistedAtStop = jErr == nil
				journalAtStop = j
				return errors.New("simulated abort right after hooks.stop")
			},
			configure: func(s installation, exe string) error { return nil },
			upgrade: func(s installation, exe string) error {
				return errors.New("simulated process terminated before in-process recovery")
			},
		}
		if _, _, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundleDir, newExe, false, hooks, io.Discard); err == nil {
			t.Fatal("expected aborted upgrade error")
		}
		if !stopCalled || !journalExistedAtStop {
			t.Fatalf("R12-2 managed hooks.stop ran BEFORE upgrade.json was durably persisted! stopCalled=%v journalExisted=%v", stopCalled, journalExistedAtStop)
		}
		if journalAtStop.Activation.Kind != "managed_service" ||
			journalAtStop.Activation.ServiceRoot != inst.Root ||
			journalAtStop.Activation.OldExecutable != oldExe ||
			!journalAtStop.Activation.WasServiceRunning ||
			len(journalAtStop.Activation.OldServiceConfig) == 0 {
			t.Fatalf("R12-2 upgrade.json at stop lacked recovery facts: %+v", journalAtStop.Activation)
		}
		if gotRoot := detectManagedServiceRoot(ctx, inst.DataDir, nil); gotRoot != inst.Root {
			t.Fatalf("R12-2 detectManagedServiceRoot failed after post-stop crash: got %q want %q", gotRoot, inst.Root)
		}

		// Fresh process runs cancelManagedInstallation -> MUST restore exact oldExe and remove upgrade.json!
		var restartedExe string
		freshHooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: false, Executable: oldExe}, nil
			},
			stop:      func(s installation) error { return nil },
			configure: func(s installation, exe string) error { return nil },
			upgrade: func(s installation, exe string) error {
				restartedExe = exe
				return nil
			},
		}
		_, res, err := cancelManagedInstallation(ctx, inst, id, verified, bundleDir, freshHooks, io.Discard)
		if err != nil || res.Status != "cancelled" || !res.Finalized {
			t.Fatalf("R12-2 fresh cancelManagedInstallation failed: res=%+v err=%v", res, err)
		}
		if restartedExe != oldExe {
			t.Fatalf("R12-2 fresh cancel restarted %q, want %q", restartedExe, oldExe)
		}
		if reloaded, _, err := loadInstallation(inst.Root); err != nil || reloaded.Location.Composition != oldComp {
			t.Fatalf("R12-2 vault config not preserved/restored: cfg=%+v err=%v", reloaded, err)
		}
		if _, statErr := os.Stat(boundedstore.UpgradeJournalPath(inst.DataDir)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("upgrade.json survived fresh cancel recovery: %v", statErr)
		}
	})

	t.Run("CompatibleHandover_HandoverJournalWrittenBeforeHooksStop", func(t *testing.T) {
		inst, id, _ := seedManaged(t, false)
		oldExe := `C:\Ownward\r12-2-handover-old\ownward.exe`
		newExe := `C:\Ownward\r12-2-handover-new\ownward.exe`

		var handoverExistedAtStop bool
		var handoverAtStop boundedstore.HandoverJournal
		var restartedExe string
		hooks := managedOSHooks{
			inspect: func(s installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: oldExe}, nil
			},
			stop: func(s installation) error {
				h, hErr := boundedstore.ReadHandoverJournal(inst.DataDir)
				handoverExistedAtStop = hErr == nil
				handoverAtStop = h
				return errors.New("simulated stop error in managed handover")
			},
			configure: func(s installation, exe string) error { return nil },
			upgrade: func(s installation, exe string) error {
				restartedExe = exe
				return nil
			},
		}
		if _, _, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundleDir, newExe, false, hooks, io.Discard); err == nil {
			t.Fatal("expected stop error")
		}
		if !handoverExistedAtStop || handoverAtStop.Activation.OldExecutable != oldExe || handoverAtStop.Activation.ServiceRoot != inst.Root || !handoverAtStop.Activation.WasServiceRunning {
			t.Fatalf("R12-2 handover.json missing/incomplete before hooks.stop: existed=%v h=%+v", handoverExistedAtStop, handoverAtStop)
		}
		if restartedExe != oldExe {
			t.Fatalf("R12-2 handover stop error did not restart exact oldExe %q, got %q", oldExe, restartedExe)
		}
	})
}

func startRealReleaseProbeFixture(t *testing.T) (*localLiveServiceClient, *sharedMCPDescriptor, string, string, string) {
	t.Helper()
	exe := strings.TrimSpace(os.Getenv("OWNWARD_CURRENT_RELEASE_EXE"))
	if exe == "" {
		t.Skip("OWNWARD_CURRENT_RELEASE_EXE not set")
	}
	root := t.TempDir()
	data := filepath.Join(root, "data")
	t.Setenv("APPDATA", filepath.Join(root, "config"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	r, _ := openTestRuntimeForCmd(t, data)
	storeID := r.Streaming().Store.StoreID()
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	bundle, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundle)
	if err != nil {
		t.Fatal(err)
	}
	live := newLocalLiveServiceClient(data, verified.Composition, io.Discard, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, _, err := live.StartProbingService(ctx, exe); err != nil {
		t.Fatal(err)
	}
	d, err := readSharedMCPDescriptor(live.probingDescriptorPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_ = live.StopProbingService(cleanCtx)
		_ = live.StopUnmanaged(cleanCtx)
		_ = shutdownSharedMCP(cleanCtx, d)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if checkProcessLiveness(d.PID) == processLivenessDead {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
	return live, d, exe, storeID, verified.Composition
}

func TestR14_RealExeDescriptorLivenessAndIdempotentLifecycle(t *testing.T) {
	t.Run("R13_2_CancelledStopAndEnsurePreserveLiveDescriptor", func(t *testing.T) {
		for _, admitFirst := range []bool{false, true} {
			mode := "probe"
			if admitFirst {
				mode = "admitted"
			}
			t.Run(mode, func(t *testing.T) {
				live, d, exe, sid, comp := startRealReleaseProbeFixture(t)
				descPath := live.probingDescriptorPath()
				if admitFirst {
					if _, err := live.AdmitLive(context.Background(), "", sid, d.ServiceIdentity); err != nil {
						t.Fatal(err)
					}
					descPath = live.mainDescriptorPath()
				}
				cancelledCtx, cancel := context.WithCancel(context.Background())
				cancel()

				var stopErr error
				if admitFirst {
					stopErr = live.StopUnmanaged(cancelledCtx)
				} else {
					stopErr = live.StopProbingService(cancelledCtx)
				}
				if !errors.Is(stopErr, context.Canceled) {
					t.Fatalf("mode=%s expected context.Canceled from stop, got %v", mode, stopErr)
				}
				if _, statErr := os.Stat(descPath); statErr != nil {
					t.Fatalf("mode=%s cancelled stop erased live descriptor: %v", mode, statErr)
				}
				if _, probeErr := probeSharedMCPStatus(context.Background(), d); probeErr != nil {
					t.Fatalf("mode=%s process no longer answers fresh probe: %v", mode, probeErr)
				}
				if _, pErr := live.ProbeStatus(cancelledCtx); !errors.Is(pErr, context.Canceled) {
					t.Fatalf("mode=%s ProbeStatus(cancelled) did not return context.Canceled: %v", mode, pErr)
				}
				found, err := live.ProbeStatus(context.Background())
				if err != nil || !found.Alive || found.PID != d.PID {
					t.Fatalf("mode=%s fresh ProbeStatus failed to rediscover live service: st=%+v err=%v", mode, found, err)
				}
				if admitFirst {
					if _, eErr := ensureSharedMCPService(cancelledCtx, live.dataDir, probeExecutableVersion(context.Background(), exe), comp, io.Discard); !errors.Is(eErr, context.Canceled) {
						t.Fatalf("ensureSharedMCPService(cancelled) did not return context.Canceled: %v", eErr)
					}
					if _, statErr := os.Stat(descPath); statErr != nil {
						t.Fatalf("ensureSharedMCPService(cancelled) erased live mcp-service.json: %v", statErr)
					}
					// Also verify non-cancelled probe failure while PID is STILL alive returns descriptorUnknown
					// and preserves the descriptor instead of mistaking a transient probe error for process death.
					tempData := t.TempDir()
					tempDescPath := filepath.Join(tempData, "runtime", "mcp-service.json")
					brokenCopy := *d
					brokenCopy.BearerToken = "wrong-token-simulating-transient-probe-error"
					if err := atomicWriteSharedMCPDescriptor(tempDescPath, &brokenCopy); err != nil {
						t.Fatal(err)
					}
					tempLive := newLocalLiveServiceClient(tempData, comp, io.Discard, nil)
					if err := tempLive.StopUnmanaged(context.Background()); err == nil {
						t.Fatal("expected StopUnmanaged to fail closed when PID is alive but probe fails")
					}
					if _, statErr := os.Stat(tempDescPath); statErr != nil {
						t.Fatalf("StopUnmanaged erased descriptor while PID %d was still alive: %v", d.PID, statErr)
					}
					if _, pErr := tempLive.ProbeStatus(context.Background()); pErr == nil {
						t.Fatal("expected ProbeStatus to return error on unknown live PID state instead of Alive=false")
					}
				}

				// Now a real non-cancelled stop MUST cleanly shut down the process and remove the descriptor.
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer stopCancel()
				if admitFirst {
					if err := live.StopUnmanaged(stopCtx); err != nil {
						t.Fatalf("real StopUnmanaged failed: %v", err)
					}
				} else {
					if err := live.StopProbingService(stopCtx); err != nil {
						t.Fatalf("real StopProbingService failed: %v", err)
					}
				}
				if _, statErr := os.Stat(descPath); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("mode=%s descriptor still present after confirmed exit: %v", mode, statErr)
				}
				if liveness := checkProcessLiveness(d.PID); liveness != processLivenessDead {
					t.Fatalf("mode=%s expected process PID %d dead after stop, got liveness=%v", mode, d.PID, liveness)
				}
			})
		}
	})

	t.Run("R13_3_StartProbingAndRestartOldIdempotentlyReuseLiveProcess", func(t *testing.T) {
		live, d, exe, sid, _ := startRealReleaseProbeFixture(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		svcID2, pid2, err := live.StartProbingService(ctx, exe)
		if err != nil {
			t.Fatalf("second StartProbingService failed instead of idempotently reusing live probe: %v", err)
		}
		if svcID2 != d.ServiceIdentity || pid2 != d.PID {
			t.Fatalf("second StartProbingService did not reuse exact live probe: got (%q,%d) want (%q,%d)", svcID2, pid2, d.ServiceIdentity, d.PID)
		}
		if _, statErr := os.Stat(live.probingDescriptorPath()); statErr != nil {
			t.Fatalf("probing descriptor missing after idempotent StartProbingService: %v", statErr)
		}
		if _, probeErr := probeSharedMCPStatus(ctx, d); probeErr != nil {
			t.Fatalf("original probing process stopped answering: %v", probeErr)
		}
		found, err := live.ProbeStatus(ctx)
		if err != nil || !found.Alive || !found.Probing || found.PID != d.PID {
			t.Fatalf("ProbeStatus after idempotent StartProbingService unexpected: st=%+v err=%v", found, err)
		}

		// Promote to admitted, then verify RestartOldService with same running release
		// also idempotently reuses without deleting mcp-service.json or spawning a duplicate.
		if _, err := live.AdmitLive(ctx, "", sid, d.ServiceIdentity); err != nil {
			t.Fatal(err)
		}
		if err := live.RestartOldService(ctx, exe); err != nil {
			t.Fatalf("idempotent RestartOldService on matching live admitted service failed: %v", err)
		}
		curMain, err := readSharedMCPDescriptor(live.mainDescriptorPath())
		if err != nil || curMain.PID != d.PID || curMain.ServiceIdentity != d.ServiceIdentity {
			t.Fatalf("RestartOldService replaced live descriptor: cur=%+v err=%v", curMain, err)
		}
	})

	t.Run("R14_ManagedStopAndStartPreserveLiveDescriptorOnCancelAndHookFailure", func(t *testing.T) {
		live, d, exe, _, comp := startRealReleaseProbeFixture(t)
		flagPath := filepath.Join(live.dataDir, "runtime", serviceProbingFlagFile)
		if err := os.WriteFile(flagPath, []byte("probing\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		serviceRoot := t.TempDir()
		cfg := installation{Root: serviceRoot, DataDir: live.dataDir, Name: "ownward-r14-test", Listen: "127.0.0.1:0"}
		var upgradeHookCalls int
		hooks := managedOSHooks{
			stop: func(installation) error {
				return errors.New("injected SCM stop failure")
			},
			upgrade: func(installation, string) error {
				upgradeHookCalls++
				return nil
			},
		}
		managedLive := newManagedUpgradeLiveClient(cfg, cfg, remote.Identity{}, comp, exe, true, true, hooks, io.Discard)

		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := managedLive.StopProbingService(cancelledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("managed StopProbingService(cancelled) expected context.Canceled, got %v", err)
		}
		if _, err := os.Stat(managedLive.probingDescriptorPath()); err != nil {
			t.Fatalf("managed StopProbingService(cancelled) erased probing descriptor: %v", err)
		}
		if _, err := os.Stat(flagPath); err != nil {
			t.Fatalf("managed StopProbingService(cancelled) erased probing flag: %v", err)
		}

		if err := managedLive.StopProbingService(context.Background()); err == nil {
			t.Fatal("expected injected SCM stop failure")
		}
		if _, err := os.Stat(managedLive.probingDescriptorPath()); err != nil {
			t.Fatalf("managed StopProbingService hook error erased probing descriptor: %v", err)
		}
		if _, err := os.Stat(flagPath); err != nil {
			t.Fatalf("managed StopProbingService hook error erased probing flag: %v", err)
		}

		// Calling managed StartProbingService when matching target probe is ALREADY alive MUST reuse it without hooks.upgrade!
		svcID, pid, err := managedLive.StartProbingService(context.Background(), exe)
		if err != nil {
			t.Fatalf("managed StartProbingService failed to reuse live probe: %v", err)
		}
		if svcID != d.ServiceIdentity || pid != d.PID || upgradeHookCalls != 0 {
			t.Fatalf("managed StartProbingService did not idempotently reuse live probe: svc=%q pid=%d upgradeCalls=%d", svcID, pid, upgradeHookCalls)
		}
	})
}

func TestR15_EmptyReceiverUpgradeAndInstallPublishingResume(t *testing.T) {
	t.Run("R14_4_EmptyReceiverManagedUpgradeSwitchesServiceWithoutPollutingDataDir", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		bundle, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
		if err != nil {
			t.Fatal(err)
		}
		verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundle)
		if err != nil {
			t.Fatal(err)
		}
		dc, err := assembly.CurrentDataContract(assembly.Collaborative)
		if err != nil {
			t.Fatal(err)
		}
		oldComp := "2222222222222222222222222222222222222222222222222222222222222222"
		id, err := remote.NewIdentity("https://127.0.0.1:4443", oldComp)
		if err != nil {
			t.Fatal(err)
		}
		source, err := remote.NewIdentity("https://127.0.0.1:4444", oldComp)
		if err != nil {
			t.Fatal(err)
		}
		source.Location.SystemID = "ow_r15_receiver_system"
		id.Location.SystemID = source.Location.SystemID
		inst := installation{
			Root:     root,
			DataDir:  filepath.Join(root, "data"),
			Listen:   "127.0.0.1:4443",
			Name:     "r15-isolated-receiver",
			Location: id.Location,
			Source:   &source.Location,
		}
		if err := saveManagedInstallationConfig(inst, id); err != nil {
			t.Fatal(err)
		}
		stops, starts := 0, 0
		var upgradedExe string
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: "old.exe"}, nil
			},
			stop: func(installation) error {
				stops++
				return nil
			},
			upgrade: func(_ installation, exe string) error {
				starts++
				upgradedExe = exe
				return nil
			},
		}
		updated, result, upErr := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if upErr != nil {
			t.Fatalf("empty receiver upgrade failed: %v", upErr)
		}
		if !result.Finalized || stops != 1 || starts != 1 || upgradedExe != "new.exe" {
			t.Fatalf("R14-4 violated: expected real stop+start switch to new.exe, got res=%+v stops=%d starts=%d exe=%q", result, stops, starts, upgradedExe)
		}
		persisted, _, err := loadInstallation(root)
		if err != nil {
			t.Fatal(err)
		}
		if updated.Location.Composition != verified.Composition || persisted.Location.Composition != verified.Composition {
			t.Fatalf("R14-4 violated: persisted composition not updated: updated=%s persisted=%s want=%s", updated.Location.Composition, persisted.Location.Composition, verified.Composition)
		}
		if _, statErr := os.Stat(inst.DataDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("R14-4 violated: absent receiver DataDir was polluted: statErr=%v", statErr)
		}

		// Verify defense-in-depth shell check distinguishes empty runtime metadata from real user data.
		shellDir := filepath.Join(t.TempDir(), "shell")
		if err := os.MkdirAll(filepath.Join(shellDir, "runtime"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shellDir, "runtime", "upgrade.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := isAbsentOrEmptyRuntimeShell(shellDir); err != nil || !ok {
			t.Fatalf("expected runtime-only lock shell to be treated as empty destination: ok=%v err=%v", ok, err)
		}
		if err := os.WriteFile(filepath.Join(shellDir, "user-note.txt"), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := isAbsentOrEmptyRuntimeShell(shellDir); err != nil || ok {
			t.Fatalf("expected non-empty destination with user data to be rejected: ok=%v err=%v", ok, err)
		}
	})

	t.Run("R14_5_InstallResumesPublishingBetweenPointersAndEnforcesSystemID", func(t *testing.T) {
		exe := strings.TrimSpace(os.Getenv("OWNWARD_CURRENT_RELEASE_EXE"))
		if exe == "" {
			t.Skip("OWNWARD_CURRENT_RELEASE_EXE not set")
		}
		bundle, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
		if err != nil {
			t.Fatal(err)
		}
		makeInterruptedPublishingFixture := func(t *testing.T) (string, string, desktop.Paths) {
			t.Helper()
			ctx := context.Background()
			root := t.TempDir()
			data := filepath.Join(root, "data")
			r, _ := openTestRuntimeForCmd(t, data)
			sid := r.UserControl().SystemID()
			storeID := r.Streaming().Store.StoreID()
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(data, "stores", storeID, "ownward.sqlite")))
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec("INSERT OR REPLACE INTO generations(id,space,state) VALUES('gen-prev','emb_79f072bf21c0c0f5226fa4fe6f1946a5','active'); INSERT OR REPLACE INTO derived_state(singleton,generation,epoch) VALUES(1,'gen-prev',1); INSERT OR REPLACE INTO store_compat(key,value) VALUES('derived_state_mode','populated'); PRAGMA wal_checkpoint(TRUNCATE)")
			_ = db.Close()
			if err != nil {
				t.Fatal(err)
			}
			_, err = assembly.ExecuteUpgrade(ctx, assembly.UpgradeRequest{
				DataDir: data, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle,
				FaultHook: func(phase string) error {
					if phase == "publishing_between_pointers" {
						return errors.New("injected crash between pointer publications")
					}
					return nil
				},
			})
			if err == nil {
				t.Fatal("expected publishing_between_pointers fault")
			}
			j, err := boundedstore.ReadUpgradeJournal(data)
			if err != nil || j.Phase != boundedstore.UpgradePhasePublishing {
				t.Fatalf("invalid publishing crash fixture: err=%v phase=%s", err, j.Phase)
			}
			p := desktop.Paths{
				Root:     filepath.Join(root, "program"),
				State:    filepath.Join(root, "state", "desktop.json"),
				Programs: filepath.Join(root, "private-programs"),
				Desktop:  filepath.Join(root, "private-desktop"),
			}
			t.Setenv("APPDATA", filepath.Join(root, "config"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
			t.Setenv("OWNWARD_DATA_DIR", "")
			t.Cleanup(func() {
				if d, e := readSharedMCPDescriptor(filepath.Join(data, "runtime", "mcp-service.json")); e == nil {
					_ = stopSharedMCPDescriptor(context.Background(), filepath.Join(data, "runtime", "mcp-service.json"), 10*time.Second, false)
					_ = d
				}
			})
			return data, sid, p
		}

		t.Run("PromptUpgradeWithoutFlag", func(t *testing.T) {
			data, sid, p := makeInterruptedPublishingFixture(t)
			if err := desktop.Save(p.State, desktop.State{Revision: 1, Release: "source", Executable: exe, Binding: &desktop.Binding{System: sid, Data: data}}); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := installAt(context.Background(), []string{"--data-dir", data}, &out, io.Discard, exe, p); err != nil {
				t.Fatalf("expected needs_input upgrade prompt, got err=%v out=%s", err, out.String())
			}
			if !strings.Contains(out.String(), `"phase": "upgrade"`) && !strings.Contains(out.String(), `"phase":"upgrade"`) {
				t.Fatalf("expected upgrade prompt without --upgrade, got out=%s", out.String())
			}
		})

		t.Run("BoundMismatchedSystemIDRefusesBeforeFlippingPointer", func(t *testing.T) {
			data, _, p := makeInterruptedPublishingFixture(t)
			if err := desktop.Save(p.State, desktop.State{Revision: 1, Release: "source", Executable: exe, Binding: &desktop.Binding{System: "ow_wrong_bound_system", Data: data}}); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := installAt(context.Background(), []string{"--data-dir", data, "--upgrade"}, &out, io.Discard, exe, p); err == nil {
				t.Fatalf("expected mismatched bound SystemID refusal, got nil out=%s", out.String())
			}
			jAfter, err := boundedstore.ReadUpgradeJournal(data)
			if err != nil || jAfter.Phase != boundedstore.UpgradePhasePublishing {
				t.Fatalf("mismatched SystemID mutated publishing journal: err=%v phase=%s", err, jAfter.Phase)
			}
		})

		for _, bound := range []bool{false, true} {
			name := "UnboundResumeWithUpgrade"
			if bound {
				name = "BoundMatchingResumeWithUpgrade"
			}
			t.Run(name, func(t *testing.T) {
				data, sid, p := makeInterruptedPublishingFixture(t)
				if bound {
					if err := desktop.Save(p.State, desktop.State{Revision: 1, Release: "source", Executable: exe, Binding: &desktop.Binding{System: sid, Data: data}}); err != nil {
						t.Fatal(err)
					}
				}
				var out bytes.Buffer
				if err := installAt(context.Background(), []string{"--data-dir", data, "--upgrade"}, &out, io.Discard, exe, p); err != nil {
					t.Fatalf("bound=%v install --upgrade failed to resume publishing: err=%v out=%s", bound, err, out.String())
				}
				if strings.Contains(out.String(), "select_data") {
					t.Fatalf("bound=%v returned select_data instead of resuming publishing: %s", bound, out.String())
				}
				if _, jErr := boundedstore.ReadUpgradeJournal(data); !errors.Is(jErr, os.ErrNotExist) {
					t.Fatalf("bound=%v expected upgrade.json removed after resume commit, got err=%v", bound, jErr)
				}
				st, err := desktop.Load(p.State)
				if err != nil || st.Binding == nil || st.Binding.System != sid {
					t.Fatalf("bound=%v desktop.State missing verified SystemID %q: st=%+v err=%v", bound, sid, st, err)
				}
			})
		}
	})
}

func seedR16ReceiverFixture(t *testing.T, root string) (installation, remote.Identity, remote.Identity, composition.Verification, boundedstore.DataContract, string) {
	t.Helper()
	bundle, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
	if err != nil {
		t.Fatal(err)
	}
	verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundle)
	if err != nil {
		t.Fatal(err)
	}
	dc, err := assembly.CurrentDataContract(assembly.Collaborative)
	if err != nil {
		t.Fatal(err)
	}
	oldComp := strings.Repeat("2", 64)
	src, err := remote.NewIdentity("https://127.0.0.1:4444", oldComp)
	if err != nil {
		t.Fatal(err)
	}
	id, err := remote.NewIdentity("https://127.0.0.1:4443", oldComp)
	if err != nil {
		t.Fatal(err)
	}
	src.Location.SystemID = "ow_r16_receiver_system"
	id.Location.SystemID = src.Location.SystemID
	id.Location.Compatibility = dc.CompatibilityDigest()
	src.Location.Compatibility = dc.CompatibilityDigest()
	inst := installation{
		Root:     root,
		DataDir:  filepath.Join(root, "data"),
		Listen:   "127.0.0.1:4443",
		Name:     "r16-receiver",
		Location: id.Location,
		Source:   &src.Location,
	}
	if err := saveManagedInstallationConfig(inst, id); err != nil {
		t.Fatal(err)
	}
	return inst, id, src, verified, dc, bundle
}

func TestR16_ReceiverLifecycleHandoffAndFrozenBackupRestore(t *testing.T) {
	if childRoot := os.Getenv("OWNWARD_R16_EMPTY_RECEIVER_CRASH_CHILD"); childRoot != "" {
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, childRoot)
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: "old.exe"}, nil
			},
			stop: func(installation) error {
				return os.WriteFile(filepath.Join(childRoot, "os-state.json"), []byte(`{"exe":"old.exe","running":false}`), 0o600)
			},
			upgrade: func(installation, string) error {
				os.Exit(86)
				return nil
			},
		}
		_, _, err := upgradeManagedInstallation(context.Background(), inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		t.Fatalf("child crash point not reached: %v", err)
	}

	t.Run("R15_1_EmptyReceiverCrashPreservesDurableJournalAndRecovers", func(t *testing.T) {
		for _, action := range []string{"retry", "rollback"} {
			t.Run(action, func(t *testing.T) {
				root := t.TempDir()
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				child := exec.Command(exe, "-test.run=^TestR16_ReceiverLifecycleHandoffAndFrozenBackupRestore$", "-test.v")
				child.Env = append(os.Environ(), "OWNWARD_R16_EMPTY_RECEIVER_CRASH_CHILD="+root, "TEMP="+root, "TMP="+root)
				out, err := child.CombinedOutput()
				if err == nil || child.ProcessState.ExitCode() != 86 {
					t.Fatalf("unexpected child exit: err=%v out=%s", err, out)
				}

				persisted, persistedID, err := loadInstallation(root)
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
				if err != nil {
					t.Fatal(err)
				}
				verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundle)
				if err != nil {
					t.Fatal(err)
				}
				dc, err := assembly.CurrentDataContract(assembly.Collaborative)
				if err != nil {
					t.Fatal(err)
				}
				if !hasExistingManagedServiceUpgradeJournal(root) {
					t.Fatal("R15-1 violated: durable service-upgrade.json missing after mid-upgrade crash")
				}
				if !managedInstallationNeedsUpgrade(persisted, verified, dc) {
					t.Fatal("R15-1 violated: public service-install retry predicate missed interrupted upgrade journal")
				}
				if _, statErr := os.Stat(persisted.DataDir); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("absent receiver DataDir polluted during crash: %v", statErr)
				}

				var switchedExe string
				hooks := managedOSHooks{
					inspect: func(installation) (managedServiceSnapshot, error) {
						return managedServiceSnapshot{Exists: true, WasRunning: false, Executable: "old.exe"}, nil
					},
					stop: func(installation) error { return nil },
					upgrade: func(_ installation, exe string) error {
						switchedExe = exe
						return nil
					},
				}
				if action == "retry" {
					updated, res, upErr := upgradeManagedInstallation(context.Background(), persisted, persistedID, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
					if upErr != nil || !res.Finalized || switchedExe != "new.exe" || updated.Location.Composition != verified.Composition {
						t.Fatalf("forward retry failed: err=%v res=%+v exe=%q comp=%s", upErr, res, switchedExe, updated.Location.Composition)
					}
				} else {
					restored, res, rbErr := rollbackManagedInstallation(context.Background(), persisted, persistedID, verified, dc, bundle, hooks, io.Discard)
					if rbErr != nil || !res.Finalized || switchedExe != "old.exe" || restored.Location.Composition != strings.Repeat("2", 64) {
						t.Fatalf("rollback failed: err=%v res=%+v exe=%q comp=%s", rbErr, res, switchedExe, restored.Location.Composition)
					}
				}
				if hasExistingManagedServiceUpgradeJournal(root) {
					t.Fatal("service-upgrade.json leaked after recovery completion")
				}
				if _, statErr := os.Stat(persisted.DataDir); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("DataDir created during %s: %v", action, statErr)
				}
			})
		}
	})

	t.Run("R15_3_EmptyReceiverUpgradeRefusesPendingActivationPermit", func(t *testing.T) {
		ctx := context.Background()
		inst, id, src, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		pending := receiverState{ID: "r16-pending-transfer", Snapshot: strings.Repeat("a", 64), Status: "ready"}
		host := &serviceHost{settings: inst, identity: id, receiver: pending}
		if err := host.saveReceiver(); err != nil {
			t.Fatal(err)
		}
		stops, starts := 0, 0
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: "old.exe"}, nil
			},
			stop:    func(installation) error { stops++; return nil },
			upgrade: func(installation, string) error { starts++; return nil },
		}
		if _, _, err := upgradeManagedInstallation(ctx, inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard); err == nil {
			t.Fatal("R15-3 violated: expected upgrade refusal while pending receiver transfer exists")
		}
		if stops != 0 || starts != 0 {
			t.Fatalf("R15-3 violated: refused upgrade disrupted service (stops=%d starts=%d)", stops, starts)
		}
		persisted, _, err := loadInstallation(inst.Root)
		if err != nil || persisted.Location != inst.Location {
			t.Fatalf("R15-3 violated: refused upgrade altered Location: got %+v want %+v err=%v", persisted.Location, inst.Location, err)
		}
		_ = src
	})

	t.Run("R15_4_And_R15_5_ActiveRuntimeReconcilesReadyReceiptAndCleansTransferOnRetryAndForget", func(t *testing.T) {
		seedActiveTarget := func(t *testing.T, lockArchive bool) (*serviceHost, context.Context, remote.Identity, signedPermit, string, string, *os.File) {
			t.Helper()
			ctx := context.Background()
			root := t.TempDir()
			r, tok := openTestRuntimeForCmd(t, filepath.Join(root, "source"))
			t.Cleanup(func() { _ = r.Close() })
			owner := informationcontrol.Authenticate(ctx, tok)
			a, err := r.Product().Create(owner, contract.CreateInput{Content: "R16_SYNTHETIC_TRANSFER_PLAINTEXT"})
			if err != nil {
				t.Fatal(err)
			}
			src, err := remote.NewIdentity("https://127.0.0.1:4444", r.Composition().Composition)
			if err != nil {
				t.Fatal(err)
			}
			src.Location.SystemID = r.UserControl().SystemID()
			src.Location.Compatibility = r.DataContract().CompatibilityDigest()
			dst, err := remote.NewIdentity("https://127.0.0.1:4443", r.Composition().Composition)
			if err != nil {
				t.Fatal(err)
			}
			dst.Location.SystemID = src.Location.SystemID
			dst.Location.Compatibility = src.Location.Compatibility
			target := installation{Root: filepath.Join(root, "target"), DataDir: filepath.Join(root, "target", "data"), Listen: "127.0.0.1:4443", Location: dst.Location, Source: &src.Location}
			if err := saveManagedInstallationConfig(target, dst); err != nil {
				t.Fatal(err)
			}
			h, err := r.UserControl().PrepareHandoff(owner, "r16-handoff-operation-01", dst.Location)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.UserControl().DecideHandoff(owner, h.ID, h.Revision, true); err != nil {
				t.Fatal(err)
			}
			h, err = r.UserControl().FreezeHandoff(owner, h.ID, true)
			if err != nil {
				t.Fatal(err)
			}
			snapDir := filepath.Join(t.TempDir(), "snapshot")
			if err := os.MkdirAll(snapDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := r.ExportHandoff(snapDir); err != nil {
				t.Fatal(err)
			}
			transferDir, err := transferPath(target, h.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(transferDir, 0o700); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(transferDir, "received.zip")
			var buf bytes.Buffer
			if err := assembly.WriteHandoffArchive(snapDir, &buf); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(archive, buf.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(buf.Bytes())
			digest := hex.EncodeToString(sum[:])
			stage := filepath.Join(transferDir, "candidate")
			if _, err := assembly.StageHandoffForContract(archive, stage, r.DataContract()); err != nil {
				t.Fatal(err)
			}
			retired, err := r.UserControl().RetireHandoff(owner, h.ID, digest, h.Revision)
			if err != nil {
				t.Fatal(err)
			}
			sig, err := src.Sign(retired)
			if err != nil {
				t.Fatal(err)
			}
			permit := signedPermit{Handoff: retired, Signature: sig}
			if err := assembly.ActivateHandoff(stage, retired); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(stage, target.DataDir); err != nil {
				t.Fatal(err)
			}
			var lockFile *os.File
			if lockArchive {
				lockFile, err = os.Open(archive)
				if err != nil {
					t.Fatal(err)
				}
			}
			bundle, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
			if err != nil {
				if lockFile != nil {
					_ = lockFile.Close()
				}
				t.Fatal(err)
			}
			host := &serviceHost{settings: target, identity: dst, life: ctx, receiver: receiverState{ID: h.ID, Snapshot: digest, Status: "ready", Permit: &permit}}
			host.open = func() (*assembly.Runtime, error) {
				return assembly.Open(assembly.Request{DataDir: target.DataDir, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle})
			}
			if err := host.activateRuntime(); err != nil {
				if lockFile != nil {
					_ = lockFile.Close()
				}
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = host.runtime.Close() })
			if err := host.saveReceiver(); err != nil {
				if lockFile != nil {
					_ = lockFile.Close()
				}
				t.Fatal(err)
			}
			return host, owner, src, permit, archive, a.Information.ID, lockFile
		}

		sendActivate := func(t *testing.T, host *serviceHost, src remote.Identity, permit signedPermit) *httptest.ResponseRecorder {
			t.Helper()
			b, _ := json.Marshal(map[string]any{"id": permit.Handoff.ID, "permit": permit})
			req := httptest.NewRequest("POST", "https://receiver/remote/receive/activate", bytes.NewReader(b))
			cert, err := remote.Certificate(src.Location)
			if err != nil {
				t.Fatal(err)
			}
			req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
			w := httptest.NewRecorder()
			host.receive(w, req)
			return w
		}

		// R15-4: ready receipt + live active runtime reconciles without L3 deadlock!
		h1, _, src1, permit1, archive1, _, _ := seedActiveTarget(t, false)
		w1 := sendActivate(t, h1, src1, permit1)
		if w1.Code != 200 || h1.receiver.Status != "active" {
			t.Fatalf("R15-4 violated: expected 200/active, got code=%d status=%s body=%s", w1.Code, h1.receiver.Status, w1.Body.String())
		}
		if _, err := os.Stat(archive1); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected transfer archive removed on reconciled activate: %v", err)
		}

		// R15-5a: active receipt retry still cleans residual transfer archive synchronously!
		h2, _, src2, permit2, archive2, _, _ := seedActiveTarget(t, false)
		h2.receiver.Status = "active"
		if err := h2.saveReceiver(); err != nil {
			t.Fatal(err)
		}
		// Ensure transfer dir exists right before activate retry even if startup cleanup already ran.
		if err := os.MkdirAll(filepath.Dir(archive2), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(archive2, []byte("residual-after-active"), 0o600); err != nil {
			t.Fatal(err)
		}
		w2 := sendActivate(t, h2, src2, permit2)
		if w2.Code != 200 {
			t.Fatalf("R15-5 active retry failed: code=%d body=%s", w2.Code, w2.Body.String())
		}
		if _, err := os.Stat(archive2); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R15-5 violated: residual transfer archive survived active retry: %v", err)
		}

		// R15-5b: even without activate retry, forget cleanup MUST purge residual transfer archive BEFORE marking completed!
		h3, owner3, _, _, archive3, asset3, _ := seedActiveTarget(t, false)
		h3.receiver.Status = "active"
		if err := h3.saveReceiver(); err != nil {
			t.Fatal(err)
		}
		if _, err := h3.runtime.Management().Manage(owner3, contract.ManagementRequest{
			ID: "r16-forget-transfer", Operation: "forget", Targets: []contract.AssetVersion{{ID: asset3, Revision: 1}},
		}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		var rec contract.ManagementReceipt
		for time.Now().Before(deadline) {
			var err error
			rec, err = h3.runtime.Management().Receipt(owner3, "r16-forget-transfer")
			if err != nil {
				t.Fatal(err)
			}
			if rec.Status == "completed" {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if rec.Status != "completed" {
			t.Fatalf("expected forget to complete after cleaning residual transfer, got %s", rec.Status)
		}
		if _, err := os.Stat(archive3); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("R15-5 violated: forget completed while residual transfer archive remained: %v", err)
		}

		// R15-5c: if residual transfer archive cannot be deleted (locked open on Windows),
		// forget MUST NOT report completed until the archive is actually removed!
		if runtime.GOOS == "windows" {
			h4, owner4, _, _, archive4, asset4, lockFile := seedActiveTarget(t, true)
			h4.receiver.Status = "active"
			if err := h4.saveReceiver(); err != nil {
				_ = lockFile.Close()
				t.Fatal(err)
			}
			if _, err := h4.runtime.Management().Manage(owner4, contract.ManagementRequest{
				ID: "r16-forget-locked-transfer", Operation: "forget", Targets: []contract.AssetVersion{{ID: asset4, Revision: 1}},
			}); err != nil {
				_ = lockFile.Close()
				t.Fatal(err)
			}
			time.Sleep(350 * time.Millisecond)
			recLocked, err := h4.runtime.Management().Receipt(owner4, "r16-forget-locked-transfer")
			if err != nil {
				_ = lockFile.Close()
				t.Fatal(err)
			}
			if recLocked.Status == "completed" {
				_ = lockFile.Close()
				t.Fatal("R15-5 violated: forget reported completed while residual transfer archive could not be deleted")
			}
			_ = lockFile.Close()
			deadline4 := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline4) {
				recLocked, err = h4.runtime.Management().Receipt(owner4, "r16-forget-locked-transfer")
				if err != nil {
					t.Fatal(err)
				}
				if recLocked.Status == "completed" {
					break
				}
				time.Sleep(30 * time.Millisecond)
			}
			if recLocked.Status != "completed" {
				t.Fatalf("expected forget to complete after archive unlocked, got %s", recLocked.Status)
			}
			if _, err := os.Stat(archive4); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("residual transfer archive remained after forget completion: %v", err)
			}
		}
	})

	t.Run("R15_6_FrozenOrdinaryBackupRestoreAllowsRecoverOwnerWithoutResurrectingOldCreds", func(t *testing.T) {
		ctx := context.Background()
		r, tok := openTestRuntimeForCmd(t, filepath.Join(t.TempDir(), "source"))
		defer r.Close()
		owner := informationcontrol.Authenticate(ctx, tok)
		a, err := r.Product().Create(owner, contract.CreateInput{Content: "r16 frozen backup asset"})
		if err != nil {
			t.Fatal(err)
		}
		dst, err := remote.NewIdentity("https://127.0.0.1:4443", r.Composition().Composition)
		if err != nil {
			t.Fatal(err)
		}
		dst.Location.SystemID = r.UserControl().SystemID()
		h, err := r.UserControl().PrepareHandoff(owner, "r16-frozen-backup", dst.Location)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.UserControl().DecideHandoff(owner, h.ID, h.Revision, true); err != nil {
			t.Fatal(err)
		}
		if _, err := r.UserControl().FreezeHandoff(owner, h.ID, true); err != nil {
			t.Fatal(err)
		}

		archive := filepath.Join(t.TempDir(), "ordinary.zip")
		if err := r.Backup(archive); err != nil {
			t.Fatalf("ordinary backup while frozen failed: %v", err)
		}
		bundle, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
		if err != nil {
			t.Fatal(err)
		}
		restored, err := assembly.Open(assembly.Request{
			DataDir: filepath.Join(t.TempDir(), "restored"), RestoreBackup: archive,
			ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle,
		})
		if err != nil {
			t.Fatalf("ordinary restore failed: %v", err)
		}
		defer restored.Close()

		// Old credential MUST stay invalidated, transient handoff MUST be cleared, and RecoverOwner MUST succeed!
		if _, oldErr := restored.Product().ReadInformation(owner, a.Information.ID); oldErr == nil {
			t.Fatal("R15-6 violated: old credential resurrected on ordinary restore")
		}
		st := restored.UserControl().State()
		if st.Access != nil && st.Access.Handoff != nil {
			t.Fatalf("R15-6 violated: restored ordinary backup inherited origin handoff state %+v", st.Access.Handoff)
		}
		newTok, recErr := restored.UserControl().RecoverOwner()
		if recErr != nil {
			t.Fatalf("R15-6 violated: RecoverOwner blocked on restored ordinary backup: %v", recErr)
		}
		newOwner := informationcontrol.Authenticate(ctx, newTok)
		if _, err := restored.Product().Create(newOwner, contract.CreateInput{Content: "fresh post-restore note"}); err != nil {
			t.Fatalf("recovered owner could not write to restored library: %v", err)
		}
	})
}

func TestR17_AtomicJournalActivePermitAndReconciliation(t *testing.T) {
	t.Run("R16_1_WriteManagedServiceUpgradeJournalReplacesDurably", func(t *testing.T) {
		root := t.TempDir()
		j1 := managedServiceUpgradeJournal{
			Schema: managedServiceUpgradeJournalSchema, Phase: "switching",
			TargetComposition: strings.Repeat("a", 64), OldExecutable: "old.exe", NewExecutable: "new.exe",
			ServiceExists: true, WasRunning: true, OldServiceConfig: json.RawMessage(`{"root":"x"}`),
		}
		if err := writeManagedServiceUpgradeJournal(root, j1); err != nil {
			t.Fatal(err)
		}
		j2 := j1
		j2.Phase = "config_saved"
		if err := writeManagedServiceUpgradeJournal(root, j2); err != nil {
			t.Fatal(err)
		}
		got, err := readManagedServiceUpgradeJournal(root)
		if err != nil || got.Phase != "config_saved" || got.OldExecutable != "old.exe" {
			t.Fatalf("unexpected replaced journal: err=%v got=%+v", err, got)
		}
	})

	t.Run("R16_3_ActiveReceiverCompatibleUpgradePreservesIdempotentPermitAck", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		r, tok := openTestRuntimeForCmd(t, filepath.Join(root, "source"))
		defer r.Close()
		owner := informationcontrol.Authenticate(ctx, tok)
		if _, err := r.Product().Create(owner, contract.CreateInput{Content: "r17 active receiver content"}); err != nil {
			t.Fatal(err)
		}
		src, err := remote.NewIdentity("https://127.0.0.1:4444", r.Composition().Composition)
		if err != nil {
			t.Fatal(err)
		}
		src.Location.SystemID = r.UserControl().SystemID()
		src.Location.Compatibility = r.DataContract().CompatibilityDigest()

		oldComp := strings.Repeat("2", 64)
		dst, err := remote.NewIdentity("https://127.0.0.1:4443", oldComp)
		if err != nil {
			t.Fatal(err)
		}
		dst.Location.SystemID = src.Location.SystemID
		dst.Location.Compatibility = src.Location.Compatibility
		target := installation{Root: filepath.Join(root, "target"), DataDir: filepath.Join(root, "target", "data"), Listen: "127.0.0.1:4443", Name: "r17-active-receiver", Location: dst.Location, Source: &src.Location}
		if err := saveManagedInstallationConfig(target, dst); err != nil {
			t.Fatal(err)
		}
		if err := target.vault().Save(ownerRecoveryScope(target.DataDir), "owner-recovery", "r17-recovery-proof"); err != nil {
			t.Fatal(err)
		}

		h, err := r.UserControl().PrepareHandoff(owner, "r17-active-handoff-op-01", dst.Location)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.UserControl().DecideHandoff(owner, h.ID, h.Revision, true); err != nil {
			t.Fatal(err)
		}
		h, err = r.UserControl().FreezeHandoff(owner, h.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		snapDir := filepath.Join(t.TempDir(), "snap")
		if err := os.MkdirAll(snapDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := r.ExportHandoff(snapDir); err != nil {
			t.Fatal(err)
		}
		transferDir, err := transferPath(target, h.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(transferDir, 0o700); err != nil {
			t.Fatal(err)
		}
		archive := filepath.Join(transferDir, "received.zip")
		var buf bytes.Buffer
		if err := assembly.WriteHandoffArchive(snapDir, &buf); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(archive, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(buf.Bytes())
		digest := hex.EncodeToString(sum[:])
		stage := filepath.Join(transferDir, "candidate")
		if _, err := assembly.StageHandoffForContract(archive, stage, r.DataContract()); err != nil {
			t.Fatal(err)
		}
		retired, err := r.UserControl().RetireHandoff(owner, h.ID, digest, h.Revision)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := src.Sign(retired)
		if err != nil {
			t.Fatal(err)
		}
		permit := signedPermit{Handoff: retired, Signature: sig}
		if err := assembly.ActivateHandoff(stage, retired); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(stage, target.DataDir); err != nil {
			t.Fatal(err)
		}
		bundle, err := filepath.Abs(filepath.Join("..", "..", "bin", "embedding"))
		if err != nil {
			t.Fatal(err)
		}
		verified, err := assembly.PreflightSharedConnector(assembly.Collaborative, bundle)
		if err != nil {
			t.Fatal(err)
		}
		dc, err := assembly.CurrentDataContract(assembly.Collaborative)
		if err != nil {
			t.Fatal(err)
		}

		// Simulate compatible upgrade updating target.Location.Composition while keeping ServiceID/SystemID/Endpoint/Cert!
		updated := target
		updated.Location.Composition = verified.Composition
		updated.Location.Compatibility = dc.CompatibilityDigest()
		if err := saveManagedInstallationConfig(updated, dst); err != nil {
			t.Fatal(err)
		}
		rt, err := assembly.Open(assembly.Request{DataDir: updated.DataDir, ProductSemantics: assembly.Collaborative, VectorBundleDir: bundle})
		if err != nil {
			t.Fatal(err)
		}
		defer rt.Close()

		host := &serviceHost{
			settings: updated, identity: dst, life: ctx, runtime: rt,
			receiver: receiverState{ID: h.ID, Snapshot: digest, Status: "active", Permit: &permit},
		}
		sendPermit := func(p signedPermit) *httptest.ResponseRecorder {
			b, _ := json.Marshal(map[string]any{"id": p.Handoff.ID, "permit": p})
			req := httptest.NewRequest("POST", "https://receiver/remote/receive/activate", bytes.NewReader(b))
			cert, cErr := remote.Certificate(src.Location)
			if cErr != nil {
				t.Fatal(cErr)
			}
			req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
			w := httptest.NewRecorder()
			host.receive(w, req)
			return w
		}
		// 1. Original already-consumed permit MUST succeed with 200 / active!
		w := sendPermit(permit)
		if w.Code != 200 {
			t.Fatalf("R16-3 violated: consumed permit retry failed after compatible upgrade: code=%d body=%s", w.Code, w.Body.String())
		}
		// 2. A permit targeting a different unrelated composition MUST still be rejected with 409!
		badHandoff := retired
		badHandoff.Target.Composition = strings.Repeat("9", 64)
		badSig, err := src.Sign(badHandoff)
		if err != nil {
			t.Fatal(err)
		}
		wBad := sendPermit(signedPermit{Handoff: badHandoff, Signature: badSig})
		if wBad.Code != 409 {
			t.Fatalf("forged/unconsumed target composition permit should be rejected 409, got %d body=%s", wBad.Code, wBad.Body.String())
		}
	})

	t.Run("R16_4_StaleServiceJournalReconcilesForwardAndBlocksDataLessRollback", func(t *testing.T) {
		ctx := context.Background()

		// Case A: ready receiver with stale service-upgrade.json -> rollback refused (stops=0), forward cleans stale journal (stops=0)!
		instA, idA, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		oldJSONA, _ := json.Marshal(instA)
		updatedA := instA
		updatedA.Location.Composition = verified.Composition
		updatedA.Location.Compatibility = dc.CompatibilityDigest()
		if err := saveManagedInstallationConfig(updatedA, idA); err != nil {
			t.Fatal(err)
		}
		jA := managedServiceUpgradeJournal{
			Schema: managedServiceUpgradeJournalSchema, Phase: "config_saved",
			TargetComposition: verified.Composition, OldExecutable: "old.exe", NewExecutable: "new.exe",
			ServiceExists: true, WasRunning: true, OldServiceConfig: oldJSONA,
		}
		if err := writeManagedServiceUpgradeJournal(instA.Root, jA); err != nil {
			t.Fatal(err)
		}
		hostA := &serviceHost{settings: updatedA, receiver: receiverState{ID: "r17-ready-transfer-01", Snapshot: strings.Repeat("b", 64), Status: "ready"}}
		if err := hostA.saveReceiver(); err != nil {
			t.Fatal(err)
		}
		stopsA, startsA := 0, 0
		hooksA := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: "new.exe"}, nil
			},
			stop:    func(installation) error { stopsA++; return nil },
			upgrade: func(installation, string) error { startsA++; return nil },
		}
		if _, _, rbErr := rollbackDataLessManagedInstallation(ctx, updatedA, idA, hooksA); rbErr == nil {
			t.Fatal("R16-4 violated: rollback should refuse while ready receiver transfer exists")
		}
		if stopsA != 0 || startsA != 0 {
			t.Fatalf("R16-4 violated: refused rollback disrupted service: stops=%d starts=%d", stopsA, startsA)
		}
		resCfgA, resA, fwdErrA := upgradeManagedInstallation(ctx, updatedA, idA, verified, dc, bundle, "new.exe", false, hooksA, io.Discard)
		if fwdErrA != nil || !resA.Finalized || resCfgA.Location != updatedA.Location || stopsA != 0 || startsA != 0 {
			t.Fatalf("R16-4 forward reconciliation failed for ready receiver: err=%v res=%+v stops=%d starts=%d", fwdErrA, resA, stopsA, startsA)
		}
		if hasExistingManagedServiceUpgradeJournal(instA.Root) {
			t.Fatal("stale service-upgrade.json should be cleaned after forward reconciliation")
		}

		// Case B: active receiver with real store & business write + stale service-upgrade.json ->
		// rollback refused with zero disruption, forward cleanly removes stale journal!
		instB, idB, _, _, _, _ := seedR16ReceiverFixture(t, t.TempDir())
		oldJSONB, _ := json.Marshal(instB)
		updatedB := instB
		updatedB.Location.Composition = verified.Composition
		updatedB.Location.Compatibility = dc.CompatibilityDigest()
		if err := saveManagedInstallationConfig(updatedB, idB); err != nil {
			t.Fatal(err)
		}
		rB, tokB := openTestRuntimeForCmd(t, updatedB.DataDir)
		defer rB.Close()
		ownerB := informationcontrol.Authenticate(ctx, tokB)
		if _, err := rB.Product().Create(ownerB, contract.CreateInput{Content: "r17 post-activation business write"}); err != nil {
			t.Fatal(err)
		}
		hostB := &serviceHost{settings: updatedB, receiver: receiverState{ID: "r17-active-transfer-01", Snapshot: strings.Repeat("c", 64), Status: "active"}}
		if err := hostB.saveReceiver(); err != nil {
			t.Fatal(err)
		}
		jB := managedServiceUpgradeJournal{
			Schema: managedServiceUpgradeJournalSchema, Phase: "config_saved",
			TargetComposition: verified.Composition, OldExecutable: "old.exe", NewExecutable: "new.exe",
			ServiceExists: true, WasRunning: true, OldServiceConfig: oldJSONB,
		}
		if err := writeManagedServiceUpgradeJournal(instB.Root, jB); err != nil {
			t.Fatal(err)
		}
		stopsB, startsB := 0, 0
		hooksB := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: true, Executable: "new.exe"}, nil
			},
			stop:    func(installation) error { stopsB++; return nil },
			upgrade: func(installation, string) error { startsB++; return nil },
		}
		if _, _, rbErr := rollbackDataLessManagedInstallation(ctx, updatedB, idB, hooksB); rbErr == nil {
			t.Fatal("R16-4 violated: rollback bypassed active store and receiver check")
		}
		if stopsB != 0 || startsB != 0 {
			t.Fatalf("R16-4 violated: refused active-store rollback disrupted service: stops=%d starts=%d", stopsB, startsB)
		}
		resCfgB, resB, fwdErrB := upgradeManagedInstallation(ctx, updatedB, idB, verified, dc, bundle, "new.exe", false, hooksB, io.Discard)
		if fwdErrB != nil || !resB.Finalized || resCfgB.Location != updatedB.Location || stopsB != 0 || startsB != 0 {
			t.Fatalf("R16-4 forward reconciliation failed for active store: err=%v res=%+v stops=%d starts=%d", fwdErrB, resB, stopsB, startsB)
		}
		if hasExistingManagedServiceUpgradeJournal(instB.Root) {
			t.Fatal("stale service-upgrade.json should be cleaned after active-store forward reconciliation")
		}
	})
}

func TestR19_PartialServiceInstallRetryAndPreexistingStoppedBoundary(t *testing.T) {
	t.Run("R18_1_PublicRetryAfterPartialInstallCompletesStartAndPreservesRollbackGuard", func(t *testing.T) {
		ctx := context.Background()
		inst, _, _, _, _, bundle := seedR16ReceiverFixture(t, t.TempDir())
		sourceFile := filepath.Join(t.TempDir(), "source-public.json")
		if err := writePublic(sourceFile, *inst.Source); err != nil {
			t.Fatal(err)
		}
		currentExe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		exists, running := false, false
		exe := ""
		installs, starts, configures := 0, 0, 0
		failStart := true
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: exists, WasRunning: running, Executable: exe}, nil
			},
			stop: func(installation) error { running = false; return nil },
			install: func(installation) error {
				installs++
				exists = true
				exe = currentExe
				if failStart {
					running = false
					return errors.New("registered service but startup failed")
				}
				running = true
				return nil
			},
			upgrade: func(installation, string) error {
				starts++
				exists = true
				exe = currentExe
				running = true
				return nil
			},
			configure: func(installation, string) error {
				configures++
				exe = currentExe
				return nil
			},
		}
		oldHooks, oldBundle := defaultManagedOSHooksFunc, serviceInstallVectorBundleFunc
		defaultManagedOSHooksFunc = func() managedOSHooks { return hooks }
		serviceInstallVectorBundleFunc = func() (string, error) { return bundle, nil }
		t.Cleanup(func() {
			defaultManagedOSHooksFunc = oldHooks
			serviceInstallVectorBundleFunc = oldBundle
		})

		args := []string{
			"service-install", "--data-dir", inst.Root,
			"--endpoint", inst.Location.Endpoint, "--listen", inst.Listen,
			"--name", inst.Name, "--receive-from", sourceFile, "--upgrade",
		}
		var out1, out2 bytes.Buffer
		if err := runAccessCommand(ctx, args, &out1, io.Discard); err == nil {
			t.Fatal("expected first partial install startup failure")
		}
		if !hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatal("R18-1 violated: service-upgrade.json was deleted despite leftover partial SCM registration")
		}
		// Rollback while partial SCM registration still exists MUST fail closed and retain journal!
		rbArgs := []string{"service-install", "--data-dir", inst.Root, "--rollback"}
		if err := runAccessCommand(ctx, rbArgs, io.Discard, io.Discard); err == nil {
			t.Fatal("expected rollback refusal while partial SCM registration cannot be auto-removed")
		}
		if !hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatal("service-upgrade.json lost after refused rollback")
		}

		// Clear startup obstacle and retry identical public service-install --upgrade!
		failStart = false
		if err := runAccessCommand(ctx, args, &out2, io.Discard); err != nil {
			t.Fatalf("R18-1 retry failed: %v", err)
		}
		var result map[string]any
		if err := json.Unmarshal(out2.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result["status"] != "upgraded" || !running || configures != 0 || installs != 2 {
			t.Fatalf("R18-1 violated: status=%v running=%v installs=%d starts=%d configures=%d", result["status"], running, installs, starts, configures)
		}
		if hasExistingManagedServiceUpgradeJournal(inst.Root) {
			t.Fatal("service-upgrade.json leaked after successful retry")
		}
	})

	t.Run("PreexistingStoppedServiceRemainsStopped", func(t *testing.T) {
		inst, id, _, verified, dc, bundle := seedR16ReceiverFixture(t, t.TempDir())
		running := false
		configured := 0
		hooks := managedOSHooks{
			inspect: func(installation) (managedServiceSnapshot, error) {
				return managedServiceSnapshot{Exists: true, WasRunning: false, Executable: "old.exe"}, nil
			},
			stop:      func(installation) error { running = false; return nil },
			install:   func(installation) error { running = true; return nil },
			upgrade:   func(installation, string) error { running = true; return nil },
			configure: func(installation, string) error { configured++; return nil },
		}
		_, res, err := upgradeManagedInstallation(context.Background(), inst, id, verified, dc, bundle, "new.exe", false, hooks, io.Discard)
		if err != nil || !res.Finalized || running || configured != 1 {
			t.Fatalf("preexisting stopped service boundary regressed: err=%v res=%+v running=%v configured=%d", err, res, running, configured)
		}
	})
}
