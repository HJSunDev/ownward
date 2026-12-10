package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/mcpserver"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type hostFixture struct {
	control      *informationcontrol.Control
	product      *informationcontrol.Product
	kernel       *core.StreamingAssets
	store        *boundedstore.Store
	descriptor   *sharedMCPDescriptor
	controlToken string
	root         string
}

func wrapTestServiceHTTPHandler(service controlHTTPServer, bearerToken, controlToken string) http.Handler {
	base := service.HTTPHandler()
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == sharedMCPShutdownPath {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if service.HasPendingPurge(r.Context()) {
				http.Error(w, "物理擦除清理仍在进行中", http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			return
		}
		base.ServeHTTP(w, r)
	})
	authed := bearerTokenHandler(mux, bearerToken)
	expectedCtrl := []byte(controlToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "origin not supported", http.StatusForbidden)
			return
		}
		if isPrivilegedControlPath(r.URL.Path) {
			provided := []byte(r.Header.Get(controlTokenHeader))
			if len(expectedCtrl) == 0 || len(provided) != len(expectedCtrl) || subtle.ConstantTimeCompare(provided, expectedCtrl) != 1 {
				http.Error(w, "control token required", http.StatusForbidden)
				return
			}
			mux.ServeHTTP(w, r)
			return
		}
		authed.ServeHTTP(w, r)
	})
}

func newHostFixture(t *testing.T) hostFixture {
	t.Helper()
	ctx := context.Background()
	configuration := t.TempDir()
	t.Setenv("APPDATA", configuration)
	t.Setenv("XDG_CONFIG_HOME", configuration)
	root := filepath.Join(t.TempDir(), "data")
	scratch := filepath.Join(root, "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	initState := contract.ControlState{Schema: contract.ControlStateSchema, Revision: 1, ActiveComposition: "test", ActiveKernelGeneration: "test"}
	store, err := boundedstore.OpenDeployment(ctx, root, boundedstore.DeploymentOptions{
		Options: boundedstore.Options{Budget: budget},
		Initialize: func(ctx context.Context, s *boundedstore.Store, _ string) error {
			_, err := s.OpenControlAuthority(ctx, initState)
			return err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.OpenControlAuthority(ctx, initState)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	kernel := &core.StreamingAssets{Store: store, Budget: budget, Scratch: scratch, DiskBytes: 256 * resourcebudget.MiB}
	kernel.BindRelatedCleanup()
	c := informationcontrol.New(a)
	p := informationcontrol.NewProduct(kernel, c)
	t.Cleanup(func() {
		_ = kernel.Close()
		_ = store.Close()
	})
	const ctrlTok = "test-control-token-v1"
	const bearerTok = "transport-only-test-token"
	service := controlHTTPServer{
		server:       mcpserver.NewStreamingStorage(kernel, "test", scratch, budget, 256*resourcebudget.MiB),
		control:      c,
		product:      p,
		kernel:       kernel,
		generation:   func() uint64 { g, _ := store.OperationGeneration(context.Background()); return g },
		dataDir:      root,
		controlToken: ctrlTok,
	}
	httpServer := httptest.NewServer(wrapTestServiceHTTPHandler(service, bearerTok, ctrlTok))
	t.Cleanup(httpServer.Close)
	return hostFixture{
		control:      c,
		product:      p,
		kernel:       kernel,
		store:        store,
		descriptor:   &sharedMCPDescriptor{Endpoint: httpServer.URL, BearerToken: bearerTok},
		controlToken: ctrlTok,
		root:         root,
	}
}

func (f hostFixture) connect(t *testing.T, name string) (*mcp.ClientSession, *hostConnector) {
	t.Helper()
	ctx := context.Background()
	h, err := newHostConnector(ctx, f.descriptor, f.root)
	if err != nil {
		t.Fatal(err)
	}
	transport := &connectorTransport{base: bearerTransport{token: f.descriptor.BearerToken, base: http.DefaultTransport}}
	upstream := mcp.NewClient(&mcp.Implementation{Name: "connector-" + name}, nil)
	us, err := upstream.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             f.descriptor.Endpoint,
		HTTPClient:           &http.Client{Transport: transport},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = us.Close() })
	h.session = us
	scope, err := configureStreamingConnector(transport, us.InitializeResult(), filepath.Join(f.root, name))
	if err != nil || scope == nil {
		t.Fatalf("streaming connector scope not enabled: scope=%v err=%v", scope, err)
	}
	t.Cleanup(func() { _ = scope.Close() })
	h.streaming = scope
	h.bindStreamDelivery(scope)

	proxy := newConnectorServer("test", us.InitializeResult())
	for tool, err := range us.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		copyOfTool := connectorTool(tool)
		proxy.AddTool(&copyOfTool, func(callCtx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return h.call(callCtx, r, h.currentSession(us))
		})
	}
	serverRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	ioCtx, ioCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runConnectorIO(ioCtx, proxy, scope, serverRead, serverWrite) }()
	t.Cleanup(func() {
		ioCancel()
		_ = serverRead.Close()
		_ = serverWrite.Close()
		_ = clientRead.Close()
		_ = clientWrite.Close()
		<-done
	})
	client := mcp.NewClient(&mcp.Implementation{Name: name}, nil)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: clientRead, Writer: clientWrite}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, h
}

func hostCall(t *testing.T, s *mcp.ClientSession, name string, input any, wantSuccess bool) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: input})
	success := err == nil && result != nil && !result.IsError
	if success != wantSuccess {
		if result != nil {
			for _, c := range result.Content {
				if v, ok := c.(*mcp.TextContent); ok {
					t.Log(v.Text)
				}
			}
		}
		t.Fatalf("%s success=%v want=%v error=%v result=%#v", name, success, wantSuccess, err, result)
	}
	return result
}

func TestHostCheckBatchWaitingCost(t *testing.T) {
	f := newHostFixture(t)
	s, _ := f.connect(t, "cost-sample")
	refs := make([]string, 0, 32)
	for i := 0; i < 32; i++ {
		v := hostCall(t, s, "ownward_create", map[string]any{"content": fmt.Sprintf("资料%d。%s", i, strings.Repeat("用户信息。", 400))}, true)
		var created struct {
			Result contract.MutationResult `json:"result"`
		}
		if err := decodeTool(v, &created); err != nil {
			t.Fatal(err)
		}
		var read contract.InformationRead
		if err := decodeTool(hostCall(t, s, "ownward_read", map[string]string{"id": created.Result.Information.ID}, true), &read); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, read.Basis)
	}
	start := time.Now()
	for i := 0; i < 20; i++ {
		var checks struct {
			Results []contract.InformationCheck `json:"results"`
		}
		if err := decodeTool(hostCall(t, s, "ownward_check", map[string]any{"bases": refs}, true), &checks); err != nil {
			t.Fatal(err)
		}
		if len(checks.Results) != 32 {
			t.Fatal("遗漏核对")
		}
		for _, c := range checks.Results {
			if c.Status != "unchanged" {
				t.Fatal(c)
			}
		}
	}
	t.Logf("32项 MCP 批量核对，20轮平均 %.3f ms；没有外部模型调用", float64(time.Since(start).Microseconds())/20000)
}

func TestHostZeroControlKeyFirstConnectAndPrivilegeSeparation(t *testing.T) {
	f := newHostFixture(t)
	// Confirm zero mcp-control.json exists on disk during connector operation!
	if _, err := os.Stat(filepath.Join(f.root, "runtime", "mcp-control.json")); !os.IsNotExist(err) {
		t.Fatalf("expected zero mcp-control.json in zero-control-key fixture: %v", err)
	}

	session, h := f.connect(t, "zero-control-key-host")
	result := hostCall(t, session, "ownward_create", map[string]any{"content": "zero-control-key lifecycle fixture"}, true)
	var output struct {
		Result contract.MutationResult `json:"result"`
	}
	if err := decodeTool(result, &output); err != nil {
		t.Fatal(err)
	}
	aid := output.Result.Information.ID

	again, h2 := f.connect(t, "second-same-user-host")
	var readOut contract.InformationRead
	if err := decodeTool(hostCall(t, again, "ownward_read", map[string]any{"id": aid}, true), &readOut); err != nil {
		t.Fatal(err)
	}
	if h2.system == "" || h2.system != h.system {
		t.Fatalf("reconnect changed system identity: %q vs %q", h.system, h2.system)
	}
	hostCall(t, session, "ownward_check", map[string]any{"bases": []string{readOut.Basis}}, true)

	// Zero-control-key MCP client executes ownward_curate and ownward_purge directly over service Bearer auth!
	curateRes := hostCall(t, session, "ownward_curate", contract.CurateRequest{
		Action:  contract.CurateActionRemove,
		Targets: []contract.CurateTarget{{ID: aid, ExpectedRevision: 1}},
	}, true)
	var curOut contract.CurateResult
	if err := decodeTool(curateRes, &curOut); err != nil || curOut.ArchiveOp == "" {
		t.Fatalf("ownward_curate(remove) failed without control token: %+v %v", curOut, err)
	}
	hostCall(t, session, "ownward_curate", contract.CurateRequest{
		Action:    contract.CurateActionRestore,
		ArchiveOp: curOut.ArchiveOp,
	}, true)

	purgeRes := hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: aid, ExpectedRevision: 1}},
	}, true)
	var prgOut contract.PurgeReceipt
	if err := decodeTool(purgeRes, &prgOut); err != nil || strings.TrimSpace(prgOut.OperationID) == "" {
		t.Fatalf("ownward_purge failed without control token: %+v %v", prgOut, err)
	}
	hostCall(t, session, "ownward_read", map[string]any{"id": aid}, false)

	// Service bearer_token WITHOUT X-Ownward-Control-Token MUST receive 403 Forbidden on backup/maintain/rebuild/shutdown!
	for _, fullPath := range []string{
		controlPrefix + "backup",
		controlPrefix + "maintain",
		controlPrefix + "rebuild",
		sharedMCPShutdownPath,
	} {
		req, err := http.NewRequest(http.MethodPost, f.descriptor.Endpoint+fullPath, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+f.descriptor.BearerToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s accepted service bearer_token without control_token: status=%d", fullPath, resp.StatusCode)
		}
	}

	// Browser Origin header MUST be rejected with 403 Forbidden on ALL endpoints (even with valid tokens)!
	for _, fullPath := range []string{"/mcp", controlPrefix + "identity", sharedMCPShutdownPath} {
		req, err := http.NewRequest(http.MethodPost, f.descriptor.Endpoint+fullPath, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", "http://127.0.0.1:3000")
		req.Header.Set("Authorization", "Bearer "+f.descriptor.BearerToken)
		req.Header.Set(controlTokenHeader, f.controlToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s accepted browser Origin header: status=%d", fullPath, resp.StatusCode)
		}
	}
}

func TestHostConnectorStreamingPurgeBatchReplayAndCarriedForwardUpdate(t *testing.T) {
	f := newHostFixture(t)
	ctx := context.Background()
	session, _ := f.connect(t, "streaming-purge-host")

	// 1. Same-batch [A, B] replay after Purge(asset, A): B replays idempotently, A returns tombstone error with 0 resurrection!
	batchArgs := map[string]any{
		"client_operation_id": "batch-ab-replay-1",
		"items": []map[string]any{
			{"content": "同批目标 A 待彻底擦除"},
			{"content": "同批存活 B 正常幂等重放"},
		},
	}
	batch1 := hostCall(t, session, "ownward_create_batch", batchArgs, true)
	var bOut1 mcpserver.CreateBatchOutput
	if err := decodeTool(batch1, &bOut1); err != nil || len(bOut1.Results) != 2 || bOut1.Results[0].Result == nil || bOut1.Results[1].Result == nil {
		t.Fatalf("initial create_batch failed: %v %+v", err, bOut1)
	}
	idA := bOut1.Results[0].Result.Information.ID
	idB := bOut1.Results[1].Result.Information.ID

	var purgeBatchOut contract.PurgeReceipt
	if err := decodeTool(hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: idA, ExpectedRevision: 1}},
	}, true), &purgeBatchOut); err != nil || purgeBatchOut.OperationID == "" {
		t.Fatalf("purge idA failed: %v %+v", err, purgeBatchOut)
	}

	batch2 := hostCall(t, session, "ownward_create_batch", batchArgs, true)
	var bOut2 mcpserver.CreateBatchOutput
	if err := decodeTool(batch2, &bOut2); err != nil || len(bOut2.Results) != 2 {
		t.Fatalf("replay create_batch failed: %v %+v", err, bOut2)
	}
	if bOut2.Results[0].Result != nil || bOut2.Results[0].Error != boundedstore.ErrPurgedReplayMessage {
		t.Fatalf("expected item 0 tombstone replay error %q, got %+v", boundedstore.ErrPurgedReplayMessage, bOut2.Results[0])
	}
	if bOut2.Results[1].Result == nil || bOut2.Results[1].Result.Information.ID != idB {
		t.Fatalf("expected item 1 survivor %s on replay, got %+v", idB, bOut2.Results[1])
	}
	hostCall(t, session, "ownward_read", map[string]any{"id": idA}, false)

	// Single-item create replay after Purge(asset) MUST also fail with ErrPurgedReplayMessage and 0 resurrection!
	singleArgs := map[string]any{
		"client_operation_id": "single-s-replay-1",
		"content":             "单条创建重放防复活目标",
	}
	var sOut struct {
		Result contract.MutationResult `json:"result"`
	}
	if err := decodeTool(hostCall(t, session, "ownward_create", singleArgs, true), &sOut); err != nil {
		t.Fatal(err)
	}
	idS := sOut.Result.Information.ID
	hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: idS, ExpectedRevision: 1}},
	}, true)
	singleReplay := hostCall(t, session, "ownward_create", singleArgs, false)
	if raw := extractRawHostText(t, singleReplay); !strings.Contains(raw, boundedstore.ErrPurgedReplayMessage) {
		t.Fatalf("expected single replay error %q, got %s", boundedstore.ErrPurgedReplayMessage, raw)
	}
	hostCall(t, session, "ownward_read", map[string]any{"id": idS}, false)

	// 2. Carried-forward explicit_relations exemption on ownward_update when remote target R1 is archived and R2 is purged!
	var r1Out, r2Out, hOut struct {
		Result contract.MutationResult `json:"result"`
	}
	_ = decodeTool(hostCall(t, session, "ownward_create", map[string]any{"content": "远端将被归档 R1"}, true), &r1Out)
	_ = decodeTool(hostCall(t, session, "ownward_create", map[string]any{"content": "远端将被擦除 R2"}, true), &r2Out)
	existingRels := []domain.ExplicitRelation{
		{Type: "related_to", TargetID: r1Out.Result.Information.ID},
		{Type: "supports", TargetID: r2Out.Result.Information.ID},
	}
	_ = decodeTool(hostCall(t, session, "ownward_create", map[string]any{
		"content":            "持有远端关系的宿主资产 H v1",
		"explicit_relations": existingRels,
	}, true), &hOut)

	hostCall(t, session, "ownward_curate", contract.CurateRequest{
		Action:  contract.CurateActionRemove,
		Targets: []contract.CurateTarget{{ID: r1Out.Result.Information.ID, ExpectedRevision: 1}},
	}, true)
	hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: r2Out.Result.Information.ID, ExpectedRevision: 1}},
	}, true)

	// Both omitting explicit_relations AND passing identical carried-forward explicit_relations MUST succeed!
	hostCall(t, session, "ownward_update", map[string]any{
		"id":                 hOut.Result.Information.ID,
		"expected_revision":  1,
		"content":            "持有远端关系的宿主资产 H v2（显式原样传入关系）",
		"explicit_relations": existingRels,
	}, true)
	hostCall(t, session, "ownward_update", map[string]any{
		"id":                hOut.Result.Information.ID,
		"expected_revision": 2,
		"content":           "持有远端关系的宿主资产 H v3（省略关系自动结转）",
	}, true)
	// Adding a NEW relation to archived R1 MUST fail!
	hostCall(t, session, "ownward_update", map[string]any{
		"id":                idB,
		"expected_revision": 1,
		"content":           "试图新增指向已归档 R1 的关系",
		"explicit_relations": []domain.ExplicitRelation{
			{Type: "related_to", TargetID: r1Out.Result.Information.ID},
		},
	}, false)

	// 3. Rebuild MUST NOT resurrect purged assets, and ownward_purge(status) reaches completed!
	if _, err := f.kernel.Maintain(boundedstore.WithRebuildAccess(ctx), true); err != nil {
		t.Fatal(err)
	}
	hostCall(t, session, "ownward_read", map[string]any{"id": idA}, false)
	deadline := time.Now().Add(5 * time.Second)
	for {
		statusRes := hostCall(t, session, "ownward_purge", contract.PurgeRequest{
			Action:      contract.PurgeActionStatus,
			OperationID: purgeBatchOut.OperationID,
		}, true)
		var prg contract.PurgeReceipt
		if err := decodeTool(statusRes, &prg); err != nil {
			t.Fatal(err)
		}
		if prg.State == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected purge-batch-a completed, last=%+v", prg)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestHostSemanticSubmitExtraInputRequiresFreshBasisAndRejectsStaleQualifies(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	configuration := t.TempDir()
	t.Setenv("APPDATA", configuration)
	t.Setenv("XDG_CONFIG_HOME", configuration)
	root := filepath.Join(t.TempDir(), "data")
	scratch := filepath.Join(root, "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	vec := embedding.HashForTesting{Dimensions: 512}
	initState := contract.ControlState{Schema: contract.ControlStateSchema, Revision: 1, ActiveComposition: "test", ActiveKernelGeneration: "test"}
	store, err := boundedstore.OpenDeployment(ctx, root, boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget},
		VectorSpace: vec.Space().ID,
		Initialize: func(ctx context.Context, s *boundedstore.Store, _ string) error {
			if _, err := s.OpenControlAuthority(ctx, initState); err != nil {
				return err
			}
			return s.InitializeDeploymentSpace(ctx, vec.Space().ID)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.OpenControlAuthority(ctx, initState)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	kernel := &core.StreamingAssets{Store: store, Budget: budget, Scratch: scratch, DiskBytes: 256 * resourcebudget.MiB, Embedder: vec}
	kernel.BindRelatedCleanup()
	c := informationcontrol.New(a)
	p := informationcontrol.NewProduct(kernel, c)
	t.Cleanup(func() {
		_ = kernel.Close()
		_ = store.Close()
	})
	streamServer := mcpserver.NewStreamingStorage(kernel, "test", scratch, budget, 256*resourcebudget.MiB)
	service := controlHTTPServer{
		server:       streamServer,
		control:      c,
		product:      p,
		kernel:       kernel,
		generation:   func() uint64 { g, _ := store.OperationGeneration(context.Background()); return g },
		dataDir:      root,
		controlToken: "ctrl-major3",
	}
	httpServer := httptest.NewServer(wrapTestServiceHTTPHandler(service, "bearer-major3", "ctrl-major3"))
	t.Cleanup(httpServer.Close)
	descriptor := &sharedMCPDescriptor{Endpoint: httpServer.URL, BearerToken: "bearer-major3"}

	h, err := newHostConnector(ctx, descriptor, root)
	if err != nil {
		t.Fatal(err)
	}
	transport := &connectorTransport{base: bearerTransport{token: descriptor.BearerToken, base: http.DefaultTransport}}
	upstream, err := mcp.NewClient(&mcp.Implementation{Name: "connector"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: descriptor.Endpoint, HTTPClient: &http.Client{Transport: transport}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upstream.Close() })
	scope, err := configureStreamingConnector(transport, upstream.InitializeResult(), root)
	if err != nil || scope == nil {
		t.Fatalf("streaming connector scope not enabled: scope=%v err=%v", scope, err)
	}
	t.Cleanup(func() { _ = scope.Close() })
	h.streaming = scope
	h.bindStreamDelivery(scope)
	proxy := newConnectorServer("test", upstream.InitializeResult())
	for tool, tErr := range upstream.Tools(ctx, nil) {
		if tErr != nil {
			t.Fatal(tErr)
		}
		copyOfTool := connectorTool(tool)
		proxy.AddTool(&copyOfTool, func(callCtx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return h.call(callCtx, r, upstream)
		})
	}
	serverRead, clientWrite := io.Pipe()
	clientRead, serverWrite := io.Pipe()
	ioCtx, ioCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runConnectorIO(ioCtx, proxy, scope, serverRead, serverWrite) }()
	t.Cleanup(func() {
		ioCancel()
		_ = serverRead.Close()
		_ = serverWrite.Close()
		_ = clientRead.Close()
		_ = clientWrite.Close()
		<-done
	})

	client := mcp.NewClient(&mcp.Implementation{Name: "major3-host"}, nil)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: clientRead, Writer: clientWrite}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	createAsset := func(content string, rels []domain.ExplicitRelation) string {
		args := map[string]any{"content": content}
		if len(rels) > 0 {
			args["explicit_relations"] = rels
		}
		res := hostCall(t, session, "ownward_create", args, true)
		var out struct {
			Result contract.MutationResult `json:"result"`
		}
		if err := decodeTool(res, &out); err != nil {
			t.Fatal(err)
		}
		return out.Result.Information.ID
	}

	assetA := createAsset("星河项目主配置说明：参见补充端口记录", nil)
	var workOut mcpserver.SemanticWorkOutput
	if err := decodeTool(hostCall(t, session, "ownward_semantic_work", map[string]any{"asset_ids": []string{assetA}}, true), &workOut); err != nil || len(workOut.Work) != 1 {
		t.Fatalf("semantic_work A failed: %v %+v", err, workOut)
	}
	workID := workOut.Work[0].ID

	assetB := createAsset("星河数据库监听端口为 5432", nil)
	var readB1 mcpserver.ReadOutput
	if err := decodeTool(hostCall(t, session, "ownward_read", map[string]any{"id": assetB}, true), &readB1); err != nil || readB1.Basis == "" {
		t.Fatalf("read B1 failed: %v %+v", err, readB1)
	}

	_ = createAsset("端口更正：星河数据库监听端口已切换为 5433", []domain.ExplicitRelation{{Type: "qualifies", TargetID: assetB}})

	makeSubmission := func(ref semantics.CandidateReference) map[string]any {
		return map[string]any{
			"submission": semantics.Submission{
				Schema:      semantics.SubmissionSchema,
				WorkID:      workID,
				AssetID:     assetA,
				Revision:    1,
				InputAssets: []semantics.CandidateReference{ref},
				Capability:  semantics.Capability{ID: "test-cap", Version: "1"},
				Status:      semantics.SubmissionComplete,
				Analysis: semantics.Analysis{
					Summary: "星河配置关联补充记录",
					Relations: []semantics.Relation{
						{Type: "related_to", TargetID: assetB, Direction: "outgoing", Confidence: 0.9, Evidence: "参见补充端口记录"},
					},
				},
			},
		}
	}

	extractToolErr := func(res *mcp.CallToolResult) string {
		var sb strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		return sb.String()
	}

	r1 := hostCall(t, session, "ownward_semantic_submit", makeSubmission(semantics.CandidateReference{ID: assetB, Revision: 1}), false)
	if msg := extractToolErr(r1); !strings.Contains(msg, "basis") {
		t.Fatalf("expected missing-basis rejection, got: %s", msg)
	}

	r2 := hostCall(t, session, "ownward_semantic_submit", makeSubmission(semantics.CandidateReference{ID: assetB, Revision: 1, SourceEpoch: 2}), false)
	if msg := extractToolErr(r2); !strings.Contains(msg, "basis") {
		t.Fatalf("expected forged source_epoch without basis to be rejected, got: %s", msg)
	}

	r3 := hostCall(t, session, "ownward_semantic_submit", makeSubmission(semantics.CandidateReference{ID: assetB, Revision: 1, Basis: readB1.Basis}), false)
	if msg := extractToolErr(r3); !strings.Contains(msg, "更正") {
		t.Fatalf("expected stale basis after C qualifies B to be rejected on qualification change, got: %s", msg)
	}

	var stPending mcpserver.StatusOutput
	if err := decodeTool(hostCall(t, session, "ownward_status", map[string]any{"id": assetA}, true), &stPending); err != nil || stPending.Organization.Status == "ready" {
		t.Fatalf("stale submission unexpectedly marked A ready: %+v", stPending)
	}

	var readB2 mcpserver.ReadOutput
	if err := decodeTool(hostCall(t, session, "ownward_read", map[string]any{"id": assetB}, true), &readB2); err != nil || readB2.Basis == "" || readB2.Basis == readB1.Basis {
		t.Fatalf("re-read B2 did not produce updated basis: %v %+v", err, readB2)
	}
	submitOK := hostCall(t, session, "ownward_semantic_submit", makeSubmission(semantics.CandidateReference{ID: assetB, Revision: 1, Basis: readB2.Basis}), true)
	var subOut mcpserver.SemanticSubmitOutput
	if err := decodeTool(submitOK, &subOut); err != nil || subOut.Organization.Status != "ready" {
		t.Fatalf("expected fresh basis submission to reach ready, got err=%v out=%+v", err, subOut)
	}
}

func TestHostB1R2MCPSpanRedactSubBudgetOperationIDGateAndDaemonShutdownSerialization(t *testing.T) {
	f := newHostFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	session, _ := f.connect(t, "b1-r2-mcp-host")

	// 1. Standard MCP span_redact (including single-byte pattern) succeeds within 4 MiB request sub-budget;
	//    execute rejects operation_id and enforces client_operation_id replay + conflict detection!
	var created struct {
		Result contract.MutationResult `json:"result"`
	}
	if err := decodeTool(hostCall(t, session, "ownward_create", map[string]any{
		"content": "项目配置编号 8 与端口 1234 说明",
	}, true), &created); err != nil {
		t.Fatal(err)
	}
	aid := created.Result.Information.ID

	// Reject operation_id on action="execute" over standard MCP!
	hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action:      contract.PurgeActionExecute,
		OperationID: "query-only-id",
		Scope:       contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               aid,
			ExpectedRevision: 1,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "1234"}, Replacement: "[P]"}},
		}},
	}, false)

	spanReq := contract.PurgeRequest{
		Action:            contract.PurgeActionExecute,
		ClientOperationID: "mcp-span-r2-1",
		Scope:             contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               aid,
			ExpectedRevision: 1,
			Spans: []contract.PurgeSpan{
				{Selector: &domain.TextSelector{Prefix: "编号 ", Exact: "8", Suffix: " "}, Replacement: "[N]"},
				{Selector: &domain.TextSelector{Exact: "1234"}, Replacement: "[P]"},
			},
		}},
	}
	var spanRec1, spanRec2 contract.PurgeReceipt
	if err := decodeTool(hostCall(t, session, "ownward_purge", spanReq, true), &spanRec1); err != nil {
		t.Fatalf("standard MCP span_redact failed: %v", err)
	}
	if err := decodeTool(hostCall(t, session, "ownward_purge", spanReq, true), &spanRec2); err != nil || spanRec2.OperationID != spanRec1.OperationID {
		t.Fatalf("standard MCP span_redact client_operation_id replay mismatch: %+v vs %+v err=%v", spanRec2, spanRec1, err)
	}
	// Mismatched spans with same client_operation_id MUST fail!
	conflictReq := spanReq
	conflictReq.Targets = []contract.PurgeTarget{{
		ID:               aid,
		ExpectedRevision: 2,
		Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "说明"}, Replacement: "[S]"}},
	}}
	hostCall(t, session, "ownward_purge", conflictReq, false)

	// 2. Real controlHTTPServer + runHTTPMCPWithOptions shutdown serialization (both explicit /__ownward/shutdown and idleTimeout):
	//    While a Purge is held in 'cleaning' by an active delivery lease, both idleTimeout AND explicit /__ownward/shutdown
	//    MUST keep the daemon alive (returning 409 Conflict on explicit shutdown); once released and completed, shutdown accepts 202 and fences further Purges!
	var shutdownTarget struct {
		Result contract.MutationResult `json:"result"`
	}
	if err := decodeTool(hostCall(t, session, "ownward_create", map[string]any{
		"content": "停服准入串行化验证记录",
	}, true), &shutdownTarget); err != nil {
		t.Fatal(err)
	}
	sid := shutdownTarget.Result.Information.ID

	epoch, err := f.store.SourceEpoch(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := f.store.AcquireDelivery(ctx, boundedstore.DeliveryBasis{Epochs: map[string]uint64{sid: epoch}})
	if err != nil || !lease.OK {
		t.Fatalf("acquire delivery lease: %+v %v", lease, err)
	}

	var holdPurge contract.PurgeReceipt
	if err := decodeTool(hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action:  contract.PurgeActionExecute,
		Scope:   contract.PurgeScopeAsset,
		Targets: []contract.PurgeTarget{{ID: sid, ExpectedRevision: 1}},
	}, true), &holdPurge); err != nil {
		t.Fatal(err)
	}

	daemonCtx, stopDaemon := context.WithCancel(ctx)
	defer stopDaemon()
	secured := &controlHTTPServer{
		server:          mcpserver.NewStreamingStorage(f.kernel, "test", f.kernel.Scratch, f.kernel.Budget, f.kernel.DiskBytes),
		control:         f.control,
		product:         f.product,
		kernel:          f.kernel,
		generation:      func() uint64 { g, _ := f.store.OperationGeneration(context.Background()); return g },
		dataDir:         f.root,
		serviceIdentity: "sha256:test",
		controlToken:    "ctrl-r2-token",
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	daemonEnded := make(chan error, 1)
	go func() {
		daemonEnded <- runHTTPMCPWithOptions(daemonCtx, secured, "127.0.0.1:0", "svc-r2-token", writer, httpMCPOptions{
			controlToken: "ctrl-r2-token",
			idleTimeout:  400 * time.Millisecond,
		})
	}()
	var ep struct {
		Endpoint string `json:"endpoint"`
	}
	if err := json.NewDecoder(reader).Decode(&ep); err != nil {
		t.Fatal(err)
	}

	// Wait past 2x idleTimeout while holdPurge is cleaning -> daemon MUST NOT idle-exit!
	time.Sleep(850 * time.Millisecond)
	select {
	case dErr := <-daemonEnded:
		t.Fatalf("daemon idle-exited while purge %s remained cleaning: %v", holdPurge.OperationID, dErr)
	default:
	}

	postShutdown := func() int {
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, ep.Endpoint+sharedMCPShutdownPath, nil)
		if rErr != nil {
			t.Fatal(rErr)
		}
		req.Close = true
		req.Header.Set(controlTokenHeader, "ctrl-r2-token")
		resp, dErr := http.DefaultClient.Do(req)
		if dErr != nil {
			t.Fatal(dErr)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	touchDaemonActivity := func() {
		req, rErr := http.NewRequestWithContext(ctx, http.MethodGet, ep.Endpoint+"/mcp", nil)
		if rErr != nil {
			t.Fatal(rErr)
		}
		req.Close = true
		req.Header.Set("Authorization", "Bearer svc-r2-token")
		resp, dErr := http.DefaultClient.Do(req)
		if dErr != nil {
			t.Fatal(dErr)
		}
		_ = resp.Body.Close()
	}

	if code := postShutdown(); code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on /__ownward/shutdown while cleaning, got %d", code)
	}

	// Refresh foreground /mcp activity window so explicit /__ownward/shutdown (not an expiring idle timer) drives Phase B,
	// then release delivery lease, wait for cleaning -> completed, and verify explicit shutdown returns 202 and fences Store!
	touchDaemonActivity()
	_, _ = f.store.HandleDeliveryLease(context.Background(), contract.DeliveryLeaseRequest{
		Action:  contract.DeliveryLeaseRelease,
		LeaseID: lease.LeaseID,
	}, nil)
	for {
		st, sErr := f.store.Purge(ctx, contract.PurgeRequest{Action: contract.PurgeActionStatus, OperationID: holdPurge.OperationID})
		if sErr != nil {
			t.Fatal(sErr)
		}
		if st.State == "completed" {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("purge did not complete: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	touchDaemonActivity()

	if code := postShutdown(); code != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted after purge completed, got %d", code)
	}
	select {
	case dErr := <-daemonEnded:
		if dErr != nil {
			t.Fatalf("daemon shutdown returned error: %v", dErr)
		}
	case <-ctx.Done():
		t.Fatal("daemon did not exit after 202 Accepted")
	}
	if pending, _ := f.store.HasPendingPurge(context.Background()); pending {
		t.Fatal("HasPendingPurge true after daemon shutdown completed")
	}
	if _, pErr := f.product.Create(context.Background(), contract.CreateInput{Content: "after stop"}); pErr == nil {
		t.Fatal("expected Control/Store to reject new mutations after TryBeginShutdown")
	}
}

func TestHostB1R3LargeAcceptedMetadataAndMultiSpanStreamingRedact(t *testing.T) {
	f := newHostFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Build a >5 MiB body (20 x 256 KiB spans) plus a trailing qualified note segment,
	// paired with an accepted >1 MiB (1.2 MiB) context value and a $self explicit_relation selector.
	const count = 20
	const width = 256 * 1024
	var sb strings.Builder
	sb.Grow(count*(width+8) + 64)
	spans := make([]contract.PurgeSpan, count)
	pos := 0
	for i := 0; i < count; i++ {
		sep := fmt.Sprintf("<s%02d>", i)
		sb.WriteString(sep)
		pos += len(sep)
		start, end := pos, pos+width
		sb.WriteString(strings.Repeat("x", width))
		pos = end
		sCopy, eCopy := start, end
		spans[i] = contract.PurgeSpan{StartRune: &sCopy, EndRune: &eCopy, Replacement: "[MASK]"}
	}
	sb.WriteString(" concluding-anchor-phrase")
	largeContextVal := strings.Repeat("c", 1200*1024)

	created, err := f.product.Create(ctx, contract.CreateInput{
		Content:  sb.String(),
		Contexts: []domain.Context{{Key: "project", Value: largeContextVal}},
		Relations: []domain.ExplicitRelation{{
			Type:     "qualifies",
			TargetID: "$self",
			Selector: &domain.TextSelector{Exact: "concluding-anchor-phrase"},
		}},
	})
	if err != nil {
		t.Fatalf("Create with 1.2MiB context and 5MiB body failed: %v", err)
	}

	session, _ := f.connect(t, "b1-r3-mcp-host")

	var purgeRec contract.PurgeReceipt
	if err := decodeTool(hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               created.Information.ID,
			ExpectedRevision: 1,
			Spans:            spans,
		}},
	}, true), &purgeRec); err != nil {
		t.Fatalf("standard MCP Purge(span_redact) on 1.2MiB metadata + 5MiB body failed: %v", err)
	}
	if purgeRec.OperationID == "" || len(purgeRec.Targets) != 1 || purgeRec.Targets[0].Revision != 2 {
		t.Fatalf("unexpected Purge receipt on large-metadata multi-span record: %+v", purgeRec)
	}

	readInfo, err := f.product.Read(ctx, created.Information.ID)
	if err != nil {
		t.Fatalf("Read after span_redact failed: %v", err)
	}
	if len(readInfo.Contexts) != 1 || readInfo.Contexts[0].Value != largeContextVal {
		t.Fatalf("1.2MiB context value was not preserved intact (count=%d len=%d)", len(readInfo.Contexts), len(readInfo.Contexts[0].Value))
	}
	if len(readInfo.Relations) != 1 || readInfo.Relations[0].Selector == nil || readInfo.Relations[0].Selector.Exact != "concluding-anchor-phrase" {
		t.Fatalf("expected surviving $self relation selector shifted & re-extracted cleanly, got %+v", readInfo.Relations)
	}
	if strings.Count(readInfo.Content, "[MASK]") != count || strings.Contains(readInfo.Content, "xxxx") {
		t.Fatalf("unexpected redacted content len=%d masks=%d", len(readInfo.Content), strings.Count(readInfo.Content, "[MASK]"))
	}
}

func TestHostB1R4PreserveAcceptedLongSelectorAcrossCurrentAndOriginal(t *testing.T) {
	f := newHostFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	exact := strings.Repeat("a", 300*1024) // 307,200 bytes (> 256 KiB)
	origBody := "head " + exact + " tail 1234 omega"
	created, err := f.product.Create(ctx, contract.CreateInput{
		Content: origBody,
		Relations: []domain.ExplicitRelation{{
			Type:     "qualifies",
			TargetID: "$self",
			Selector: &domain.TextSelector{Exact: exact, Prefix: "head ", Suffix: " tail"},
		}},
	})
	if err != nil {
		t.Fatalf("Create with 307,200-byte selector failed: %v", err)
	}

	updatedBody := "head " + exact + " tail 1234 omega-v2"
	if _, err := f.product.Update(ctx, contract.UpdateInput{
		ID:               created.Information.ID,
		ExpectedRevision: 1,
		KeepOriginal:     true,
		Content:          &updatedBody,
	}); err != nil {
		t.Fatalf("Update keeping original with 307,200-byte selector failed: %v", err)
	}

	session, _ := f.connect(t, "b1-r4-long-selector-host")
	var purgeRec contract.PurgeReceipt
	if err := decodeTool(hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               created.Information.ID,
			ExpectedRevision: 2,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "1234"}, Replacement: "[X]"}},
		}},
	}, true), &purgeRec); err != nil {
		t.Fatalf("standard MCP Purge(span_redact) redacting 4 unrelated chars failed on 307,200-byte selector record: %v", err)
	}
	if purgeRec.OperationID == "" || len(purgeRec.Targets) != 1 || purgeRec.Targets[0].Revision != 3 {
		t.Fatalf("unexpected Purge receipt: %+v", purgeRec)
	}

	readInfo, err := f.product.Read(ctx, created.Information.ID)
	if err != nil {
		t.Fatalf("Read after span_redact failed: %v", err)
	}
	if readInfo.Content != "head "+exact+" tail [X] omega-v2" {
		t.Fatalf("unexpected current content len=%d", len(readInfo.Content))
	}
	if len(readInfo.Relations) != 1 || readInfo.Relations[0].Selector == nil || readInfo.Relations[0].Selector.Exact != exact {
		t.Fatalf("307,200-byte selector was not preserved on current revision: %+v", readInfo.Relations)
	}

	_, origBodyRC, err := f.store.OpenOriginalScope(ctx, created.Information.ID, false, true)
	if err != nil {
		t.Fatalf("OpenOriginalScope body: %v", err)
	}
	origBytes, err := io.ReadAll(origBodyRC)
	_ = origBodyRC.Close()
	if err != nil || string(origBytes) != "head "+exact+" tail [X] omega" {
		t.Fatalf("unexpected redacted original body len=%d err=%v", len(origBytes), err)
	}
	_, origDetRC, err := f.store.OpenOriginalScope(ctx, created.Information.ID, true, true)
	if err != nil {
		t.Fatalf("OpenOriginalScope details: %v", err)
	}
	var origDet struct {
		Relations []domain.ExplicitRelation `json:"explicit_relations"`
	}
	decErr := json.NewDecoder(origDetRC).Decode(&origDet)
	_ = origDetRC.Close()
	if decErr != nil || len(origDet.Relations) != 1 || origDet.Relations[0].Selector == nil || origDet.Relations[0].Selector.Exact != exact {
		t.Fatalf("307,200-byte selector was not preserved on retained original details: err=%v rels=%d", decErr, len(origDet.Relations))
	}
}

func TestHostB1R5PreserveAndReextractLongContextSelectorAcrossStandardMCP(t *testing.T) {
	f := newHostFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sameBefore := strings.Repeat("甲", 400)
	sameAfter := strings.Repeat("乙", 400)
	origBody := "A1234" + sameBefore + "quote" + sameAfter + "B9999" + sameBefore + "quote" + sameAfter + " tail 5678 v1"
	acceptedPrefix := "A1234" + sameBefore

	created, err := f.product.Create(ctx, contract.CreateInput{
		Content: origBody,
		Relations: []domain.ExplicitRelation{{
			Type:     "qualifies",
			TargetID: "$self",
			Selector: &domain.TextSelector{Exact: "quote", Prefix: acceptedPrefix},
		}},
	})
	if err != nil {
		t.Fatalf("Create with 405-rune disambiguating prefix failed: %v", err)
	}

	updatedBody := "A1234" + sameBefore + "quote" + sameAfter + "B9999" + sameBefore + "quote" + sameAfter + " tail 5678 v2"
	if _, err := f.product.Update(ctx, contract.UpdateInput{
		ID:               created.Information.ID,
		ExpectedRevision: 1,
		KeepOriginal:     true,
		Content:          &updatedBody,
	}); err != nil {
		t.Fatalf("Update keeping original failed: %v", err)
	}

	session, _ := f.connect(t, "b1-r5-long-context-host")

	// 1. Redact distant "5678" -> "[T]": 405-rune accepted prefix must be preserved verbatim!
	var rec1 contract.PurgeReceipt
	if err := decodeTool(hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               created.Information.ID,
			ExpectedRevision: 2,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "5678"}, Replacement: "[T]"}},
		}},
	}, true), &rec1); err != nil {
		t.Fatalf("standard MCP Purge(span_redact) on distant span failed with 405-rune selector: %v", err)
	}
	read1, err := f.product.Read(ctx, created.Information.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(read1.Relations) != 1 || read1.Relations[0].Selector == nil || read1.Relations[0].Selector.Prefix != acceptedPrefix {
		t.Fatalf("expected verbatim preservation of 405-rune accepted prefix, got %+v", read1.Relations)
	}

	// 2. Redact "1234" -> "[P]" INSIDE the 405-rune prefix: exponential UTF-8 window expansion must re-extract cleanly across current and original!
	var rec2 contract.PurgeReceipt
	if err := decodeTool(hostCall(t, session, "ownward_purge", contract.PurgeRequest{
		Action: contract.PurgeActionExecute,
		Scope:  contract.PurgeScopeSpanRedact,
		Targets: []contract.PurgeTarget{{
			ID:               created.Information.ID,
			ExpectedRevision: 3,
			Spans:            []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: "1234"}, Replacement: "[P]"}},
		}},
	}, true), &rec2); err != nil {
		t.Fatalf("standard MCP Purge(span_redact) inside >400-rune selector prefix failed: %v", err)
	}
	read2, err := f.product.Read(ctx, created.Information.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(read2.Relations) != 1 || read2.Relations[0].Selector == nil || !strings.Contains(read2.Relations[0].Selector.Prefix, "A[P]") {
		t.Fatalf("expected exponential re-extraction of >400-rune prefix containing A[P], got %+v", read2.Relations)
	}
}

func TestMetadataUpdateAfterBlankRedaction(t *testing.T) {
	for _, tc := range []struct{ name, body, exact, want string }{
		{"empty", "sample-full", "sample-full", ""},
		{"whitespace", " \tX\n", "X", " \t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHostFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			created, err := f.product.Create(ctx, contract.CreateInput{Content: tc.body})
			if err != nil {
				t.Fatal(err)
			}
			erased, err := f.product.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "span_redact", Targets: []contract.PurgeTarget{{ID: created.Information.ID, ExpectedRevision: 1, Spans: []contract.PurgeSpan{{Selector: &domain.TextSelector{Exact: tc.exact}}}}}})
			if err != nil || len(erased.Targets) != 1 || erased.Targets[0].Revision != 2 {
				t.Fatalf("blank redaction not accepted: %+v %v", erased, err)
			}
			before, err := f.product.Read(ctx, created.Information.ID)
			if err != nil || before.Content != tc.want {
				t.Fatalf("blank fixture mismatch: %q %v", before.Content, err)
			}
			contexts := []domain.Context{{Key: "project", Value: "sample-item-01"}}
			updated, err := f.product.Update(ctx, contract.UpdateInput{ID: created.Information.ID, ExpectedRevision: 2, Contexts: &contexts})
			if err != nil {
				t.Errorf("metadata-only update rejected an already accepted blank body: %v", err)
			} else if updated.Information.Revision != 3 || updated.Information.Content != tc.want {
				t.Errorf("metadata update changed body/revision: %+v", updated)
			}
			newBody := tc.want
			if _, err := f.product.Update(ctx, contract.UpdateInput{ID: created.Information.ID, ExpectedRevision: 3, Content: &newBody}); err == nil {
				t.Error("explicit blank replacement accepted")
			}
			if _, err := f.product.Create(ctx, contract.CreateInput{Content: tc.want}); err == nil {
				t.Error("ordinary empty creation accepted")
			}
		})
	}
}
