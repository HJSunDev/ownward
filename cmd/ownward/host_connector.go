package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var errUpstreamUnavailable = errors.New("共享内核连接暂不可用")

// hostConnector bridges stdio MCP to the local loopback `mcp-http` daemon.
// It strictly holds ONLY `mcp-service.json` (`bearer_token`), never loading `mcp-control.json`.
type hostConnector struct {
	organization         *organizationHost
	organizationExecutor contract.OrganizationExecutor
	routeMu              sync.RWMutex
	mu                   sync.Mutex
	descriptor           *sharedMCPDescriptor
	session              *mcp.ClientSession
	dataDir              string
	binaryVersion        string
	compositionIdentity  string
	stderr               io.Writer
	system               string
	streaming            *rpcstream.Scope
	controlHTTP          *http.Client
}

func newHostConnector(ctx context.Context, descriptor *sharedMCPDescriptor, dataDir string) (*hostConnector, error) {
	h := &hostConnector{
		descriptor:    descriptor,
		dataDir:       dataDir,
		binaryVersion: version,
		controlHTTP:   &http.Client{Timeout: 30 * time.Second},
	}
	var identity struct {
		System string `json:"system_id"`
	}
	if err := h.controlCall(ctx, "identity", nil, &identity); err != nil {
		return nil, err
	}
	h.system = identity.System
	return h, nil
}

func (h *hostConnector) currentSession(fallback *mcp.ClientSession) *mcp.ClientSession {
	h.routeMu.RLock()
	s := h.session
	h.routeMu.RUnlock()
	if s != nil {
		return s
	}
	return fallback
}

func (h *hostConnector) currentDescriptor() *sharedMCPDescriptor {
	h.routeMu.RLock()
	defer h.routeMu.RUnlock()
	return h.descriptor
}

func (h *hostConnector) reconnectSession(ctx context.Context, failed *mcp.ClientSession) (*mcp.ClientSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.routeMu.Lock()
	defer h.routeMu.Unlock()
	if h.session != nil && failed != nil && h.session != failed {
		return h.session, nil
	}
	if h.dataDir != "" && h.compositionIdentity != "" {
		if nextDesc, err := ensureSharedMCPService(ctx, h.dataDir, h.binaryVersion, h.compositionIdentity, h.stderr); err == nil && nextDesc != nil {
			h.descriptor = nextDesc
		}
	}
	target := h.session
	if err := h.reconnectLocal(ctx, &target); err != nil {
		return nil, err
	}
	h.session = target
	return target, nil
}

func (h *hostConnector) bindStreamDelivery(scope *rpcstream.Scope) {
	if scope == nil {
		return
	}
	scope.VerifyDelivery = func(ctx context.Context, _ string, deliveryToken string) error {
		if deliveryToken == "" {
			return nil
		}
		err := h.controlCall(ctx, "verify-delivery", map[string]string{"token": deliveryToken}, nil)
		if err != nil && ctx.Err() == nil {
			var ce *controlError
			if !errors.As(err, &ce) {
				if _, rErr := h.reconnectSession(ctx, h.currentSession(nil)); rErr == nil {
					err = h.controlCall(ctx, "verify-delivery", map[string]string{"token": deliveryToken}, nil)
				}
			}
		}
		return err
	}
	scope.RetryCall = func(ctx context.Context, call *rpcstream.Call) error {
		sess := h.currentSession(nil)
		if sess == nil {
			return errUpstreamUnavailable
		}
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: call.Tool, Arguments: call.InputReference()})
		if err != nil && ctx.Err() == nil {
			if next, rErr := h.reconnectSession(ctx, sess); rErr == nil {
				res, err = next.CallTool(ctx, &mcp.CallToolParams{Name: call.Tool, Arguments: call.InputReference()})
			}
		}
		if err != nil {
			return err
		}
		if res != nil && res.IsError {
			return errors.New("权威端重试返回错误")
		}
		return nil
	}
}

func (h *hostConnector) call(ctx context.Context, request *mcp.CallToolRequest, session *mcp.ClientSession) (*mcp.CallToolResult, error) {
	active := h.currentSession(session)
	if request.Params.Name == "ownward_rules" {
		res, err := active.CallTool(ctx, &mcp.CallToolParams{Name: request.Params.Name, Arguments: request.Params.Arguments})
		if err != nil && ctx.Err() == nil {
			if next, rErr := h.reconnectSession(ctx, active); rErr == nil {
				return next.CallTool(ctx, &mcp.CallToolParams{Name: request.Params.Name, Arguments: request.Params.Arguments})
			}
		}
		return res, err
	}
	if request.Params.Name == "ownward_status" && h.organization != nil {
		return h.organization.statusRequest(ctx, request, active)
	}
	return h.callProduct(ctx, request, active)
}

func (h *hostConnector) controlCall(ctx context.Context, path string, input, output any) error {
	desc := h.currentDescriptor()
	if desc == nil || desc.Endpoint == "" {
		return errUpstreamUnavailable
	}
	method := http.MethodGet
	var data []byte
	var err error
	if input != nil {
		method = http.MethodPost
		data, err = json.Marshal(input)
		if err != nil {
			return err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, desc.Endpoint+controlPrefix+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if desc.BearerToken != "" {
		request.Header.Set("Authorization", "Bearer "+desc.BearerToken)
	}
	request.Header.Set("Content-Type", "application/json")
	client := h.controlHTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("内核控制通道未就绪: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		rawMsg, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return &controlError{Status: response.StatusCode, Message: string(bytes.TrimSpace(rawMsg))}
	}
	if output != nil {
		if err := json.NewDecoder(response.Body).Decode(output); err != nil {
			return errors.New("内核控制入口返回格式无效")
		}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	return nil
}

type controlError struct {
	Status  int
	Message string
}

func (e *controlError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("控制入口拒绝操作（HTTP %d）", e.Status)
}

func decodeTool(result *mcp.CallToolResult, out any) error {
	if result.StructuredContent != nil {
		data, err := json.Marshal(result.StructuredContent)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, out)
	}
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			return json.Unmarshal([]byte(text.Text), out)
		}
	}
	return errors.New("工具未返回结构化回执")
}
