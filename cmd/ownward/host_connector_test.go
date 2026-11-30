package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	descriptor   *sharedMCPDescriptor
	controlToken string
	root         string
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
	c := informationcontrol.New(a)
	p := informationcontrol.NewProduct(kernel, c)
	t.Cleanup(func() {
		p.Close()
		_ = kernel.Close()
		_ = store.Close()
	})
	service := controlHTTPServer{
		server:       mcpserver.New(p, "test"),
		control:      c,
		product:      p,
		kernel:       kernel,
		generation:   func() uint64 { g, _ := store.OperationGeneration(context.Background()); return g },
		dataDir:      root,
		controlToken: "test-control-token-v2",
	}
	httpServer := httptest.NewServer(bearerTokenHandler(service.HTTPHandler(), "transport-only-test-token"))
	t.Cleanup(httpServer.Close)
	return hostFixture{
		control:      c,
		product:      p,
		kernel:       kernel,
		descriptor:   &sharedMCPDescriptor{Endpoint: httpServer.URL, BearerToken: "transport-only-test-token"},
		controlToken: "test-control-token-v2",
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
	upstream := mcp.NewClient(&mcp.Implementation{Name: "connector"}, nil)
	httpClient := &http.Client{Transport: bearerTransport{token: f.descriptor.BearerToken, base: http.DefaultTransport}}
	us, err := upstream.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: f.descriptor.Endpoint, HTTPClient: httpClient, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = us.Close() })
	proxy := mcp.NewServer(&mcp.Implementation{Name: "ownward"}, nil)
	h.addMaterialTool(proxy, func(ctx context.Context, refs []string) ([]contract.InformationCheck, error) {
		result, err := us.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_check", Arguments: map[string]any{"bases": refs}})
		if err != nil {
			return nil, err
		}
		var out struct {
			Results []contract.InformationCheck `json:"results"`
		}
		err = decodeTool(result, &out)
		return out.Results, err
	})
	for tool, err := range us.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		copyOfTool := *tool
		proxy.AddTool(&copyOfTool, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return h.call(ctx, r, us)
		})
	}
	ct, st := mcp.NewInMemoryTransports()
	ss, err := proxy.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: name}, nil)
	session, err := client.Connect(ctx, ct, nil)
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

func TestHostZeroSetupConnectAndForgetProposalIsolation(t *testing.T) {
	f := newHostFixture(t)
	// Connect with empty client capabilities (no Elicitation support required).
	session, h := f.connect(t, "zhixing-like-host")
	result := hostCall(t, session, "ownward_create", map[string]any{"content": "isolated forget fixture"}, true)
	var output struct {
		Result contract.MutationResult `json:"result"`
	}
	if err := decodeTool(result, &output); err != nil {
		t.Fatal(err)
	}
	value := output.Result

	again, h2 := f.connect(t, "second-same-user-host")
	hostCall(t, again, "ownward_read", map[string]any{"id": value.Information.ID}, true)
	if h2.system == "" || h2.system != h.system {
		t.Fatalf("reconnect changed system identity: %q vs %q", h.system, h2.system)
	}

	// Propose forget via MCP: purely non-deleting, returns preview + instruction, never exposes confirm_code!
	propRes := hostCall(t, session, "ownward_forget_request", contract.ForgetRequest{
		ID:      "forget-fixture",
		Targets: []contract.AssetVersion{{ID: value.Information.ID, Revision: 1}},
	}, true)
	rawJSON, _ := json.Marshal(propRes.StructuredContent)
	if bytes.Contains(rawJSON, []byte("confirm_code")) {
		t.Fatalf("MCP forget proposal leaked confirm_code: %s", rawJSON)
	}
	var rec struct {
		Receipt contract.ForgetReceipt `json:"receipt"`
	}
	if err := decodeTool(propRes, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Receipt.Status != "awaiting_owner_confirmation" || len(rec.Receipt.Preview) != 1 || !strings.Contains(rec.Receipt.Instruction, "ownward forget --approve forget-fixture") {
		t.Fatalf("unexpected proposal receipt: %#v", rec.Receipt)
	}
	// Proposed asset remains 100% live and readable!
	hostCall(t, session, "ownward_read", map[string]any{"id": value.Information.ID}, true)

	// Service bearer_token without control_token MUST receive 403 Forbidden on forget/inspect and forget/decide!
	for _, path := range []string{"forget/inspect", "forget/decide", "backup", "maintain", "rebuild"} {
		req, err := http.NewRequest(http.MethodPost, f.descriptor.Endpoint+controlPrefix+path, strings.NewReader(`{}`))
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
			t.Fatalf("%s accepted service bearer_token without control_token: status=%d", path, resp.StatusCode)
		}
	}
}

func TestHostConnectorStreamingForgetConfirmsAndBlocksResurrection(t *testing.T) {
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
	c := informationcontrol.New(a)
	p := informationcontrol.NewProduct(kernel, c)
	t.Cleanup(func() {
		p.Close()
		_ = kernel.Close()
		_ = store.Close()
	})
	streamServer := mcpserver.NewStreamingStorage(kernel, "test", scratch, budget, 256*resourcebudget.MiB)
	const ctrlTok = "streaming-control-token-v2"
	service := controlHTTPServer{
		server:       streamServer,
		control:      c,
		product:      p,
		kernel:       kernel,
		generation:   func() uint64 { g, _ := store.OperationGeneration(context.Background()); return g },
		dataDir:      root,
		controlToken: ctrlTok,
	}
	httpServer := httptest.NewServer(bearerTokenHandler(service.HTTPHandler(), "transport-only-test-token"))
	t.Cleanup(httpServer.Close)
	descriptor := &sharedMCPDescriptor{Endpoint: httpServer.URL, BearerToken: "transport-only-test-token"}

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

	client := mcp.NewClient(&mcp.Implementation{Name: "streaming-host"}, nil)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: clientRead, Writer: clientWrite}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	createRes := hostCall(t, session, "ownward_create", map[string]any{"content": "AmberZephyr streaming forget target"}, true)
	var created struct {
		Result contract.MutationResult `json:"result"`
	}
	if err := decodeTool(createRes, &created); err != nil {
		t.Fatal(err)
	}
	aid := created.Result.Information.ID

	// 1. Propose and decline -> asset stays live and cannot be flipped to approve!
	hostCall(t, session, "ownward_forget_request", contract.ForgetRequest{
		ID:      "declined-op",
		Targets: []contract.AssetVersion{{ID: aid, Revision: 1}},
	}, true)
	var decRec contract.ForgetReceipt
	if err := callLiveDaemonJSON(ctx, descriptor.Endpoint, descriptor.BearerToken, ctrlTok, "forget/decide", cliForgetDecideRequest{
		ID:      "declined-op",
		Approve: false,
	}, &decRec); err != nil || decRec.Status != "declined" {
		t.Fatalf("decline failed: %v %#v", err, decRec)
	}
	if err := callLiveDaemonJSON(ctx, descriptor.Endpoint, descriptor.BearerToken, ctrlTok, "forget/decide", cliForgetDecideRequest{
		ID:      "declined-op",
		Approve: true,
	}, &decRec); err == nil {
		t.Fatal("declined forget operation allowed flip to approve")
	}
	hostCall(t, session, "ownward_read", map[string]any{"id": aid}, true)

	// 2. Propose new op, inspect with control_token, approve with confirm_code -> asset erased and unresurrected across rebuild!
	forgetRes := hostCall(t, session, "ownward_forget_request", contract.ForgetRequest{
		ID:      "streaming-forget-op",
		Targets: []contract.AssetVersion{{ID: aid, Revision: 1}},
	}, true)
	var op struct {
		Receipt contract.ForgetReceipt `json:"receipt"`
	}
	if err := decodeTool(forgetRes, &op); err != nil {
		t.Fatal(err)
	}
	if op.Receipt.Status != "awaiting_owner_confirmation" {
		t.Fatalf("expected awaiting_owner_confirmation, got %s", op.Receipt.Status)
	}
	var detail cliForgetInspectResponse
	if err := callLiveDaemonJSON(ctx, descriptor.Endpoint, descriptor.BearerToken, ctrlTok, "forget/inspect", cliForgetInspectRequest{ID: "streaming-forget-op"}, &detail); err != nil || len(detail.ConfirmCode) != 8 {
		t.Fatalf("inspect forget failed: %v %#v", err, detail)
	}
	if err := callLiveDaemonJSON(ctx, descriptor.Endpoint, descriptor.BearerToken, ctrlTok, "forget/decide", cliForgetDecideRequest{
		ID:          "streaming-forget-op",
		Approve:     true,
		ConfirmCode: "00000000",
	}, &decRec); err == nil {
		t.Fatal("wrong confirm_code was accepted")
	}
	if err := callLiveDaemonJSON(ctx, descriptor.Endpoint, descriptor.BearerToken, ctrlTok, "forget/decide", cliForgetDecideRequest{
		ID:          "streaming-forget-op",
		Approve:     true,
		ConfirmCode: detail.ConfirmCode,
	}, &decRec); err != nil {
		t.Fatalf("approve forget failed: %v", err)
	}
	if decRec.Status != "stopping" && decRec.Status != "cleaning" && decRec.Status != "completed" {
		t.Fatalf("unexpected approved status: %s", decRec.Status)
	}

	hostCall(t, session, "ownward_read", map[string]any{"id": aid}, false)
	if _, err := kernel.Maintain(boundedstore.WithRebuildAccess(ctx), true); err != nil {
		t.Fatal(err)
	}
	hostCall(t, session, "ownward_read", map[string]any{"id": aid}, false)
	statusRes := hostCall(t, session, "ownward_forget_status", map[string]any{"id": "streaming-forget-op"}, true)
	var finalStatus struct {
		Receipt contract.ForgetReceipt `json:"receipt"`
	}
	if err := decodeTool(statusRes, &finalStatus); err != nil || finalStatus.Receipt.Status != "completed" {
		t.Fatalf("expected ownward_forget_status completed, got %v %#v", err, finalStatus.Receipt)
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
	a, err := store.OpenControlAuthority(ctx, initState)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	kernel := &core.StreamingAssets{Store: store, Budget: budget, Scratch: scratch, DiskBytes: 256 * resourcebudget.MiB, Embedder: vec}
	c := informationcontrol.New(a)
	p := informationcontrol.NewProduct(kernel, c)
	t.Cleanup(func() {
		p.Close()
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
	httpServer := httptest.NewServer(bearerTokenHandler(service.HTTPHandler(), "bearer-major3"))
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

	// Create A first, open A's semantic work BEFORE creating B so B is strictly an extra (non-candidate) input_asset!
	assetA := createAsset("星河项目主配置说明：参见补充端口记录", nil)
	var workOut mcpserver.SemanticWorkOutput
	if err := decodeTool(hostCall(t, session, "ownward_semantic_work", map[string]any{"asset_ids": []string{assetA}}, true), &workOut); err != nil || len(workOut.Work) != 1 {
		t.Fatalf("semantic_work A failed: %v %+v", err, workOut)
	}
	workID := workOut.Work[0].ID

	// Now create supplemental asset B (rev 1) and read it via ownward_read (getting basisB1 at source_epoch=1).
	assetB := createAsset("星河数据库监听端口为 5432", nil)
	var readB1 mcpserver.ReadOutput
	if err := decodeTool(hostCall(t, session, "ownward_read", map[string]any{"id": assetB}, true), &readB1); err != nil || readB1.Basis == "" {
		t.Fatalf("read B1 failed: %v %+v", err, readB1)
	}

	// Create C qualifying B -> B stays at revision 1, while B's source_epoch advances from 1 to 2!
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

	// 1. Extra input B WITHOUT basis (exact R1 Major 3 reproduction) -> MUST FAIL on missing basis!
	r1 := hostCall(t, session, "ownward_semantic_submit", makeSubmission(semantics.CandidateReference{ID: assetB, Revision: 1}), false)
	if msg := extractToolErr(r1); !strings.Contains(msg, "basis") {
		t.Fatalf("expected missing-basis rejection, got: %s", msg)
	}

	// 2. Extra input B with forged plain integer SourceEpoch=2 WITHOUT basis -> MUST FAIL on missing basis!
	r2 := hostCall(t, session, "ownward_semantic_submit", makeSubmission(semantics.CandidateReference{ID: assetB, Revision: 1, SourceEpoch: 2}), false)
	if msg := extractToolErr(r2); !strings.Contains(msg, "basis") {
		t.Fatalf("expected forged source_epoch without basis to be rejected, got: %s", msg)
	}

	// 3. Extra input B with STALE basisB1 from before C qualified B -> MUST FAIL on external qualification!
	r3 := hostCall(t, session, "ownward_semantic_submit", makeSubmission(semantics.CandidateReference{ID: assetB, Revision: 1, Basis: readB1.Basis}), false)
	if msg := extractToolErr(r3); !strings.Contains(msg, "更正") {
		t.Fatalf("expected stale basis after C qualifies B to be rejected on qualification change, got: %s", msg)
	}

	// Verify A is still pending (never became ready)!
	var stPending mcpserver.StatusOutput
	if err := decodeTool(hostCall(t, session, "ownward_status", map[string]any{"id": assetA}, true), &stPending); err != nil || stPending.Organization.Status == "ready" {
		t.Fatalf("stale submission unexpectedly marked A ready: %+v", stPending)
	}

	// 4. Re-read B via ownward_read (getting fresh basisB2 covering C at source_epoch=2) -> submit MUST SUCCEED as ready!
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
