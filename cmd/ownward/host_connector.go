package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var errUpstreamUnavailable = errors.New("共享内核连接暂不可用")

type connectorRecord struct {
	Mutations map[string]contract.OperationIdentity `json:"mutations,omitempty"`
	Deferred  map[string]bool                       `json:"deferred,omitempty"`
}

// hostConnector bridges stdio MCP to the local loopback `mcp-http` daemon.
// It strictly holds ONLY `mcp-service.json` (`bearer_token`), never loading `mcp-control.json`.
type hostConnector struct {
	organization         *organizationHost
	organizationExecutor contract.OrganizationExecutor
	routeMu              sync.RWMutex
	mu                   sync.Mutex
	operationMu          sync.Mutex
	descriptor           *sharedMCPDescriptor
	system               string
	record               connectorRecord
	streaming            *rpcstream.Scope
}

func newHostConnector(ctx context.Context, descriptor *sharedMCPDescriptor, _ string) (*hostConnector, error) {
	h := &hostConnector{descriptor: descriptor}
	var identity struct {
		System string `json:"system_id"`
	}
	if err := h.controlCall(ctx, "identity", nil, &identity); err != nil {
		return nil, err
	}
	h.system = identity.System
	return h, nil
}

func (h *hostConnector) call(ctx context.Context, request *mcp.CallToolRequest, session *mcp.ClientSession) (*mcp.CallToolResult, error) {
	if request.Params.Name == "ownward_rules" {
		return session.CallTool(ctx, &mcp.CallToolParams{Name: request.Params.Name, Arguments: request.Params.Arguments})
	}
	if request.Params.Name == "ownward_status" && h.organization != nil {
		return h.organization.statusRequest(ctx, request, session)
	}
	return h.callProduct(ctx, request, session)
}

func (h *hostConnector) controlCall(ctx context.Context, path string, input, output any) error {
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
	request, err := http.NewRequestWithContext(ctx, method, h.descriptor.Endpoint+controlPrefix+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if h.descriptor.BearerToken != "" {
		request.Header.Set("Authorization", "Bearer "+h.descriptor.BearerToken)
	}
	request.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("内核控制通道未就绪: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return &controlError{Status: response.StatusCode}
	}
	if output != nil {
		if err := json.NewDecoder(response.Body).Decode(output); err != nil {
			return errors.New("内核控制入口返回格式无效")
		}
	}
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
