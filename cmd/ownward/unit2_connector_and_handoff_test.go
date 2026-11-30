package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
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
	"github.com/HJSunDev/ownward/internal/assembly"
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
		Options: boundedstore.Options{Budget: budget},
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
	httpServer := httptest.NewServer(bearerTokenHandler(service.HTTPHandler(), bearerTok))
	t.Cleanup(httpServer.Close)
	descriptor := &sharedMCPDescriptor{Endpoint: httpServer.URL, BearerToken: bearerTok}

	connectClient := func(clientName string, wantScope bool) (*mcp.ClientSession, *rpcstream.Scope) {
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

		// Connect with empty ClientOptions (Zhixing capabilities: {} style).
		client := mcp.NewClient(&mcp.Implementation{Name: clientName}, nil)
		sess, err := client.Connect(ctx, &mcp.IOTransport{Reader: clientRead, Writer: clientWrite}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		return sess, scope
	}

	sess1, scope1 := connectClient("host-primary", true)
	sess2, _ := connectClient("host-concurrent-writer", false)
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
	// Confirm baseline: before C1, A1 is delivered with usable_directly=true!
	baseRaw1 := extractRawHostText(t, hostCall(t, env.session, "ownward_search", map[string]any{"query": "Qloong111", "limit": 5}, true))
	if !strings.Contains(baseRaw1, `"usable_directly":true`) {
		t.Fatalf("expected A1 baseline usable_directly:true, got %s", baseRaw1)
	}

	var hook1Fired atomic.Bool
	var c1ID string
	env.scope.BeforeExpandHook = func(tool string) {
		if tool == "ownward_search" && hook1Fired.CompareAndSwap(false, true) {
			// At this exact point, daemon -> connector HTTP has ALREADY finished and buffered
			// usable_directly=true in call.output! Now commit C1 qualifying A1 on session2!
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

	// Confirm baseline: searching "ZyxwvTransitive999" returns ONLY A (neither B nor D in results) with verifiedCtxValue!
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

func TestUnit2ZhixingToolCatalogAndRulesV5Audit(t *testing.T) {
	env := newUnit2StreamingConnectorEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Rules v5 verification.
	if productrules.Version != "ownward.product-rules/v5" {
		t.Fatalf("unexpected productrules.Version: %s", productrules.Version)
	}
	rulesRaw := extractRawHostText(t, hostCall(t, env.session, "ownward_rules", map[string]any{}, true))
	for _, mustHave := range []string{"usable_directly", "client_operation_id", "ownward_forget_request", "ownward_update"} {
		if !strings.Contains(rulesRaw, mustHave) {
			t.Fatalf("ownward_rules missing %q: %s", mustHave, rulesRaw)
		}
	}

	// 2. Zhixing tool catalog audit (length 120..420 <= 2048, exact 9 readOnlyHint=true, schemas).
	wantReadOnly := map[string]bool{
		"ownward_rules":           true,
		"ownward_status":          true,
		"ownward_check":           true,
		"ownward_read":            true,
		"ownward_search":          true,
		"ownward_navigate":        true,
		"ownward_evidence_search": true,
		"ownward_evidence_read":   true,
		"ownward_forget_status":   true,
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
	for _, mutTool := range []string{"ownward_create", "ownward_create_batch", "ownward_update"} {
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

func TestUnit2CLISearchModesDaemonRestartRetryAndBackgroundPreemption(t *testing.T) {
	exe := stageTempOwnwardBinaryWithBundle(t, "")
	cfgRoot := filepath.Join(t.TempDir(), "cfg")
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(cfgRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	env := isolatedZeroQuotaEnv(t, cfgRoot)

	// 1. Seed corpus via MCP connector (which auto-spawns mcp-http) + test 200-item background preemption & daemon restart retry!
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
		if desc, rErr := readSharedMCPDescriptor(filepath.Join(dataDir, "runtime", "mcp-service.json")); rErr == nil {
			_ = shutdownSharedMCP(context.Background(), desc)
		}
	})

	client := mcp.NewClient(&mcp.Implementation{Name: "unit2-e2e-host"}, nil)
	session, err := client.Connect(mcpCtx, &mcp.IOTransport{Reader: stdoutPipe, Writer: stdinPipe}, nil)
	if err != nil {
		t.Fatalf("connect ownward mcp stdio failed: %v (stderr: %s)", err, mcpStderr.String())
	}
	defer session.Close()

	// Seed 300 short items in 15 x create_batch(20) while issuing foreground search & create concurrently!
	for b := 0; b < 15; b++ {
		items := make([]map[string]any, 0, 20)
		for j := 0; j < 20; j++ {
			items = append(items, map[string]any{
				"content": fmt.Sprintf("中立背景短样本 batch-%02d item-%02d 保障词频基数稳定。", b, j),
			})
		}
		hostCall(t, session, "ownward_create_batch", map[string]any{"items": items}, true)
	}
	// Immediate 0ms lexical visibility + foreground preemption while background short-vector worker is active!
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

	// Seed 90 x ~1,400B items with contexts matching "天枢分页核验" so limit=100 overflows 48,000 chars!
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

	// Test Connector Daemon-Restart Retry + non-merging of two un-keyed same-content creates!
	descBefore, err := readSharedMCPDescriptor(filepath.Join(dataDir, "runtime", "mcp-service.json"))
	if err != nil {
		t.Fatalf("expected mcp-service.json from running daemon: %v", err)
	}
	// Shut down the background daemon behind the live stdio connector's back!
	if err := shutdownSharedMCP(context.Background(), descBefore); err != nil {
		t.Fatalf("shutdownSharedMCP failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, pErr := probeSharedMCPStatus(context.Background(), descBefore); pErr != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Now call ownward_create(client_operation_id="op-across-daemon-restart") over the SAME open stdio session!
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
	// Two separate same-content creates WITHOUT client_operation_id MUST create 2 distinct assets!
	dup1 := hostCall(t, session, "ownward_create", map[string]any{"content": "完全相同但无幂等键的两条独立笔记"}, true)
	dup2 := hostCall(t, session, "ownward_create", map[string]any{"content": "完全相同但无幂等键的两条独立笔记"}, true)
	var dOut1, dOut2 struct {
		Result contract.MutationResult `json:"result"`
	}
	_ = decodeTool(dup1, &dOut1)
	_ = decodeTool(dup2, &dOut2)
	if dOut1.Result.Information.ID == dOut2.Result.Information.ID {
		t.Fatalf("two independent same-content creates without client_operation_id merged into %s!", dOut1.Result.Information.ID)
	}

	// Verify CLI --page & --cursor WHILE daemon is running (delegated mode)!
	delegatedPage1Raw := runOwnwardCLI(t, exe, env, "search", "--data-dir", dataDir, "--page", "--query", "天枢分页核验", "--limit", "100")
	var delegatedPage1 contract.SearchPage
	if err := json.Unmarshal([]byte(delegatedPage1Raw), &delegatedPage1); err != nil || !delegatedPage1.Incomplete || !strings.HasPrefix(delegatedPage1.NextCursor, "srch1:") {
		t.Fatalf("delegated CLI search --page expected incomplete SearchPage with srch1:, got err=%v raw=%s", err, delegatedPage1Raw)
	}

	// Now close MCP session & shut down mcp-http so we test pure daemonless direct CLI mode (including Ruling 1: --cursor skips CatchUpShortVectors)!
	_ = session.Close()
	_ = stdinPipe.Close()
	mcpCancel()
	_ = mcpCmd.Wait()
	if descNow, rErr := readSharedMCPDescriptor(filepath.Join(dataDir, "runtime", "mcp-service.json")); rErr == nil {
		_ = shutdownSharedMCP(context.Background(), descNow)
		waitDaemonProcessExited(descNow)
	}

	// Seed 12 un-embedded short items via daemonless CLI create so >8 short items remain un-embedded:
	// page 1 will catch up at most 8, leaving 4 un-embedded; page 2 (--cursor) MUST skip CatchUpShortVectors so derived_epoch does NOT change!
	for i := 0; i < 12; i++ {
		runOwnwardCLI(t, exe, env, "create", "--data-dir", dataDir, "--content", fmt.Sprintf("无守护短向量追赶边界样本 #%02d", i))
	}
	directPage1Raw := runOwnwardCLI(t, exe, env, "search", "--data-dir", dataDir, "--page", "--query", "天枢分页核验", "--limit", "100")
	var directPage1 contract.SearchPage
	if err := json.Unmarshal([]byte(directPage1Raw), &directPage1); err != nil || !directPage1.Incomplete || directPage1.NextCursor == "" {
		t.Fatalf("direct CLI search --page failed: err=%v page=%+v", err, directPage1)
	}
	directPage2Raw := runOwnwardCLI(t, exe, env, "search", "--data-dir", dataDir, "--cursor", directPage1.NextCursor, "--query", "天枢分页核验", "--limit", "100")
	var directPage2 contract.SearchPage
	if err := json.Unmarshal([]byte(directPage2Raw), &directPage2); err != nil || len(directPage2.Results) == 0 {
		t.Fatalf("direct CLI search --cursor failed (did CatchUpShortVectors mutate derived_epoch?): err=%v raw=%s", err, directPage2Raw)
	}

	// Plain CLI `ownward search` without --page/--cursor MUST still return JSON array []SearchResult following cursor up to limit!
	plainArrRaw := runOwnwardCLI(t, exe, env, "search", "--data-dir", dataDir, "--query", "天枢分页核验", "--limit", "100")
	var plainArr []contract.SearchResult
	if err := json.Unmarshal([]byte(plainArrRaw), &plainArr); err != nil || len(plainArr) < 65 {
		t.Fatalf("plain CLI search expected >=65 []SearchResult array items, got err=%v len=%d", err, len(plainArr))
	}
}

func TestUnit2CrossUnitFrozenBinaryHandoffLiveAndRestore(t *testing.T) {
	const frozenPath = `C:\Users\lenovo\AppData\Local\Temp\ownward-unit1-frozen-handoff\bin\ownward.exe`
	const expectedFrozenSHA = "f18f212bffeab39f6fdf880e6f975368ade6242be2f936188e65e1a6fe0c0340"

	rawFrozen, err := os.ReadFile(frozenPath)
	if err != nil {
		t.Skipf("frozen Unit 1 handoff binary not present at %s: %v", frozenPath, err)
	}
	gotSum := sha256.Sum256(rawFrozen)
	if gotHex := hex.EncodeToString(gotSum[:]); gotHex != expectedFrozenSHA {
		t.Fatalf("frozen Unit 1 binary SHA-256 mismatch: got %s want %s", gotHex, expectedFrozenSHA)
	}

	unit1Exe := stageTempOwnwardBinaryWithBundle(t, frozenPath)
	unit2Exe := stageTempOwnwardBinaryWithBundle(t, "")
	cfgRoot := filepath.Join(t.TempDir(), "cfg")
	if err := os.MkdirAll(cfgRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	env := isolatedZeroQuotaEnv(t, cfgRoot)

	liveDir := filepath.Join(t.TempDir(), "unit1-live-store")
	backupZip := filepath.Join(t.TempDir(), "unit1-backup.zip")
	restoredDir := filepath.Join(t.TempDir(), "unit2-restored-store")

	// 1. Use REAL frozen Unit 1 binary (via `ownward mcp` stdio) to populate a v2 store with:
	//    - Indep: valid independent organized asset
	//    - B: base asset
	//    - A: organized asset depending on B (with distinct summary)
	//    - C: qualifies B (invalidating A's organization via B's source_epoch bump!)
	u1Ctx, u1Cancel := context.WithCancel(context.Background())
	u1Cmd := exec.CommandContext(u1Ctx, unit1Exe, "mcp", "--data-dir", liveDir)
	u1Cmd.Env = env
	u1In, err := u1Cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	u1Out, err := u1Cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := u1Cmd.Start(); err != nil {
		t.Fatal(err)
	}
	u1Client := mcp.NewClient(&mcp.Implementation{Name: "unit1-seeder"}, nil)
	u1Sess, err := u1Client.Connect(u1Ctx, &mcp.IOTransport{Reader: u1Out, Writer: u1In}, nil)
	if err != nil {
		u1Cancel()
		t.Fatalf("connect frozen Unit 1 mcp failed: %v", err)
	}

	u1Create := func(content string, rels []domain.ExplicitRelation) string {
		args := map[string]any{"content": content}
		if len(rels) > 0 {
			args["explicit_relations"] = rels
		}
		res := hostCall(t, u1Sess, "ownward_create", args, true)
		var out struct {
			Result contract.MutationResult `json:"result"`
		}
		if err := decodeTool(res, &out); err != nil {
			t.Fatal(err)
		}
		return out.Result.Information.ID
	}

	const indepText = "单元一冻结制品独立长资料 IndepAnchor555：原始权威正文完整保留测试。"
	const bText = "单元一基准配置 BAnchor555：超时 30s"
	const aText = "单元一依赖型资产 AAnchor555：原始正文记录。"
	const cText = "单元一外部更正 CAnchor555：B 超时已改为 90s"
	const indepCtxVal = "unit1-indep-org-active"
	const staleACtxVal = "unit1-stale-a-org-active"

	indepID := u1Create(strings.Repeat(indepText, 8), nil)
	bID := u1Create(bText, nil)
	aID := u1Create(strings.Repeat(aText, 10), nil)

	var readB mcpserver.ReadOutput
	if err := decodeTool(hostCall(t, u1Sess, "ownward_read", map[string]any{"id": bID}, true), &readB); err != nil {
		t.Fatal(err)
	}
	var wIndep, wA mcpserver.SemanticWorkOutput
	_ = decodeTool(hostCall(t, u1Sess, "ownward_semantic_work", map[string]any{"asset_ids": []string{indepID}}, true), &wIndep)
	hostCall(t, u1Sess, "ownward_semantic_submit", map[string]any{
		"submission": semantics.Submission{
			Schema:     semantics.SubmissionSchema,
			WorkID:     wIndep.Work[0].ID,
			AssetID:    indepID,
			Revision:   1,
			Capability: semantics.Capability{ID: "unit1-frozen", Version: "1"},
			Status:     semantics.SubmissionComplete,
			Analysis: semantics.Analysis{
				Summary: "单元一有效独立组织摘要",
				Contexts: []semantics.InferredContext{{
					Key:        "handoff_org",
					Value:      indepCtxVal,
					Confidence: 0.95,
					Evidence:   "原始权威正文",
				}},
			},
		},
	}, true)

	_ = decodeTool(hostCall(t, u1Sess, "ownward_semantic_work", map[string]any{"asset_ids": []string{aID}}, true), &wA)
	hostCall(t, u1Sess, "ownward_semantic_submit", map[string]any{
		"submission": semantics.Submission{
			Schema:      semantics.SubmissionSchema,
			WorkID:      wA.Work[0].ID,
			AssetID:     aID,
			Revision:    1,
			InputAssets: []semantics.CandidateReference{{ID: bID, Revision: 1, Basis: readB.Basis}},
			Capability:  semantics.Capability{ID: "unit1-frozen", Version: "1"},
			Status:      semantics.SubmissionComplete,
			Analysis: semantics.Analysis{
				Summary: "单元一失效组织摘要",
				Contexts: []semantics.InferredContext{{
					Key:        "handoff_org",
					Value:      staleACtxVal,
					Confidence: 0.95,
					Evidence:   "原始正文记录",
				}},
			},
		},
	}, true)

	// Commit C qualifying B in Unit 1!
	cID := u1Create(cText, []domain.ExplicitRelation{{Type: "qualifies", TargetID: bID}})

	// Create .zip backup using frozen Unit 1 binary!
	runOwnwardCLI(t, unit1Exe, env, "backup", "--data-dir", liveDir, "--output", backupZip)

	// Cleanly shut down Unit 1 mcp + daemon before handing off to Unit 2 binary!
	_ = u1Sess.Close()
	_ = u1In.Close()
	u1Cancel()
	_ = u1Cmd.Wait()
	if d1, rErr := readSharedMCPDescriptor(filepath.Join(liveDir, "runtime", "mcp-service.json")); rErr == nil {
		_ = shutdownSharedMCP(context.Background(), d1)
		waitDaemonProcessExited(d1)
	}

	// --- Path ⓐ: Live open of Unit 1 v2 directory directly with Unit 2 binary! ---
	// 1) All 4 authoritative texts 100% intact.
	for _, pair := range [][2]string{
		{indepID, indepText},
		{bID, bText},
		{aID, aText},
		{cID, cText},
	} {
		out := runOwnwardCLI(t, unit2Exe, env, "read", "--data-dir", liveDir, "--id", pair[0])
		if !strings.Contains(out, pair[1]) {
			t.Fatalf("live open read %s missing authoritative text %q: %s", pair[0], pair[1], out)
		}
	}
	// 2) Indep active organization remains directly usable in Unit 2 search!
	liveSearchIndep := runOwnwardCLI(t, unit2Exe, env, "search", "--data-dir", liveDir, "--page", "--query", "IndepAnchor555", "--limit", "5")
	if !strings.Contains(liveSearchIndep, indepCtxVal) {
		t.Fatalf("live open lost valid Unit 1 independent organization context: %s", liveSearchIndep)
	}
	// 3) Stale A organization (invalidated by C qualifying B) MUST NOT leak in Unit 2 search!
	liveSearchA := runOwnwardCLI(t, unit2Exe, env, "search", "--data-dir", liveDir, "--page", "--query", "AAnchor555", "--limit", "5")
	if strings.Contains(liveSearchA, staleACtxVal) {
		t.Fatalf("live open leaked invalidated Unit 1 organization context for A: %s", liveSearchA)
	}

	// --- Path ⓑ: Isolated restore of Unit 1 .zip backup using Unit 2 binary! ---
	runOwnwardCLI(t, unit2Exe, env, "restore", "--backup", backupZip, "--data-dir", restoredDir)

	// 1) Inspect SQLite immediately after restore (before any CLI search runs CatchUpShortVectors):
	//    0 inherited organizations/dependencies, semantic_jobs queued with reason='restored'!
	storesEntries, err := os.ReadDir(filepath.Join(restoredDir, "stores"))
	if err != nil || len(storesEntries) != 1 {
		t.Fatalf("expected 1 store subdir in restoredDir: %v %+v", err, storesEntries)
	}
	restoredDBPath := filepath.Join(restoredDir, "stores", storesEntries[0].Name(), "ownward.sqlite")
	rawDB, err := sql.Open("sqlite", restoredDBPath)
	if err != nil {
		t.Fatal(err)
	}
	var readyOrgCount, orgChunkCount, depCount, restoredJobs int
	if err := rawDB.QueryRow(`SELECT count(*) FROM organizations WHERE status <> 'pending'`).Scan(&readyOrgCount); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.QueryRow(`SELECT count(*) FROM organization_chunks`).Scan(&orgChunkCount); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.QueryRow(`SELECT count(*) FROM dependencies`).Scan(&depCount); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.QueryRow(`SELECT count(*) FROM semantic_jobs WHERE reason='restored'`).Scan(&restoredJobs); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()
	if readyOrgCount != 0 || orgChunkCount != 0 || depCount != 0 || restoredJobs != 4 {
		t.Fatalf("restored SQLite unexpected derived/job state: ready_orgs=%d chunks=%d deps=%d restored_jobs=%d", readyOrgCount, orgChunkCount, depCount, restoredJobs)
	}

	// 2) 100% authoritative texts intact & immediate lexical search works with 0 inherited semantic organizations!
	restoredSearchB := runOwnwardCLI(t, unit2Exe, env, "search", "--data-dir", restoredDir, "--page", "--query", "BAnchor555", "--limit", "5")
	if !strings.Contains(restoredSearchB, bID) {
		t.Fatalf("restored store failed immediate lexical search for BAnchor555: %s", restoredSearchB)
	}
	restoredSearchIndep := runOwnwardCLI(t, unit2Exe, env, "search", "--data-dir", restoredDir, "--page", "--query", "IndepAnchor555", "--limit", "5")
	if !strings.Contains(restoredSearchIndep, indepID) || strings.Contains(restoredSearchIndep, indepCtxVal) {
		t.Fatalf("restored store unexpectedly inherited semantic organization or lost asset: %s", restoredSearchIndep)
	}

	// 3) Connect Unit 2 MCP to restored store, submit a fresh v2 organization on A depending on B, then qualify B again -> source_epoch contract holds!
	u2Ctx, u2Cancel := context.WithCancel(context.Background())
	defer u2Cancel()
	u2Cmd := exec.CommandContext(u2Ctx, unit2Exe, "mcp", "--data-dir", restoredDir)
	u2Cmd.Env = env
	u2In, _ := u2Cmd.StdinPipe()
	u2Out, _ := u2Cmd.StdoutPipe()
	if err := u2Cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = u2In.Close()
		u2Cancel()
		_ = u2Cmd.Wait()
		if d2, rErr := readSharedMCPDescriptor(filepath.Join(restoredDir, "runtime", "mcp-service.json")); rErr == nil {
			_ = shutdownSharedMCP(context.Background(), d2)
		}
	})
	u2Client := mcp.NewClient(&mcp.Implementation{Name: "unit2-restored-verifier"}, nil)
	u2Sess, err := u2Client.Connect(u2Ctx, &mcp.IOTransport{Reader: u2Out, Writer: u2In}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer u2Sess.Close()

	var readRestoredB mcpserver.ReadOutput
	_ = decodeTool(hostCall(t, u2Sess, "ownward_read", map[string]any{"id": bID}, true), &readRestoredB)
	var wRestoredA mcpserver.SemanticWorkOutput
	_ = decodeTool(hostCall(t, u2Sess, "ownward_semantic_work", map[string]any{"asset_ids": []string{aID}}, true), &wRestoredA)
	const freshRestoredCtxVal = "restored-v2-org-active"
	hostCall(t, u2Sess, "ownward_semantic_submit", map[string]any{
		"submission": semantics.Submission{
			Schema:      semantics.SubmissionSchema,
			WorkID:      wRestoredA.Work[0].ID,
			AssetID:     aID,
			Revision:    1,
			InputAssets: []semantics.CandidateReference{{ID: bID, Revision: 1, Basis: readRestoredB.Basis}},
			Capability:  semantics.Capability{ID: "unit2-fresh", Version: "1"},
			Status:      semantics.SubmissionComplete,
			Analysis: semantics.Analysis{
				Summary: "恢复后新建 v2 组织摘要",
				Contexts: []semantics.InferredContext{{
					Key:        "restored_org",
					Value:      freshRestoredCtxVal,
					Confidence: 0.95,
					Evidence:   "原始正文记录",
				}},
			},
		},
	}, true)
	afterSubmitRaw := extractRawHostText(t, hostCall(t, u2Sess, "ownward_search", map[string]any{"query": "AAnchor555", "limit": 5}, true))
	if !strings.Contains(afterSubmitRaw, freshRestoredCtxVal) {
		t.Fatalf("expected fresh v2 organization context on restored store, got: %s", afterSubmitRaw)
	}
	// Qualify B once more -> freshRestoredCtxVal MUST immediately invalidate via source_epoch!
	hostCall(t, u2Sess, "ownward_create", map[string]any{
		"content": "恢复库二次更正：B 超时调整为 120s",
		"explicit_relations": []domain.ExplicitRelation{{
			Type:     "qualifies",
			TargetID: bID,
		}},
	}, true)
	afterQualifyRaw := extractRawHostText(t, hostCall(t, u2Sess, "ownward_search", map[string]any{"query": "AAnchor555", "limit": 5}, true))
	if strings.Contains(afterQualifyRaw, freshRestoredCtxVal) {
		t.Fatalf("restored store v2 organization failed to invalidate on new qualification! raw=%s", afterQualifyRaw)
	}
}

func waitDaemonProcessExited(desc *sharedMCPDescriptor) {
	if desc == nil {
		return
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, probeErr := probeSharedMCPStatus(context.Background(), desc)
		if probeErr != nil && (desc.PID <= 0 || desc.PID == os.Getpid() || checkProcessLiveness(desc.PID) == processLivenessDead) {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
}

// TestHelperFaultDaemonSubprocess runs an isolated real controlHTTPServer that
// commits product/create to SQLite and immediately aborts the process before
// sending the first HTTP response byte, reproducing R1 Blocker #1 deterministically.
func TestHelperFaultDaemonSubprocess(t *testing.T) {
	if os.Getenv("OWNWARD_TEST_FAULT_DAEMON") != "1" {
		return
	}
	dataDir := os.Getenv("OWNWARD_TEST_FAULT_DATA_DIR")
	readyFile := os.Getenv("OWNWARD_TEST_FAULT_READY_FILE")

	rt, err := openRuntimeForFaultTest(dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "openRuntimeForFaultTest: %v\n", err)
		os.Exit(2)
	}
	const bearerTok = "fault-daemon-bearer-token"
	const ctrlTok = "fault-daemon-ctrl-token"
	svcIdentity := "sha256:" + strings.Repeat("f", 64)
	secured := &controlHTTPServer{
		server:          productServer(rt),
		control:         rt.UserControl(),
		product:         rt.Management(),
		kernel:          rt.UnderlyingKernel(),
		runtime:         rt,
		generation:      rt.OperationGeneration,
		dataDir:         dataDir,
		serviceIdentity: svcIdentity,
		controlToken:    ctrlTok,
	}
	baseHandler := bearerTokenHandler(secured.HTTPHandler(), bearerTok)
	faultHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/__ownward/service" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"service_identity":     svcIdentity,
				"composition_identity": rt.Composition().Composition,
				"admitting":            "true",
			})
			return
		}
		if r.URL.Path == controlPrefix+"product/create" {
			// Capture the response in memory so s.product.Create commits 100% durably to SQLite,
			// then close resources and exit immediately BEFORE sending a single HTTP byte!
			rec := httptest.NewRecorder()
			baseHandler.ServeHTTP(rec, r)
			if rec.Code >= 200 && rec.Code < 300 {
				_ = os.Remove(filepath.Join(dataDir, "runtime", "mcp-service.json"))
				_ = os.Remove(filepath.Join(dataDir, "runtime", "mcp-control.json"))
				_ = rt.Close()
				os.Exit(0)
			}
		}
		baseHandler.ServeHTTP(w, r)
	})

	srv := httptest.NewUnstartedServer(faultHandler)
	srv.Start()
	defer srv.Close()

	dataID, err := computeDataIdentity(dataDir)
	if err != nil {
		os.Exit(2)
	}
	desc := &sharedMCPDescriptor{
		Schema:          "ownward.shared-mcp/v1",
		PID:             os.Getpid(),
		Endpoint:        srv.URL,
		BearerToken:     bearerTok,
		ServiceIdentity: svcIdentity,
		DataIdentity:    dataID,
		StartedAt:       time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := atomicWriteSharedMCPDescriptor(filepath.Join(dataDir, "runtime", "mcp-service.json"), desc); err != nil {
		os.Exit(2)
	}
	_ = os.WriteFile(readyFile, []byte(srv.URL), 0o600)
	time.Sleep(30 * time.Second)
}

func openRuntimeForFaultTest(dataDir string) (*assembly.Runtime, error) {
	bundleDir, err := filepath.Abs(filepath.Join("..", "..", "dist", "isolated-vector-bundle"))
	if err != nil {
		return nil, err
	}
	return assembly.Open(assembly.Request{
		DataDir:          dataDir,
		ProductSemantics: assembly.Collaborative,
		VectorBundleDir:  bundleDir,
	})
}

func countStoreAssetsAndReceipts(t *testing.T, dataDir string) (int, int) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dataDir, "stores"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 store subdir in %s: %v %+v", dataDir, err, entries)
	}
	dbPath := filepath.Join(dataDir, "stores", entries[0].Name(), "ownward.sqlite")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	var assets, receipts int
	if err := rawDB.QueryRow(`SELECT count(*) FROM live_assets WHERE deleted=0`).Scan(&assets); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.QueryRow(`SELECT count(*) FROM operation_receipts`).Scan(&receipts); err != nil {
		t.Fatal(err)
	}
	return assets, receipts
}

func startFaultDaemonHelper(t *testing.T, env []string, dataDir string) *exec.Cmd {
	t.Helper()
	readyFile := filepath.Join(t.TempDir(), "fault-ready.txt")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperFaultDaemonSubprocess$")
	cmd.Env = append(append([]string(nil), env...),
		"OWNWARD_TEST_FAULT_DAEMON=1",
		"OWNWARD_TEST_FAULT_DATA_DIR="+dataDir,
		"OWNWARD_TEST_FAULT_READY_FILE="+readyFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fault daemon helper: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			return cmd
		}
		time.Sleep(30 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	t.Fatal("fault daemon helper did not become ready")
	return nil
}

func TestUnit2R2CommitDropNoDuplicateDirectHTTPAndLegacyMetaReplay(t *testing.T) {
	unit2Exe := stageTempOwnwardBinaryWithBundle(t, "")
	cfgRoot := filepath.Join(t.TempDir(), "cfg")
	if err := os.MkdirAll(cfgRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	env := isolatedZeroQuotaEnv(t, cfgRoot)

	// --- 1. R1 Blocker #1a: Un-keyed CLI `create` when daemon commits & exits before 1st HTTP byte -> 1 asset, 1 receipt! ---
	dropDirUnkeyed := filepath.Join(t.TempDir(), "drop-unkeyed")
	faultCmd1 := startFaultDaemonHelper(t, env, dropDirUnkeyed)
	outUnkeyed := runOwnwardCLI(t, unit2Exe, env, "create", "--data-dir", dropDirUnkeyed, "--content", "无显式键守护已提交断响应测试")
	_ = faultCmd1.Wait()
	if !strings.Contains(outUnkeyed, "无显式键守护已提交断响应测试") {
		t.Fatalf("unexpected CLI output on unkeyed commit-drop recovery: %s", outUnkeyed)
	}
	if assets, receipts := countStoreAssetsAndReceipts(t, dropDirUnkeyed); assets != 1 || receipts != 1 {
		t.Fatalf("R1 Blocker #1a FAILED: expected (1 asset, 1 receipt) after unkeyed commit-drop, got (%d assets, %d receipts)", assets, receipts)
	}

	// --- 2. R1 Blocker #1b: Keyed CLI `create --operation-id` under identical commit-drop -> 1 asset, 1 receipt! ---
	dropDirKeyed := filepath.Join(t.TempDir(), "drop-keyed")
	faultCmd2 := startFaultDaemonHelper(t, env, dropDirKeyed)
	outKeyed := runOwnwardCLI(t, unit2Exe, env, "create", "--data-dir", dropDirKeyed, "--operation-id", "explicit-drop-op-1", "--content", "显式键守护已提交断响应测试")
	_ = faultCmd2.Wait()
	if !strings.Contains(outKeyed, "显式键守护已提交断响应测试") {
		t.Fatalf("unexpected CLI output on keyed commit-drop recovery: %s", outKeyed)
	}
	if assets, receipts := countStoreAssetsAndReceipts(t, dropDirKeyed); assets != 1 || receipts != 1 {
		t.Fatalf("R1 Blocker #1b FAILED: expected (1 asset, 1 receipt) after keyed commit-drop, got (%d assets, %d receipts)", assets, receipts)
	}

	// --- 3. R1 Blocker #1c: Two intentional separate un-keyed CLI `create` calls with identical content -> 2 assets, 2 receipts! ---
	intentDir := filepath.Join(t.TempDir(), "intentional-twice")
	runOwnwardCLI(t, unit2Exe, env, "create", "--data-dir", intentDir, "--content", "两次有意同文新建必须得到两条资产")
	runOwnwardCLI(t, unit2Exe, env, "create", "--data-dir", intentDir, "--content", "两次有意同文新建必须得到两条资产")
	if assets, receipts := countStoreAssetsAndReceipts(t, intentDir); assets != 2 || receipts != 2 {
		t.Fatalf("expected (2 assets, 2 receipts) for two intentional CLI creates, got (%d, %d)", assets, receipts)
	}

	// --- 4. R1 Major #2a: Raw direct Streamable HTTP MCP client (NO X-Ownward-Operation header, NO _meta, NO client_operation_id)! ---
	connEnv := newUnit2StreamingConnectorEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// Plain HTTP round-tripper setting ONLY Authorization Bearer (strictly NO X-Ownward-Operation / Generation header!).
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

	// Conflicting _meta vs client_operation_id on direct HTTP MUST still be rejected!
	conflictRes, cErr := rawHTTPSess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ownward_create",
		Arguments: map[string]any{"client_operation_id": "field-op-1", "content": "冲突检查"},
		Meta:      mcp.Meta{"ownward/operation": "meta-op-2"},
	})
	if cErr == nil && (conflictRes == nil || !conflictRes.IsError) {
		t.Fatalf("expected conflicting _meta and client_operation_id on direct HTTP to fail, got %+v", conflictRes)
	}

	// --- 5. R1 Major #2b: Frozen Unit 1 writes _meta + organization_mode=deferred-v1 -> Unit 2 replays identical payload cleanly! ---
	const frozenPath = `C:\Users\lenovo\AppData\Local\Temp\ownward-unit1-frozen-handoff\bin\ownward.exe`
	if _, sErr := os.Stat(frozenPath); sErr == nil {
		u1Exe := stageTempOwnwardBinaryWithBundle(t, frozenPath)
		legacyReplayDir := filepath.Join(t.TempDir(), "u1-meta-deferred-replay")

		// Start frozen Unit 1 mcp-http directly so we send explicit _meta["ownward/operation"] + organization_mode="deferred-v1"!
		u1DaemonCtx, u1DaemonCancel := context.WithCancel(context.Background())
		u1DaemonCmd := exec.CommandContext(u1DaemonCtx, u1Exe, "mcp-http", "--data-dir", legacyReplayDir, "--listen", "127.0.0.1:0", "--token", "u1-leg-tok")
		u1DaemonCmd.Env = env
		var u1Stdout bytes.Buffer
		u1DaemonCmd.Stdout = &u1Stdout
		if err := u1DaemonCmd.Start(); err != nil {
			t.Fatal(err)
		}
		var u1Endpoint string
		for i := 0; i < 100; i++ {
			var parsed map[string]string
			if json.Unmarshal(u1Stdout.Bytes(), &parsed) == nil && parsed["endpoint"] != "" {
				u1Endpoint = parsed["endpoint"]
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if u1Endpoint == "" {
			u1DaemonCancel()
			t.Fatal("frozen Unit 1 mcp-http did not emit endpoint")
		}
		u1HTTP := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				c := r.Clone(r.Context())
				c.Header = r.Header.Clone()
				c.Header.Set("Authorization", "Bearer u1-leg-tok")
				return http.DefaultTransport.RoundTrip(c)
			}),
		}
		u1Sess, err := mcp.NewClient(&mcp.Implementation{Name: "u1-client"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             u1Endpoint,
			HTTPClient:           u1HTTP,
			DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			u1DaemonCancel()
			t.Fatalf("connect Unit 1 mcp-http failed: %v", err)
		}
		u1CallRes, err := u1Sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "ownward_create",
			Arguments: map[string]any{
				"content":           "单元一历史 deferred-v1 回执跨版本重放测试",
				"organization_mode": "deferred-v1",
			},
			Meta: mcp.Meta{"ownward/operation": "u1-explicit-meta-op", "ownward/generation": "1"},
		})
		if err != nil || u1CallRes == nil || u1CallRes.IsError {
			u1DaemonCancel()
			t.Fatalf("Unit 1 create with _meta + deferred-v1 failed: err=%v res=%+v", err, u1CallRes)
		}
		var u1Created struct {
			Result contract.MutationResult `json:"result"`
		}
		_ = decodeTool(u1CallRes, &u1Created)
		_ = u1Sess.Close()
		u1DaemonCancel()
		_ = u1DaemonCmd.Wait()

		// Now open the SAME store with Unit 2 mcp-http and send the EXACT SAME _meta + organization_mode="deferred-v1"!
		u2DaemonCtx, u2DaemonCancel := context.WithCancel(context.Background())
		defer u2DaemonCancel()
		u2DaemonCmd := exec.CommandContext(u2DaemonCtx, unit2Exe, "mcp-http", "--data-dir", legacyReplayDir, "--listen", "127.0.0.1:0", "--token", "u2-leg-tok")
		u2DaemonCmd.Env = env
		var u2Stdout bytes.Buffer
		u2DaemonCmd.Stdout = &u2Stdout
		if err := u2DaemonCmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			u2DaemonCancel()
			_ = u2DaemonCmd.Wait()
		}()
		var u2Endpoint string
		for i := 0; i < 100; i++ {
			var parsed map[string]string
			if json.Unmarshal(u2Stdout.Bytes(), &parsed) == nil && parsed["endpoint"] != "" {
				u2Endpoint = parsed["endpoint"]
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		u2HTTP := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				c := r.Clone(r.Context())
				c.Header = r.Header.Clone()
				c.Header.Set("Authorization", "Bearer u2-leg-tok")
				return http.DefaultTransport.RoundTrip(c)
			}),
		}
		u2Sess, err := mcp.NewClient(&mcp.Implementation{Name: "u2-client"}, nil).Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             u2Endpoint,
			HTTPClient:           u2HTTP,
			DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			t.Fatalf("connect Unit 2 mcp-http failed: %v", err)
		}
		defer u2Sess.Close()

		u2ReplayRes, err := u2Sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "ownward_create",
			Arguments: map[string]any{
				"content":           "单元一历史 deferred-v1 回执跨版本重放测试",
				"organization_mode": "deferred-v1",
			},
			Meta: mcp.Meta{"ownward/operation": "u1-explicit-meta-op", "ownward/generation": "1"},
		})
		if err != nil || u2ReplayRes == nil || u2ReplayRes.IsError {
			t.Fatalf("R1 Major #2b FAILED: Unit 2 rejected exact replay of Unit 1 deferred-v1 receipt: err=%v res=%s", err, extractRawHostText(t, u2ReplayRes))
		}
		var u2Replayed struct {
			Result contract.MutationResult `json:"result"`
		}
		_ = decodeTool(u2ReplayRes, &u2Replayed)
		if u2Replayed.Result.Information.ID != u1Created.Result.Information.ID || u2Replayed.Result.Information.Revision != 1 {
			t.Fatalf("Unit 2 replay returned different asset: got %+v want %+v", u2Replayed.Result, u1Created.Result)
		}

		// Altered content with same _meta ID MUST still fail with "同一操作不能更换内容"!
		u2TamperRes, tErr := u2Sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "ownward_create",
			Arguments: map[string]any{
				"content":           "被篡改的不同内容",
				"organization_mode": "deferred-v1",
			},
			Meta: mcp.Meta{"ownward/operation": "u1-explicit-meta-op", "ownward/generation": "1"},
		})
		if tErr == nil && (u2TamperRes == nil || !u2TamperRes.IsError || !strings.Contains(extractRawHostText(t, u2TamperRes), "同一操作不能更换内容")) {
			t.Fatalf("expected tampered content on legacy receipt ID to fail with 同一操作不能更换内容, got err=%v res=%+v", tErr, u2TamperRes)
		}
		_ = u2Sess.Close()
		u2DaemonCancel()
		_ = u2DaemonCmd.Wait()
		if assets, receipts := countStoreAssetsAndReceipts(t, legacyReplayDir); assets != 1 || receipts != 1 {
			t.Fatalf("expected (1 asset, 1 receipt) in legacyReplayDir, got (%d, %d)", assets, receipts)
		}
	}
}

func TestUnit2R3GenerationBarrierOn503AndUncertainRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	unit2Exe := stageTempOwnwardBinaryWithBundle(t, "")
	cfgRoot := filepath.Join(t.TempDir(), "cfg")
	if err := os.MkdirAll(cfgRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	env := isolatedZeroQuotaEnv(t, cfgRoot)

	activeStoreDBPath := func(t *testing.T, dataDir string) string {
		t.Helper()
		rawStorage, err := os.ReadFile(filepath.Join(dataDir, "storage.json"))
		if err != nil {
			t.Fatal(err)
		}
		var ptr struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(rawStorage, &ptr); err != nil || ptr.ID == "" {
			t.Fatalf("parse storage.json: %v %+v", err, ptr)
		}
		return filepath.Join(dataDir, "stores", ptr.ID, "ownward.sqlite")
	}

	bumpStoreOperationGeneration := func(t *testing.T, dataDir string) {
		t.Helper()
		rawDB, err := sql.Open("sqlite", activeStoreDBPath(t, dataDir))
		if err != nil {
			t.Fatal(err)
		}
		defer rawDB.Close()
		if _, err := rawDB.Exec(`UPDATE store_meta SET value=value+1 WHERE key='operation_generation'`); err != nil {
			t.Fatalf("bump operation_generation: %v", err)
		}
	}

	svcIdentity := "sha256:" + strings.Repeat("a", 64)
	writeFakeLiveDaemonDescriptor := func(t *testing.T, dataDir, endpoint, tok string, pid int) string {
		t.Helper()
		dataID, err := computeDataIdentity(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		descPath := filepath.Join(dataDir, "runtime", "mcp-service.json")
		desc := &sharedMCPDescriptor{
			Schema:          "ownward.shared-mcp/v1",
			PID:             pid,
			Endpoint:        endpoint,
			BearerToken:     tok,
			ServiceIdentity: svcIdentity,
			DataIdentity:    dataID,
			StartedAt:       time.Now().UTC().Format(time.RFC3339Nano),
		}
		if err := atomicWriteSharedMCPDescriptor(descPath, desc); err != nil {
			t.Fatal(err)
		}
		return descPath
	}

	// Initialize an isolated v2 store with 1 baseline asset (rev 1) so we can test BOTH `create` and `update`!
	barrierDir := filepath.Join(t.TempDir(), "gen-barrier-503")
	seedOut := runOwnwardCLI(t, unit2Exe, env, "create", "--data-dir", barrierDir, "--content", "基线修订一资产")
	var seedRes contract.MutationResult
	if err := json.Unmarshal([]byte(seedOut), &seedRes); err != nil {
		t.Fatalf("unmarshal seedRes (%q): %v", seedOut, err)
	}
	baseID := seedRes.Information.ID

	// --- Subcase 1: Persistent 503 on GET /generation while daemon is alive -> CLI MUST NOT send POST /product/create or cross barrier! ---
	var postCreateHits atomic.Int32
	srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case sharedMCPStatusPath:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"service_identity": svcIdentity,
				"admitting":        "true",
			})
		case controlPrefix + "generation":
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		case controlPrefix + "product/create", controlPrefix + "product/update":
			postCreateHits.Add(1)
			http.Error(w, "should never be called without valid generation", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	descPath := writeFakeLiveDaemonDescriptor(t, barrierDir, srv503.URL, "tok-503", os.Getpid())

	c1 := exec.CommandContext(ctx, unit2Exe, "create", "--data-dir", barrierDir, "--content", "503阻断创建测试")
	c1.Env = env
	if out, err := c1.CombinedOutput(); err == nil {
		t.Fatalf("expected CLI create to fail when live daemon returns 503 on /generation, got exit 0: %s", string(out))
	}
	u1 := exec.CommandContext(ctx, unit2Exe, "update", "--data-dir", barrierDir, "--id", baseID, "--revision", "1", "--content", "503阻断更新测试")
	u1.Env = env
	if out, err := u1.CombinedOutput(); err == nil {
		t.Fatalf("expected CLI update to fail when live daemon returns 503 on /generation, got exit 0: %s", string(out))
	}
	if postCreateHits.Load() != 0 {
		t.Fatalf("CLI sent %d mutation requests despite failing to obtain non-zero generation!", postCreateHits.Load())
	}
	srv503.Close()
	_ = os.Remove(descPath)
	if assets, receipts := countStoreAssetsAndReceipts(t, barrierDir); assets != 1 || receipts != 1 {
		t.Fatalf("expected only baseline (1 asset, 1 receipt) after 503 rejection, got (%d, %d)", assets, receipts)
	}

	// --- Subcase 2: First GET /generation returns 503, retry returns current gen, then POST /product/create & /update drop before commit while generation advances +1 -> direct fallback MUST reject with ErrOperationExpired (0 new assets)! ---
	runDropBeforeCommitAndBump := func(subcmd []string) {
		var genCalls atomic.Int32
		var mutDrops atomic.Int32
		var descFile string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case sharedMCPStatusPath:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{
					"service_identity": svcIdentity,
					"admitting":        "true",
				})
			case controlPrefix + "generation":
				if genCalls.Add(1) == 1 {
					http.Error(w, "transient 503 on first generation fetch", http.StatusServiceUnavailable)
					return
				}
				rawDB, err := sql.Open("sqlite", activeStoreDBPath(t, barrierDir))
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				var curGen uint64
				_ = rawDB.QueryRow(`SELECT value FROM store_meta WHERE key='operation_generation'`).Scan(&curGen)
				_ = rawDB.Close()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]uint64{"generation": curGen})
			case controlPrefix + "product/create", controlPrefix + "product/update":
				mutDrops.Add(1)
				// Simulate daemon disconnecting BEFORE committing, and operation_generation advancing +1 before direct fallback!
				_ = os.Remove(descFile)
				bumpStoreOperationGeneration(t, barrierDir)
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, hErr := hj.Hijack()
					if hErr == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
			}
		}))
		defer srv.Close()
		descFile = writeFakeLiveDaemonDescriptor(t, barrierDir, srv.URL, "tok-drop", os.Getpid())

		cmd := exec.CommandContext(ctx, unit2Exe, subcmd...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("R2 Major #1 FAILED: in-flight CLI %v crossed generation barrier and exited 0: %s", subcmd, string(out))
		}
		if genCalls.Load() != 2 || mutDrops.Load() != 1 {
			t.Fatalf("expected genCalls=2 and mutDrops=1 for %v, got genCalls=%d mutDrops=%d", subcmd, genCalls.Load(), mutDrops.Load())
		}
	}

	runDropBeforeCommitAndBump([]string{"create", "--data-dir", barrierDir, "--content", "跨代次屏障偷渡创建反例"})
	runDropBeforeCommitAndBump([]string{"update", "--data-dir", barrierDir, "--id", baseID, "--revision", "1", "--content", "跨代次屏障偷渡更新反例"})

	if assets, receipts := countStoreAssetsAndReceipts(t, barrierDir); assets != 1 || receipts != 1 {
		t.Fatalf("expected zero barrier-crossing mutations (still 1 asset, 1 receipt), got (%d, %d)", assets, receipts)
	}
	readOutStr := runOwnwardCLI(t, unit2Exe, env, "read", "--data-dir", barrierDir, "--id", baseID)
	var readOut cliReadResponse
	_ = json.Unmarshal([]byte(readOutStr), &readOut)
	if readOut.Information.Revision != 1 || readOut.Information.Content != "基线修订一资产" {
		t.Fatalf("baseline asset was mutated across generation barrier: %+v", readOut.Information)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
