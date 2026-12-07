package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/adapter/mcpserver"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/HJSunDev/ownward/internal/productrules"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	_ "modernc.org/sqlite"
)

type unit2StreamingConnectorEnv struct {
	kernel     *core.StreamingAssets
	store      *boundedstore.Store
	scope      *rpcstream.Scope
	session    *mcp.ClientSession
	session2   *mcp.ClientSession
	descriptor *sharedMCPDescriptor
	ctrlToken  string
}

func newUnit2StreamingConnectorEnv(t *testing.T) unit2StreamingConnectorEnv {
	t.Helper()
	ctx := context.Background()
	configuration := t.TempDir()
	t.Setenv("APPDATA", configuration)
	t.Setenv("LOCALAPPDATA", configuration)
	t.Setenv("XDG_CONFIG_HOME", configuration)
	t.Setenv("OWNWARD_ORGANIZATION_PROFILE", "")

	root := filepath.Join(t.TempDir(), "data")
	scratch := filepath.Join(root, "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	budget, err := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)
	if err != nil {
		t.Fatal(err)
	}
	vec := embedding.HashForTesting{Dimensions: 512}
	initState := contract.ControlState{
		Schema:                 contract.ControlStateSchema,
		Revision:               1,
		ActiveComposition:      "unit2-test",
		ActiveKernelGeneration: "unit2-kern",
	}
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
	auth, err := store.OpenControlAuthority(ctx, initState)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	kernel := &core.StreamingAssets{
		Store:            store,
		Budget:           budget,
		Scratch:          scratch,
		DiskBytes:        256 * resourcebudget.MiB,
		Embedder:         vec,
		KernelGeneration: "unit2-kern",
	}
	kernel.BindRelatedCleanup()
	c := informationcontrol.New(auth)
	p := informationcontrol.NewProduct(kernel, c)
	t.Cleanup(func() {
		p.Close()
		_ = kernel.Close()
		_ = store.Close()
	})

	streamServer := mcpserver.NewStreamingStorage(kernel, "unit2-test", scratch, budget, 256*resourcebudget.MiB)
	const ctrlTok = "unit2-ctrl-token"
	const bearerTok = "unit2-bearer-token"
	service := controlHTTPServer{
		server:       streamServer,
		control:      c,
		product:      p,
		kernel:       kernel,
		generation:   func() uint64 { g, _ := store.OperationGeneration(context.Background()); return g },
		dataDir:      root,
		controlToken: ctrlTok,
	}
	httpServer := httptest.NewServer(wrapTestServiceHTTPHandler(service, bearerTok, ctrlTok))
	t.Cleanup(httpServer.Close)
	descriptor := &sharedMCPDescriptor{Endpoint: httpServer.URL, BearerToken: bearerTok}

	connectClient := func(clientName string) (*mcp.ClientSession, *rpcstream.Scope) {
		h, err := newHostConnector(ctx, descriptor, root)
		if err != nil {
			t.Fatal(err)
		}
		transport := &connectorTransport{base: bearerTransport{token: descriptor.BearerToken, base: http.DefaultTransport}}
		upstream, err := mcp.NewClient(&mcp.Implementation{Name: "connector-" + clientName}, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             descriptor.Endpoint,
			HTTPClient:           &http.Client{Transport: transport},
			DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = upstream.Close() })
		h.session = upstream
		scope, err := configureStreamingConnector(transport, upstream.InitializeResult(), filepath.Join(root, clientName))
		if err != nil || scope == nil {
			t.Fatalf("streaming connector scope not enabled: scope=%v err=%v", scope, err)
		}
		t.Cleanup(func() { _ = scope.Close() })
		h.streaming = scope
		h.bindStreamDelivery(scope)

		proxy := newConnectorServer("unit2-test", upstream.InitializeResult())
		for tool, tErr := range upstream.Tools(ctx, nil) {
			if tErr != nil {
				t.Fatal(tErr)
			}
			copyOfTool := connectorTool(tool)
			proxy.AddTool(&copyOfTool, func(callCtx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return h.call(callCtx, r, h.currentSession(upstream))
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

		client := mcp.NewClient(&mcp.Implementation{Name: clientName}, nil)
		sess, err := client.Connect(ctx, &mcp.IOTransport{Reader: clientRead, Writer: clientWrite}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		return sess, scope
	}

	sess1, scope1 := connectClient("host-primary")
	sess2, _ := connectClient("host-concurrent-writer")
	return unit2StreamingConnectorEnv{
		kernel:     kernel,
		store:      store,
		scope:      scope1,
		session:    sess1,
		session2:   sess2,
		descriptor: descriptor,
		ctrlToken:  ctrlTok,
	}
}

func extractRawHostText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

func TestUnit2TwoHopDeliveryRevalidationS2OverConnectorStdio(t *testing.T) {
	env := newUnit2StreamingConnectorEnv(t)
	ctx := context.Background()

	createViaSession := func(s *mcp.ClientSession, content string, rels []domain.ExplicitRelation) contract.MutationResult {
		args := map[string]any{"content": content}
		if len(rels) > 0 {
			args["explicit_relations"] = rels
		}
		res := hostCall(t, s, "ownward_create", args, true)
		var out struct {
			Result contract.MutationResult `json:"result"`
		}
		if err := decodeTool(res, &out); err != nil {
			t.Fatal(err)
		}
		return out.Result
	}

	// --- S2 Case 1: Direct hit A1 (usable_directly=true buffered in connector) -> C1 qualifies A1 before stdio write! ---
	a1 := createViaSession(env.session, "青龙缓存端口配置 Qloong111：6379", nil)
	baseRaw1 := extractRawHostText(t, hostCall(t, env.session, "ownward_search", map[string]any{"query": "Qloong111", "limit": 5}, true))
	if !strings.Contains(baseRaw1, `"usable_directly":true`) {
		t.Fatalf("expected A1 baseline usable_directly:true, got %s", baseRaw1)
	}

	var hook1Fired atomic.Bool
	var c1ID string
	env.scope.BeforeExpandHook = func(tool string) {
		if tool == "ownward_search" && hook1Fired.CompareAndSwap(false, true) {
			c1 := createViaSession(env.session2, "更正：青龙缓存端口已迁至 6380", []domain.ExplicitRelation{{
				Type:     "qualifies",
				TargetID: a1.Information.ID,
			}})
			c1ID = c1.Information.ID
		}
	}
	afterRaw1 := extractRawHostText(t, hostCall(t, env.session, "ownward_search", map[string]any{"query": "Qloong111", "limit": 5}, true))
	env.scope.BeforeExpandHook = nil
	if !hook1Fired.Load() {
		t.Fatal("BeforeExpandHook did not fire on ownward_search")
	}
	var afterPage1 contract.SearchPage
	if err := json.Unmarshal([]byte(afterRaw1), &afterPage1); err != nil {
		t.Fatalf("invalid JSON delivered to host stdio: %v (%s)", err, afterRaw1)
	}
	var gotA1 *contract.SearchResult
	for i := range afterPage1.Results {
		if afterPage1.Results[i].ID == a1.Information.ID {
			gotA1 = &afterPage1.Results[i]
		}
	}
	if gotA1 == nil || gotA1.UsableDirectly || gotA1.Basis != "" || len(gotA1.Clarifications) == 0 || gotA1.Clarifications[0].SourceID != c1ID {
		t.Fatalf("S2 Case 1 leaked stale direct delivery over stdio! gotA1=%+v raw=%s", gotA1, afterRaw1)
	}

	// --- S2 Case 2: 2-hop transitive org_A -> S_B -> D (B & D absent from results!) -> C2 qualifies D before stdio write! ---
	assetD := createViaSession(env.session, "底层共识锚点超时为 500ms", nil)
	assetB := createViaSession(env.session, "中层复制协调器依赖底层共识锚点", nil)
	assetA := createViaSession(env.session, strings.Repeat("顶层检索专属词条 ZyxwvTransitive999 原始长正文段落。", 12), nil)
	if err := env.kernel.DrainShortVectors(boundedstore.WithRebuildAccess(ctx)); err != nil {
		t.Fatal(err)
	}
	readD := hostCall(t, env.session, "ownward_read", map[string]any{"id": assetD.Information.ID}, true)
	var outD mcpserver.ReadOutput
	if err := decodeTool(readD, &outD); err != nil {
		t.Fatal(err)
	}
	workBRes := hostCall(t, env.session, "ownward_semantic_work", map[string]any{"asset_ids": []string{assetB.Information.ID}}, true)
	var workB mcpserver.SemanticWorkOutput
	if err := decodeTool(workBRes, &workB); err != nil || len(workB.Work) != 1 {
		t.Fatalf("workB failed: %v %+v", err, workB)
	}
	hostCall(t, env.session, "ownward_semantic_submit", map[string]any{
		"submission": semantics.Submission{
			Schema:      semantics.SubmissionSchema,
			WorkID:      workB.Work[0].ID,
			AssetID:     assetB.Information.ID,
			Revision:    1,
			InputAssets: []semantics.CandidateReference{{ID: assetD.Information.ID, Revision: 1, Basis: outD.Basis}},
			Capability:  semantics.Capability{ID: "test", Version: "1"},
			Status:      semantics.SubmissionComplete,
			Analysis:    semantics.Analysis{Summary: "中层复制协调器已核验摘要"},
		},
	}, true)

	readB := hostCall(t, env.session, "ownward_read", map[string]any{"id": assetB.Information.ID}, true)
	var outB mcpserver.ReadOutput
	if err := decodeTool(readB, &outB); err != nil {
		t.Fatal(err)
	}
	workARes := hostCall(t, env.session, "ownward_semantic_work", map[string]any{"asset_ids": []string{assetA.Information.ID}}, true)
	var workA mcpserver.SemanticWorkOutput
	if err := decodeTool(workARes, &workA); err != nil || len(workA.Work) != 1 {
		t.Fatalf("workA failed: %v %+v", err, workA)
	}
	const verifiedCtxValue = "two-hop-500ms-active"
	hostCall(t, env.session, "ownward_semantic_submit", map[string]any{
		"submission": semantics.Submission{
			Schema:      semantics.SubmissionSchema,
			WorkID:      workA.Work[0].ID,
			AssetID:     assetA.Information.ID,
			Revision:    1,
			InputAssets: []semantics.CandidateReference{{ID: assetB.Information.ID, Revision: 1, Basis: outB.Basis}},
			Capability:  semantics.Capability{ID: "test", Version: "1"},
			Status:      semantics.SubmissionComplete,
			Analysis: semantics.Analysis{
				Summary: "二跳核验组织摘要：基于 500ms 锚点",
				Contexts: []semantics.InferredContext{{
					Key:        "verified_anchor",
					Value:      verifiedCtxValue,
					Confidence: 0.95,
					Evidence:   "原始长正文段落",
				}},
			},
		},
	}, true)

	baseRaw2 := extractRawHostText(t, hostCall(t, env.session, "ownward_search", map[string]any{"query": "ZyxwvTransitive999", "limit": 5}, true))
	if !strings.Contains(baseRaw2, verifiedCtxValue) || strings.Contains(baseRaw2, assetB.Information.ID) || strings.Contains(baseRaw2, assetD.Information.ID) {
		t.Fatalf("unexpected S2 Case 2 baseline: %s", baseRaw2)
	}

	var hook2Fired atomic.Bool
	env.scope.BeforeExpandHook = func(tool string) {
		if tool == "ownward_search" && hook2Fired.CompareAndSwap(false, true) {
			_ = createViaSession(env.session2, "更正底层锚点：超时已改为 1500ms", []domain.ExplicitRelation{{
				Type:     "qualifies",
				TargetID: assetD.Information.ID,
			}})
		}
	}
	afterRaw2 := extractRawHostText(t, hostCall(t, env.session, "ownward_search", map[string]any{"query": "ZyxwvTransitive999", "limit": 5}, true))
	env.scope.BeforeExpandHook = nil
	if !hook2Fired.Load() {
		t.Fatal("BeforeExpandHook did not fire in Case 2")
	}
	if strings.Contains(afterRaw2, verifiedCtxValue) {
		t.Fatalf("S2 Case 2 leaked stale 2-hop organization context over stdio after C2 qualified D! raw=%s", afterRaw2)
	}

	// --- S2 Case 3: 1-hop org_A3 -> S_B3, then B3 updates before stdio write! ---
	b3 := createViaSession(env.session, "单跳依赖节点初始版本", nil)
	a3 := createViaSession(env.session, strings.Repeat("单跳检索专属词条 QwertyOneHop888 原始正文。", 12), nil)
	_ = env.kernel.DrainShortVectors(boundedstore.WithRebuildAccess(ctx))
	var outB3 mcpserver.ReadOutput
	_ = decodeTool(hostCall(t, env.session, "ownward_read", map[string]any{"id": b3.Information.ID}, true), &outB3)
	var wB3, wA3 mcpserver.SemanticWorkOutput
	_ = decodeTool(hostCall(t, env.session, "ownward_semantic_work", map[string]any{"asset_ids": []string{b3.Information.ID}}, true), &wB3)
	hostCall(t, env.session, "ownward_semantic_submit", map[string]any{
		"submission": semantics.Submission{
			Schema:     semantics.SubmissionSchema,
			WorkID:     wB3.Work[0].ID,
			AssetID:    b3.Information.ID,
			Revision:   1,
			Capability: semantics.Capability{ID: "test", Version: "1"},
			Status:     semantics.SubmissionComplete,
			Analysis:   semantics.Analysis{Summary: "单跳 B3 摘要 v1"},
		},
	}, true)
	_ = decodeTool(hostCall(t, env.session, "ownward_semantic_work", map[string]any{"asset_ids": []string{a3.Information.ID}}, true), &wA3)
	const staleOneHopCtx = "one-hop-b3-v1-active"
	hostCall(t, env.session, "ownward_semantic_submit", map[string]any{
		"submission": semantics.Submission{
			Schema:      semantics.SubmissionSchema,
			WorkID:      wA3.Work[0].ID,
			AssetID:     a3.Information.ID,
			Revision:    1,
			InputAssets: []semantics.CandidateReference{{ID: b3.Information.ID, Revision: 1, Basis: outB3.Basis}},
			Capability:  semantics.Capability{ID: "test", Version: "1"},
			Status:      semantics.SubmissionComplete,
			Analysis: semantics.Analysis{
				Summary: "单跳依赖旧版 B3 的组织摘要",
				Contexts: []semantics.InferredContext{{
					Key:        "one_hop_state",
					Value:      staleOneHopCtx,
					Confidence: 0.95,
					Evidence:   "原始正文",
				}},
			},
		},
	}, true)

	var hook3Fired atomic.Bool
	env.scope.BeforeExpandHook = func(tool string) {
		if tool == "ownward_search" && hook3Fired.CompareAndSwap(false, true) {
			hostCall(t, env.session2, "ownward_update", map[string]any{
				"id":                b3.Information.ID,
				"expected_revision": 1,
				"content":           "单跳依赖节点已升级到版本 2",
			}, true)
		}
	}
	afterRaw3 := extractRawHostText(t, hostCall(t, env.session, "ownward_search", map[string]any{"query": "QwertyOneHop888", "limit": 5}, true))
	env.scope.BeforeExpandHook = nil
	if strings.Contains(afterRaw3, staleOneHopCtx) {
		t.Fatalf("S2 Case 3 leaked stale 1-hop organization context after B3 updated! raw=%s", afterRaw3)
	}

	// --- S2 Case 4: Sustained drift across all 3 retries returns clean MCP error with ZERO stale bytes! ---
	target4 := createViaSession(env.session, "持续漂移测试目标 DriftTarget777", nil)
	var driftAttempts atomic.Int32
	env.scope.BeforeExpandHook = func(tool string) {
		if tool == "ownward_search" {
			n := driftAttempts.Add(1)
			_ = createViaSession(env.session2, fmt.Sprintf("持续并发更正 #%d", n), []domain.ExplicitRelation{{
				Type:     "qualifies",
				TargetID: target4.Information.ID,
			}})
		}
	}
	callCtx, cancelCall := context.WithTimeout(ctx, 10*time.Second)
	defer cancelCall()
	res4, err4 := env.session.CallTool(callCtx, &mcp.CallToolParams{
		Name:      "ownward_search",
		Arguments: map[string]any{"query": "DriftTarget777", "limit": 5},
	})
	env.scope.BeforeExpandHook = nil
	if err4 == nil && (res4 == nil || !res4.IsError) {
		t.Fatalf("expected non-convergent S2 retries to return clean error, got res=%+v", res4)
	}
	if res4 != nil {
		rawErrText := extractRawHostText(t, res4)
		if strings.Contains(rawErrText, `"usable_directly":true`) {
			t.Fatalf("S2 non-convergence leaked stale payload in error response: %s", rawErrText)
		}
	}
}

func TestUnit2ToolCatalogAndLifecycleSchemaAudit(t *testing.T) {
	env := newUnit2StreamingConnectorEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if productrules.Version != "ownward.product-rules/v5" {
		t.Fatalf("unexpected productrules.Version: %s", productrules.Version)
	}
	rulesRaw := extractRawHostText(t, hostCall(t, env.session, "ownward_rules", map[string]any{}, true))
	for _, mustHave := range []string{"usable_directly", "client_operation_id", "ownward_curate", "ownward_purge", "ownward_update"} {
		if !strings.Contains(rulesRaw, mustHave) {
			t.Fatalf("ownward_rules missing %q: %s", mustHave, rulesRaw)
		}
	}
	if strings.Contains(rulesRaw, "ownward_forget_request") {
		t.Fatalf("ownward_rules retained retired ownward_forget_request: %s", rulesRaw)
	}

	wantReadOnly := map[string]bool{
		"ownward_rules":           true,
		"ownward_status":          true,
		"ownward_check":           true,
		"ownward_read":            true,
		"ownward_search":          true,
		"ownward_navigate":        true,
		"ownward_evidence_search": true,
		"ownward_evidence_read":   true,
	}
	seenReadOnly := 0
	toolSchemas := map[string]string{}
	for tool, err := range env.session.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		descLen := utf8.RuneCountInString(tool.Description)
		if descLen < 120 || descLen > 420 {
			t.Fatalf("tool %s description rune length=%d outside [120, 420]: %q", tool.Name, descLen, tool.Description)
		}
		if tool.Annotations == nil {
			t.Fatalf("tool %s missing Annotations", tool.Name)
		}
		if tool.Annotations.ReadOnlyHint != wantReadOnly[tool.Name] {
			t.Fatalf("tool %s ReadOnlyHint=%v, want %v", tool.Name, tool.Annotations.ReadOnlyHint, wantReadOnly[tool.Name])
		}
		if tool.Annotations.ReadOnlyHint {
			seenReadOnly++
		}
		rawSchema, _ := json.Marshal(tool.InputSchema)
		toolSchemas[tool.Name] = string(rawSchema)
	}
	if seenReadOnly != len(wantReadOnly) {
		t.Fatalf("expected %d readOnlyHint=true tools, saw %d", len(wantReadOnly), seenReadOnly)
	}
	if !strings.Contains(toolSchemas["ownward_search"], `"cursor"`) {
		t.Fatalf("ownward_search schema missing cursor: %s", toolSchemas["ownward_search"])
	}
	for _, mutTool := range []string{"ownward_create", "ownward_create_batch", "ownward_update", "ownward_curate", "ownward_purge"} {
		if !strings.Contains(toolSchemas[mutTool], `"client_operation_id"`) {
			t.Fatalf("%s schema missing client_operation_id: %s", mutTool, toolSchemas[mutTool])
		}
	}
}

func stageTempOwnwardBinaryWithBundle(t *testing.T, existingExe string) string {
	t.Helper()
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	targetExe := filepath.Join(binDir, "ownward.exe")
	if existingExe == "" {
		buildCmd := exec.Command("go", "build", "-o", targetExe, ".")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("go build temp ownward.exe failed: %v\n%s", err, out)
		}
	} else {
		raw, err := os.ReadFile(existingExe)
		if err != nil {
			t.Fatalf("read existing binary %s: %v", existingExe, err)
		}
		if err := os.WriteFile(targetExe, raw, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	bundleSrc, err := filepath.Abs(filepath.Join("..", "..", "dist", "isolated-vector-bundle"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bundleSrc, "manifest.json")); err == nil {
		bundleDst := filepath.Join(binDir, "embedding")
		mkCmd := exec.Command("cmd", "/c", "mklink", "/J", bundleDst, bundleSrc)
		if out, err := mkCmd.CombinedOutput(); err != nil {
			t.Fatalf("mklink /J embedding bundle failed: %v\n%s", err, out)
		}
	} else {
		t.Skip("isolated-vector-bundle not present")
	}
	return targetExe
}

func isolatedZeroQuotaEnv(t *testing.T, cfgRoot string) []string {
	t.Helper()
	fixturePath, err := filepath.Abs(filepath.Join("..", "..", "benchmarks", "support", "fixtures", "external-intelligence-runtime.json"))
	if err != nil {
		t.Fatal(err)
	}
	env := os.Environ()
	filtered := make([]string, 0, len(env)+6)
	for _, kv := range env {
		up := strings.ToUpper(kv)
		if strings.HasPrefix(up, "APPDATA=") ||
			strings.HasPrefix(up, "LOCALAPPDATA=") ||
			strings.HasPrefix(up, "XDG_CONFIG_HOME=") ||
			strings.HasPrefix(up, "OWNWARD_ORGANIZATION_PROFILE=") ||
			strings.HasPrefix(up, "OWNWARD_EXTERNAL_INTELLIGENCE_SELECTION=") ||
			strings.HasPrefix(up, "OWNWARD_DEFERRED_WRITE=") {
			continue
		}
		filtered = append(filtered, kv)
	}
	return append(filtered,
		"APPDATA="+cfgRoot,
		"LOCALAPPDATA="+cfgRoot,
		"XDG_CONFIG_HOME="+cfgRoot,
		"OWNWARD_ORGANIZATION_PROFILE=",
		"OWNWARD_EXTERNAL_INTELLIGENCE_SELECTION="+fixturePath,
	)
}

func runOwnwardCLI(t *testing.T, exe string, env []string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ownward %v failed: %v\nstdout: %s\nstderr: %s", args, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func TestUnit2MCPPaginationDaemonStopRestartBackupAndImmediateRestore(t *testing.T) {
	exe := stageTempOwnwardBinaryWithBundle(t, "")
	cfgRoot := filepath.Join(t.TempDir(), "cfg")
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(cfgRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	env := isolatedZeroQuotaEnv(t, cfgRoot)

	// Verify 8-command CLI rejects retired subcommands cleanly!
	for _, retired := range []string{"migrate", "export-drafts", "forget", "rules", "create", "search"} {
		cmd := exec.Command(exe, retired, "--data-dir", dataDir)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("expected retired CLI subcommand %q to fail, got exit 0: %s", retired, out)
		}
	}

	mcpCtx, mcpCancel := context.WithCancel(context.Background())
	defer mcpCancel()
	mcpCmd := exec.CommandContext(mcpCtx, exe, "mcp", "--data-dir", dataDir)
	mcpCmd.Env = env
	var mcpStderr bytes.Buffer
	mcpCmd.Stderr = &mcpStderr
	stdinPipe, err := mcpCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutPipe, err := mcpCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := mcpCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdinPipe.Close()
		mcpCancel()
		_ = mcpCmd.Wait()
		if ctrlDesc, rErr := readSharedMCPControlDescriptor(filepath.Join(dataDir, "runtime", "mcp-control.json")); rErr == nil {
			_ = shutdownSharedMCPWithControl(context.Background(), ctrlDesc.Endpoint, ctrlDesc.ControlToken)
		}
	})

	client := mcp.NewClient(&mcp.Implementation{Name: "unit2-e2e-host"}, nil)
	session, err := client.Connect(mcpCtx, &mcp.IOTransport{Reader: stdoutPipe, Writer: stdinPipe}, nil)
	if err != nil {
		t.Fatalf("connect ownward mcp stdio failed: %v (stderr: %s)", err, mcpStderr.String())
	}
	defer session.Close()

	// Seed 300 short items so maxTermFreq = count/4 >= 90 for the 90 pagination items + foreground preemption check!
	for b := 0; b < 15; b++ {
		items := make([]map[string]any, 0, 20)
		for j := 0; j < 20; j++ {
			items = append(items, map[string]any{
				"content": fmt.Sprintf("中立背景短样本 batch-%02d item-%02d 保障词频基数稳定。", b, j),
			})
		}
		hostCall(t, session, "ownward_create_batch", map[string]any{"items": items}, true)
	}
	immCreate := hostCall(t, session, "ownward_create", map[string]any{"content": "前景抢占即时可见词条 PreemptInstant001"}, true)
	var immOut struct {
		Result contract.MutationResult `json:"result"`
	}
	if err := decodeTool(immCreate, &immOut); err != nil {
		t.Fatal(err)
	}
	immSearchRaw := extractRawHostText(t, hostCall(t, session, "ownward_search", map[string]any{"query": "PreemptInstant001", "limit": 5}, true))
	if !strings.Contains(immSearchRaw, immOut.Result.Information.ID) {
		t.Fatalf("expected 0ms immediate lexical visibility for PreemptInstant001, got: %s", immSearchRaw)
	}

	// Seed 90 x ~1,400B items matching "天枢分页核验" so limit=100 overflows 48,000 chars and produces srch1: NextCursor!
	for b := 0; b < 5; b++ {
		items := make([]map[string]any, 0, 20)
		countInBatch := 20
		if b == 4 {
			countInBatch = 10
		}
		for j := 0; j < countInBatch; j++ {
			idx := b*20 + j
			items = append(items, map[string]any{
				"content": fmt.Sprintf("天枢分页核验 样本 #%02d 🚀：", idx) + strings.Repeat("天枢分页核验 指标运行正常 🔥 ", 22),
				"contexts": []domain.Context{
					{Key: "cluster_region", Value: fmt.Sprintf("tianshu-prod-zone-%02d-%s", idx, strings.Repeat("segment", 12))},
					{Key: "subsystem_role", Value: fmt.Sprintf("storage-coordinator-%02d-%s", idx, strings.Repeat("replica", 12))},
				},
			})
		}
		hostCall(t, session, "ownward_create_batch", map[string]any{"items": items}, true)
	}

	var page1, page2 contract.SearchPage
	for attempt := 0; attempt < 25; attempt++ {
		page1Raw := extractRawHostText(t, hostCall(t, session, "ownward_search", map[string]any{"query": "天枢分页核验", "limit": 100}, true))
		if err := json.Unmarshal([]byte(page1Raw), &page1); err != nil || !page1.Incomplete || !strings.HasPrefix(page1.NextCursor, "srch1:") {
			t.Fatalf("expected incomplete SearchPage with srch1: cursor, got err=%v raw=%s", err, page1Raw)
		}
		p2Res, p2CallErr := session.CallTool(mcpCtx, &mcp.CallToolParams{
			Name:      "ownward_search",
			Arguments: map[string]any{"query": "天枢分页核验", "limit": 100, "cursor": page1.NextCursor},
		})
		if p2CallErr != nil {
			t.Fatalf("CallTool(ownward_search page2): %v", p2CallErr)
		}
		page2Raw := extractRawHostText(t, p2Res)
		if p2Res.IsError && strings.Contains(page2Raw, "检索快照或排序模式已变化") {
			time.Sleep(60 * time.Millisecond)
			continue
		}
		if p2Res.IsError {
			t.Fatalf("unexpected page 2 error: %s", page2Raw)
		}
		if err := json.Unmarshal([]byte(page2Raw), &page2); err != nil || len(page2.Results) == 0 {
			t.Fatalf("expected non-empty page 2 via srch1: cursor, got err=%v raw=%s", err, page2Raw)
		}
		break
	}
	if len(page2.Results) == 0 {
		t.Fatal("failed to complete stable page1 -> page2 srch1: cursor pagination after background indexing settled")
	}

	// Shut down background daemon via `ownward stop` behind the live stdio connector's back!
	stopOut := runOwnwardCLI(t, exe, env, "stop", "--data-dir", dataDir)
	var stopPayload struct {
		Stopped bool `json:"stopped"`
	}
	if err := json.Unmarshal([]byte(stopOut), &stopPayload); err != nil || !stopPayload.Stopped {
		t.Fatalf("expected stopped:true from ownward stop, got err=%v raw=%s", err, stopOut)
	}
	// Calling ownward_create(client_operation_id="op-across-daemon-restart") over the SAME open stdio session MUST auto-restart and replay idempotently!
	restartRes1 := hostCall(t, session, "ownward_create", map[string]any{
		"client_operation_id": "op-across-daemon-restart",
		"content":             "跨守护进程重启幂等存活记录 RestartSafe999",
	}, true)
	restartRes2 := hostCall(t, session, "ownward_create", map[string]any{
		"client_operation_id": "op-across-daemon-restart",
		"content":             "跨守护进程重启幂等存活记录 RestartSafe999",
	}, true)
	var rOut1, rOut2 struct {
		Result contract.MutationResult `json:"result"`
	}
	_ = decodeTool(restartRes1, &rOut1)
	_ = decodeTool(restartRes2, &rOut2)
	if rOut1.Result.Information.ID == "" || rOut1.Result.Information.ID != rOut2.Result.Information.ID {
		t.Fatalf("expected identical asset across daemon restart & explicit replay, got %q vs %q", rOut1.Result.Information.ID, rOut2.Result.Information.ID)
	}

	// Delegated CLI `ownward backup` while daemon is running + atomic immediate `ownward restore`!
	backupZip := filepath.Join(t.TempDir(), "live-delegated.zip")
	runOwnwardCLI(t, exe, env, "backup", "--data-dir", dataDir, "--output", backupZip)
	restoredDir := filepath.Join(t.TempDir(), "restored-immediate")
	runOwnwardCLI(t, exe, env, "restore", "--backup", backupZip, "--data-dir", restoredDir)

	storesEntries, err := os.ReadDir(filepath.Join(restoredDir, "stores"))
	if err != nil || len(storesEntries) != 1 {
		t.Fatalf("expected 1 store subdir in restoredDir: %v %+v", err, storesEntries)
	}
	restoredDBPath := filepath.Join(restoredDir, "stores", storesEntries[0].Name(), "ownward.sqlite")
	rawDB, err := sql.Open("sqlite", restoredDBPath)
	if err != nil {
		t.Fatal(err)
	}
	var formatVer, orgCount, restoredJobs int
	if err := rawDB.QueryRow(`SELECT value FROM store_meta WHERE key='format'`).Scan(&formatVer); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.QueryRow(`SELECT count(*) FROM organizations`).Scan(&orgCount); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.QueryRow(`SELECT count(*) FROM semantic_jobs WHERE reason='restored'`).Scan(&restoredJobs); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	_ = rawDB.Close()
	if formatVer != 1 || orgCount != 0 || restoredJobs == 0 {
		t.Fatalf("unexpected immediate restore SQLite state: format=%d orgs=%d restoredJobs=%d", formatVer, orgCount, restoredJobs)
	}
}

func TestUnit2DirectStreamableHTTPWithoutOperationHeaderAndConflictGate(t *testing.T) {
	connEnv := newUnit2StreamingConnectorEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	plainAuthClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			c := r.Clone(r.Context())
			c.Header = r.Header.Clone()
			c.Header.Set("Authorization", "Bearer "+connEnv.descriptor.BearerToken)
			return http.DefaultTransport.RoundTrip(c)
		}),
	}
	rawHTTPClient := mcp.NewClient(&mcp.Implementation{Name: "raw-http-no-op-headers"}, nil)
	rawHTTPSess, err := rawHTTPClient.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             connEnv.descriptor.Endpoint,
		HTTPClient:           plainAuthClient,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("raw direct Streamable HTTP connect failed: %v", err)
	}
	defer rawHTTPSess.Close()

	batchRes := hostCall(t, rawHTTPSess, "ownward_create_batch", map[string]any{
		"items": []map[string]any{
			{"content": "裸 HTTP 无操作头批量建项 #1"},
			{"content": "裸 HTTP 无操作头批量建项 #2"},
		},
	}, true)
	var batchOut mcpserver.CreateBatchOutput
	if err := decodeTool(batchRes, &batchOut); err != nil || len(batchOut.Results) != 2 || batchOut.Results[0].Result == nil || batchOut.Results[1].Result == nil {
		t.Fatalf("raw direct HTTP ownward_create_batch failed: err=%v out=%+v", err, batchOut)
	}
	singleRes := hostCall(t, rawHTTPSess, "ownward_create", map[string]any{"content": "裸 HTTP 无操作头单条建项"}, true)
	var singleOut struct {
		Result contract.MutationResult `json:"result"`
	}
	if err := decodeTool(singleRes, &singleOut); err != nil || singleOut.Result.Information.ID == "" {
		t.Fatalf("raw direct HTTP ownward_create failed: err=%v out=%+v", err, singleOut)
	}
	hostCall(t, rawHTTPSess, "ownward_update", map[string]any{
		"id":                singleOut.Result.Information.ID,
		"expected_revision": 1,
		"content":           "裸 HTTP 无操作头单条已更新",
	}, true)
	hostCall(t, rawHTTPSess, "ownward_curate", map[string]any{
		"action":  "quiet",
		"targets": []map[string]any{{"id": singleOut.Result.Information.ID, "expected_revision": 2}},
	}, true)
	hostCall(t, rawHTTPSess, "ownward_purge", map[string]any{
		"action":  "execute",
		"scope":   "asset",
		"targets": []map[string]any{{"id": singleOut.Result.Information.ID, "expected_revision": 2}},
	}, true)

	conflictRes, cErr := rawHTTPSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ownward_create",
		Arguments: map[string]any{"client_operation_id": "field-op-1", "content": "冲突检查"},
		Meta:      mcp.Meta{"ownward/operation": "meta-op-2"},
	})
	if cErr == nil && (conflictRes == nil || !conflictRes.IsError) {
		t.Fatalf("expected conflicting _meta and client_operation_id on direct HTTP to fail, got %+v", conflictRes)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
