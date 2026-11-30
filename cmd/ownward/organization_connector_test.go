package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConnectorSingleCallDisconnectRetryPreservesOperationIdentity(t *testing.T) {
	ctx := context.Background()
	budget, _ := resourcebudget.New(2*resourcebudget.MiB, 128*1024)
	scope := rpcstream.New(t.TempDir(), budget, 16*resourcebudget.MiB)
	defer scope.Close()
	ctx = rpcstream.WithScope(ctx, scope)

	var seenOps []string
	var callNum atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	server.AddTool(&mcp.Tool{Name: "ownward_create", InputSchema: map[string]any{"type": "object"}}, func(c context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		n := callNum.Add(1)
		seenOps = append(seenOps, r.Params.Meta["ownward/operation"].(string))
		if n == 1 {
			return nil, errors.New("simulated loopback disconnect")
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"result":{}}`}}}, nil
	})

	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{JSONResponse: true})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == controlPrefix+"generation" {
			_ = json.NewEncoder(w).Encode(map[string]any{"generation": 1})
			return
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	defer api.Close()

	h := &hostConnector{
		descriptor:   &sharedMCPDescriptor{Endpoint: api.URL},
		system:       "test",
		organization: &organizationHost{wake: make(chan struct{}, 1)},
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: api.URL, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	h.session = client

	// 1. Single call encountering disconnect retries with the exact same in-memory op_id.
	envelope1, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "ownward_create", "arguments": map[string]any{"content": "same content"}}})
	projected1, call1, err := scope.Project(ctx, bytes.NewReader(envelope1))
	if err != nil {
		t.Fatal(err)
	}
	var req1 struct{ Params mcp.CallToolParamsRaw }
	if err := json.Unmarshal(projected1, &req1); err != nil {
		t.Fatal(err)
	}
	if _, err := h.callProduct(ctx, &mcp.CallToolRequest{Params: &req1.Params}, client); err != nil {
		t.Fatal(err)
	}
	call1.Close()

	if len(seenOps) != 2 || seenOps[0] == "" || seenOps[0] != seenOps[1] {
		t.Fatalf("expected single-call disconnect retry to reuse op_id, got %v", seenOps)
	}

	// 2. A second independent call with the exact same content without client_operation_id
	// generates a distinct op_id (never merged across calls).
	envelope2, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "ownward_create", "arguments": map[string]any{"content": "same content"}}})
	projected2, call2, err := scope.Project(ctx, bytes.NewReader(envelope2))
	if err != nil {
		t.Fatal(err)
	}
	var req2 struct{ Params mcp.CallToolParamsRaw }
	if err := json.Unmarshal(projected2, &req2); err != nil {
		t.Fatal(err)
	}
	if _, err := h.callProduct(ctx, &mcp.CallToolRequest{Params: &req2.Params}, h.currentSession(client)); err != nil {
		t.Fatal(err)
	}
	call2.Close()

	if len(seenOps) != 3 || seenOps[2] == "" || seenOps[2] == seenOps[0] {
		t.Fatalf("expected second independent same-content call to receive fresh op_id, got %v", seenOps)
	}
}

func TestConnectorExplicitClientOperationIDAndConflictCheck(t *testing.T) {
	ctx := context.Background()
	budget, _ := resourcebudget.New(2*resourcebudget.MiB, 128*1024)
	scope := rpcstream.New(t.TempDir(), budget, 16*resourcebudget.MiB)
	defer scope.Close()
	ctx = rpcstream.WithScope(ctx, scope)

	var seenOps []string
	server := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	server.AddTool(&mcp.Tool{Name: "ownward_create", InputSchema: map[string]any{"type": "object"}}, func(c context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		seenOps = append(seenOps, r.Params.Meta["ownward/operation"].(string))
		return &mcp.CallToolResult{}, nil
	})
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"generation": 1})
	}))
	defer control.Close()

	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	h := &hostConnector{descriptor: &sharedMCPDescriptor{Endpoint: control.URL}, system: "test", session: client}
	for i := 0; i < 2; i++ {
		envelope, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      i + 1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "ownward_create",
				"arguments": map[string]any{"client_operation_id": "explicit-op-42", "content": "idempotent"},
			},
		})
		projected, call, err := scope.Project(ctx, bytes.NewReader(envelope))
		if err != nil {
			t.Fatal(err)
		}
		var req struct{ Params mcp.CallToolParamsRaw }
		_ = json.Unmarshal(projected, &req)
		res, err := h.callProduct(ctx, &mcp.CallToolRequest{Params: &req.Params}, client)
		call.Close()
		if err != nil || res.IsError {
			t.Fatalf("unexpected error: %v %+v", err, res)
		}
	}
	if len(seenOps) != 2 || seenOps[0] != "explicit-op-42" || seenOps[1] != "explicit-op-42" {
		t.Fatalf("explicit client_operation_id not forwarded: %v", seenOps)
	}

	// Conflicting _meta and client_operation_id must be rejected cleanly.
	envelope, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      99,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "ownward_create",
			"arguments": map[string]any{"client_operation_id": "explicit-op-A", "content": "conflict"},
			"_meta":     map[string]any{"ownward/operation": "explicit-op-B"},
		},
	})
	projected, call, err := scope.Project(ctx, bytes.NewReader(envelope))
	if err != nil {
		t.Fatal(err)
	}
	var req struct{ Params mcp.CallToolParamsRaw }
	_ = json.Unmarshal(projected, &req)
	res, err := h.callProduct(ctx, &mcp.CallToolRequest{Params: &req.Params}, client)
	call.Close()
	if err != nil || res == nil || !res.IsError {
		t.Fatalf("expected conflicting operation IDs to return IsError=true, got err=%v res=%+v", err, res)
	}
}
