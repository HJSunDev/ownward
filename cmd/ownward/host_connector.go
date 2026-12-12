package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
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
	mu                   sync.Mutex
	semantic             bool
	routeMu              sync.RWMutex
	reconnectMu          sync.Mutex
	uses                 map[*mcp.ClientSession]*sessionUse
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

func (h *hostConnector) relayEndpoint(d *sharedMCPDescriptor) string {
	if h.semantic {
		return endpointPath(d.Endpoint, rpcstream.SemanticRelayPath)
	}
	return endpointPath(d.Endpoint, rpcstream.ProductRelayPath)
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

type sessionUse struct {
	count   int
	retired bool
}

func disconnected(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	for _, e := range []error{io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe, net.ErrClosed, mcp.ErrConnectionClosed, syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EPIPE} {
		if errors.Is(err, e) {
			return true
		}
	}
	var errno syscall.Errno
	if runtime.GOOS == "windows" && errors.As(err, &errno) {
		switch errno {
		case 109, 232, 10053, 10054, 10061:
			return true
		}
	}
	return false
}

func (h *hostConnector) useSession(fallback *mcp.ClientSession) (*mcp.ClientSession, func()) {
	h.routeMu.Lock()
	s := h.session
	if s == nil {
		s = fallback
	}
	if s == nil {
		h.routeMu.Unlock()
		return nil, func() {}
	}
	if h.uses == nil {
		h.uses = make(map[*mcp.ClientSession]*sessionUse)
	}
	u := h.uses[s]
	if u == nil {
		u = &sessionUse{}
		h.uses[s] = u
	}
	u.count++
	h.routeMu.Unlock()
	return s, func() {
		h.routeMu.Lock()
		u.count--
		closeNow := u.count == 0 && u.retired
		if u.count == 0 {
			delete(h.uses, s)
		}
		h.routeMu.Unlock()
		if closeNow {
			_ = s.Close()
		}
	}
}

func (h *hostConnector) reconnectSession(ctx context.Context, failed *mcp.ClientSession) (*mcp.ClientSession, error) {
	h.reconnectMu.Lock()
	defer h.reconnectMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if current := h.currentSession(nil); current != nil && failed != nil && current != failed {
		return current, nil
	}
	d := h.currentDescriptor()
	if h.dataDir != "" && h.compositionIdentity != "" {
		replacement, err := ensureSharedMCPService(ctx, h.dataDir, h.binaryVersion, h.compositionIdentity, h.stderr)
		if err != nil {
			return nil, err
		}
		d = replacement
	}
	if d == nil || d.Endpoint == "" {
		return nil, errUpstreamUnavailable
	}
	var base http.RoundTripper = bearerTransport{token: d.BearerToken, base: http.DefaultTransport}
	if h.streaming != nil {
		tr := &connectorTransport{base: base}
		tr.scope.Store(h.streaming)
		base = tr
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "ownward-connect-or-start", Version: version}, nil)
	next, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: h.relayEndpoint(d), HTTPClient: &http.Client{Transport: base, Timeout: 2 * time.Minute}, MaxRetries: 1, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return nil, err
	}
	h.routeMu.Lock()
	old := h.session
	h.descriptor, h.session = d, next
	if use := h.uses[old]; use != nil {
		use.retired = true
		old = nil
	}
	h.routeMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return next, nil
}

func (h *hostConnector) forward(ctx context.Context, fallback *mcp.ClientSession, p *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	s, done := h.useSession(fallback)
	if s == nil {
		return nil, errUpstreamUnavailable
	}
	result, err := s.CallTool(ctx, p)
	done()
	if !disconnected(err) || ctx.Err() != nil {
		return result, err
	}
	next, err := h.reconnectSession(ctx, s)
	if err != nil {
		return nil, err
	}
	next, done = h.useSession(next)
	defer done()
	return next.CallTool(ctx, p)
}

// Management requests reconnect only when the transport itself disconnected.
// A valid rejection or busy response leaves other operations on this session intact.
func (h *hostConnector) controlWithReconnect(ctx context.Context, path string, input, output any) error {
	old := h.currentSession(nil)
	err := h.controlCall(ctx, path, input, output)
	if !disconnected(err) || ctx.Err() != nil {
		return err
	}
	if _, e := h.reconnectSession(ctx, old); e != nil {
		return e
	}
	return h.controlCall(ctx, path, input, output)
}

func (h *hostConnector) bindStreamDelivery(scope *rpcstream.Scope) {
	if scope == nil {
		return
	}
	scope.Delivery = func(ctx context.Context, req contract.DeliveryLeaseRequest) (contract.DeliveryLeaseResponse, error) {
		var out contract.DeliveryLeaseResponse
		err := h.controlWithReconnect(ctx, "verify-delivery", req, &out)
		return out, err
	}
	scope.PinDelivery = func(ctx context.Context, id string) (io.Closer, error) {
		return boundedstore.PinConnectorMaterial(h.dataDir, id)
	}
	scope.RetryCall = func(ctx context.Context, call *rpcstream.Call) error {
		res, err := h.forward(ctx, nil, &mcp.CallToolParams{Name: call.Tool, Arguments: call.InputReference()})
		if err != nil {
			return err
		}
		if res != nil && res.IsError {
			return errors.New("权威端重试返回错误")
		}
		return nil
	}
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
	request, err := http.NewRequestWithContext(ctx, method, endpointPath(desc.Endpoint, controlPrefix+path), bytes.NewReader(data))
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
