package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type organizationBuffer struct{ bytes.Buffer }

// localOrganizationCall preserves session recovery across local daemon restarts
// without blocking concurrent lease renewals behind a route write lock.
func (h *hostConnector) localOrganizationCall(ctx context.Context, session **mcp.ClientSession, name string, args any) (*mcp.CallToolResult, error) {
	var used *mcp.ClientSession
	run := func() (*mcp.CallToolResult, error) {
		h.routeMu.RLock()
		defer h.routeMu.RUnlock()
		used = *session
		return organizationToolCall(ctx, h.streaming, used, name, args)
	}
	result, err := run()
	if err == nil || ctx.Err() != nil {
		return result, err
	}
	if !h.routeMu.TryLock() {
		return nil, err
	}
	if *session == used {
		if h.dataDir != "" && h.compositionIdentity != "" {
			if nextDesc, dErr := ensureSharedMCPService(ctx, h.dataDir, h.binaryVersion, h.compositionIdentity, h.stderr); dErr == nil && nextDesc != nil {
				h.descriptor = nextDesc
			}
		}
		err = h.reconnectLocal(ctx, session)
	} else {
		err = nil
	}
	h.routeMu.Unlock()
	if err != nil {
		return nil, err
	}
	return run()
}

func (h *hostConnector) reconnectLocal(ctx context.Context, session **mcp.ClientSession) error {
	if h.descriptor == nil || h.descriptor.Endpoint == "" {
		return errUpstreamUnavailable
	}
	var base http.RoundTripper = bearerTransport{token: h.descriptor.BearerToken, base: http.DefaultTransport}
	if h.streaming != nil {
		t := &connectorTransport{base: base}
		t.scope.Store(h.streaming)
		base = t
	}
	httpClient := &http.Client{Transport: base, Timeout: 2 * time.Minute}
	next, err := mcp.NewClient(&mcp.Implementation{Name: "ownward-organization-reconnect", Version: version}, nil).Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             h.descriptor.Endpoint,
		HTTPClient:           httpClient,
		MaxRetries:           1,
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return err
	}
	old := *session
	*session = next
	if old != nil {
		_ = old.Close()
	}
	return nil
}

func (b *organizationBuffer) Write(p []byte) (int, error) {
	if len(p) > 16<<20-b.Len() {
		return 0, errors.New("组织工作副本超过边界")
	}
	return b.Buffer.Write(p)
}

func organizationToolCall(ctx context.Context, scope *rpcstream.Scope, session *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, error) {
	if scope == nil {
		return session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	}
	id := connectionID()
	envelope, e := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	if e != nil {
		return nil, e
	}
	projected, call, e := scope.Project(ctx, bytes.NewReader(envelope))
	if e != nil {
		return nil, e
	}
	defer call.Close()
	var wire struct {
		Params struct {
			Arguments json.RawMessage `json:"arguments"`
		}
	}
	if e = json.Unmarshal(projected, &wire); e != nil {
		return nil, e
	}
	result, e := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: wire.Params.Arguments})
	if e != nil {
		return nil, e
	}
	response, e := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	if e != nil {
		return nil, e
	}
	var expanded organizationBuffer
	if e = call.Expand(ctx, &expanded, response); e != nil {
		return nil, e
	}
	var out struct {
		Result *mcp.CallToolResult `json:"result"`
	}
	if e = json.Unmarshal(expanded.Bytes(), &out); e != nil {
		return nil, e
	}
	if out.Result == nil {
		return nil, errors.New("组织工具未返回结果")
	}
	return out.Result, nil
}
