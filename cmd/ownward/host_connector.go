package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/localowner"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/HJSunDev/ownward/internal/streamjson"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type connectorRecord struct {
	Decisions     map[string]savedDecision              `json:"decisions,omitempty"`
	MigrationID   string                                `json:"migration_id,omitempty"`
	Credential    string                                `json:"credential"`
	Principal     string                                `json:"principal"`
	Pending       []string                              `json:"pending,omitempty"`
	Connected     bool                                  `json:"connected,omitempty"`
	LastDelivered []string                              `json:"last_delivered,omitempty"`
	Mutations     map[string]contract.OperationIdentity `json:"mutations,omitempty"`
	Deferred      map[string]bool                       `json:"deferred,omitempty"`
	JoinProof     string                                `json:"join_proof,omitempty"`
	NextLocation  *contract.Location                    `json:"next_location,omitempty"`
}

type hostConnector struct {
	organization         *organizationHost
	organizationExecutor contract.OrganizationExecutor
	routeMu              sync.RWMutex
	mu                   sync.Mutex
	initMu               sync.Mutex
	operationMu          sync.Mutex
	descriptor           *sharedMCPDescriptor
	vault                localowner.Vault
	system               string
	profile              string
	record               connectorRecord
	recoveryScope        string
	streaming            *rpcstream.Scope
	remote               *remoteConnection
}

func newHostConnector(ctx context.Context, descriptor *sharedMCPDescriptor, dataDir string) (*hostConnector, error) {
	vault, err := localowner.ForData(dataDir)
	if err != nil {
		return nil, err
	}
	h := &hostConnector{descriptor: descriptor, vault: vault, recoveryScope: ownerRecoveryScope(dataDir)}
	var identity struct {
		System string `json:"system_id"`
	}
	if err := h.controlCall(ctx, "identity", "", nil, &identity); err != nil {
		return nil, err
	}
	h.system = identity.System
	return h, nil
}

func (h *hostConnector) credential() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.record.Credential
}

func (h *hostConnector) save() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, err := json.Marshal(h.record)
	if err != nil {
		return err
	}
	return h.vault.Save(h.system, h.profile, string(data))
}

func (h *hostConnector) owner() (string, error) {
	if h.remote != nil {
		return h.credential(), nil
	}
	credential, err := h.ownerVault().Load(h.system, "owner")
	if err != nil {
		return "", errors.New("所有者管理连接需要由受保护入口恢复，请求已保留")
	}
	return credential, nil
}

func (h *hostConnector) initialize(ctx context.Context, request *mcp.CallToolRequest) error {
	h.initMu.Lock()
	defer h.initMu.Unlock()
	if h.remote != nil {
		return h.remoteInitialize(ctx, request)
	}
	if h.credential() != "" {
		return nil
	}
	if h.system == "" {
		if err := h.restoreOwner(ctx, request.Session); err != nil {
			return err
		}
	}
	params := request.Session.InitializeParams()
	if params == nil || params.ClientInfo == nil || params.ClientInfo.Name == "" {
		return errors.New("宿主未提供接入名称")
	}
	return h.initializeLocalPrincipal(ctx, params.ClientInfo.Name, func() (string, error) { return h.ensureOwner(ctx, request.Session) })
}

// Both MCP and the command entry register an unprivileged principal. Only the
// owner decision can grant draft access; registration does not imply approval.
func (h *hostConnector) initializeLocalPrincipal(ctx context.Context, name string, ownerCredential func() (string, error)) error {
	h.profile = "agent:" + name
	if data, err := h.vault.Load(h.system, h.profile); err == nil {
		var record connectorRecord
		if json.Unmarshal([]byte(data), &record) != nil {
			return errors.New("连接接续状态损坏")
		}
		h.mu.Lock()
		h.record = record
		// 若上次回执已生成但宿主在收到前断开，重连仍可接回；操作本身保持幂等。
		for _, id := range record.LastDelivered {
			if !slices.Contains(h.record.Pending, id) {
				h.record.Pending = append(h.record.Pending, id)
			}
		}
		h.mu.Unlock()
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	owner, err := ownerCredential()
	if err != nil {
		return err
	}
	var enrollment struct {
		Principal  contract.Principal `json:"principal"`
		Credential string             `json:"credential"`
	}
	if err := h.controlCall(ctx, "enroll", owner, map[string]string{"name": name}, &enrollment); err != nil {
		return err
	}
	h.mu.Lock()
	h.record = connectorRecord{Credential: enrollment.Credential, Principal: enrollment.Principal.ID}
	h.mu.Unlock()
	return h.save()
}

func (h *hostConnector) call(ctx context.Context, request *mcp.CallToolRequest, session *mcp.ClientSession) (*mcp.CallToolResult, error) {
	if request.Params.Name == "ownward_rules" {
		return session.CallTool(ctx, &mcp.CallToolParams{Name: request.Params.Name, Arguments: request.Params.Arguments})
	}
	if err := h.initialize(ctx, request); err != nil {
		return nil, err
	}
	var self contract.Principal
	if err := h.controlCall(ctx, "self", h.credential(), nil, &self); err != nil {
		var denied *controlError
		if !errors.As(err, &denied) || denied.Status != http.StatusForbidden {
			return nil, err
		}
		owner, recoverErr := h.ensureOwner(ctx, request.Session)
		if recoverErr != nil {
			return nil, recoverErr
		}
		accepted, recoverErr := hostConfirm(ctx, request.Session, "恢复这个智能体与当前信息体系的连接吗？旧连接将失效，使用范围需要重新确认。")
		if recoverErr != nil {
			return nil, recoverErr
		}
		if !accepted {
			return nil, errors.New("用户未批准恢复连接")
		}
		var restored struct {
			Credential string `json:"credential"`
		}
		h.mu.Lock()
		principal := h.record.Principal
		h.mu.Unlock()
		if err := h.controlCall(ctx, "reissue", owner, map[string]string{"id": principal}, &restored); err != nil {
			return nil, err
		}
		h.mu.Lock()
		h.record.Credential = restored.Credential
		h.record.Connected = false
		h.mu.Unlock()
		if err := h.save(); err != nil {
			return nil, err
		}
		if err := h.controlCall(ctx, "self", h.credential(), nil, &self); err != nil {
			return nil, err
		}
	}
	needed := contract.ReadPermission
	h.mu.Lock()
	newlyConnected := !h.record.Connected && len(self.Permissions) > 0
	if newlyConnected {
		h.record.Connected = true
	}
	h.mu.Unlock()
	if newlyConnected {
		if err := h.save(); err != nil {
			return nil, err
		}
	}
	switch request.Params.Name {
	case "ownward_create", "ownward_create_batch", "ownward_update", "ownward_semantic_jobs", "ownward_semantic_work", "ownward_semantic_submit", "ownward_semantic_submit_batch":
		needed = contract.MaintainPermission
	}
	if !slices.Contains(self.Permissions, needed) && request.Params.Name != "ownward_manage" && request.Params.Name != "ownward_management_status" && request.Params.Name != "ownward_connections" && request.Params.Name != "ownward_draft_work" {
		h.mu.Lock()
		connected := h.record.Connected
		h.mu.Unlock()
		if connected && len(self.Permissions) == 0 {
			return nil, errors.New("这个连接的访问权限已被收回")
		}
		id := fmt.Sprintf("connect-%s-%d", self.ID, time.Now().UnixNano())
		permissions := []contract.Permission{contract.ReadPermission}
		if needed == contract.MaintainPermission {
			permissions = append(permissions, needed)
		}
		proposal := contract.ManagementRequest{ID: id, Operation: "permissions", SubjectID: self.ID, Permissions: permissions}
		// 确认期间断线后沿用原申请，不制造另一条授权决定。
		h.mu.Lock()
		pending := slices.Clone(h.record.Pending)
		h.mu.Unlock()
		for _, previous := range pending {
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_management_status", Arguments: map[string]string{"id": previous}})
			if err != nil || result.IsError {
				continue
			}
			var op contract.ManagementReceipt
			if decodeTool(result, &op) == nil && op.Status == "awaiting_approval" && op.Request.Operation == "permissions" && op.Request.SubjectID == self.ID && slices.Contains(op.Request.Permissions, needed) {
				proposal = op.Request
				id = op.Request.ID
				break
			}
		}
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_manage", Arguments: proposal})
		if err != nil {
			return nil, err
		}
		if result.IsError {
			return result, nil
		}
		if _, err := h.confirm(ctx, request, id); err != nil {
			return nil, err
		}
		h.mu.Lock()
		h.record.Connected = true
		h.mu.Unlock()
		if err := h.save(); err != nil {
			return nil, err
		}
	}
	if request.Params.Name == "ownward_connections" && !slices.Contains(self.Permissions, contract.ManagePermission) {
		// 一次性查看由可信所有者连接执行，不改变当前接入者权限。
		accepted, err := hostConfirm(ctx, request.Session, "允许当前任务查看已接入的智能体及其权限吗？")
		if err != nil {
			return nil, err
		}
		if !accepted {
			return nil, errors.New("用户未批准查看接入者")
		}
		return h.ownerTool(ctx, request.Params.Name, request.Params.Arguments)
	}
	var result *mcp.CallToolResult
	var err error
	if request.Params.Name == "ownward_status" && h.organization != nil {
		result, err = h.organization.statusRequest(ctx, request, self, session)
	} else {
		result, err = h.callProduct(ctx, request, session)
	}
	if err != nil || result.IsError {
		return result, err
	}
	if request.Params.Name == "ownward_manage" || request.Params.Name == "ownward_management_status" {
		opID, opStatus, streamCall, err := decodeManagementHeader(ctx, request, result)
		if err != nil {
			return nil, err
		}
		if opStatus == "awaiting_approval" || opStatus == "approved" {
			op, err := h.confirm(ctx, request, opID)
			if err != nil {
				return nil, err
			}
			opStatus = op.Status
			if streamCall != nil {
				result, err = streamCall.ReplaceResult(ctx, func(w io.Writer) error {
					return json.NewEncoder(w).Encode(op)
				})
				if err != nil {
					return nil, err
				}
			} else {
				result = receiptResult(op)
			}
		}
		if opStatus == "cleaning" || opStatus == "stopping" {
			h.mu.Lock()
			if !slices.Contains(h.record.Pending, opID) {
				h.record.Pending = append(h.record.Pending, opID)
			}
			h.mu.Unlock()
			if err := h.save(); err != nil {
				return nil, err
			}
		}
	}
	if err := h.appendReceipts(ctx, session, result); err != nil {
		return nil, err
	}
	return result, nil
}

func (h *hostConnector) confirm(ctx context.Context, request *mcp.CallToolRequest, id string) (contract.ManagementReceipt, error) {
	if err := h.remember(id); err != nil {
		return contract.ManagementReceipt{}, err
	}
	owner, err := h.ensureOwner(ctx, request.Session)
	if err != nil {
		return contract.ManagementReceipt{}, err
	}
	op, err := h.confirmManagement(ctx, request.Session, owner, id)
	if err != nil {
		return op, err
	}
	return op, acceptedDecision(op.Status)
}

// Both local and remote hosts present the same immutable confirmation and
// resume the same durable operation. Polling never replaces its decision token.
func (h *hostConnector) confirmManagement(ctx context.Context, session *mcp.ServerSession, credential, id string) (contract.ManagementReceipt, error) {
	var preview struct {
		Message  string `json:"message"`
		Decision string `json:"decision"`
	}
	if err := h.controlCall(ctx, "preview", credential, map[string]string{"id": id}, &preview); err != nil {
		return contract.ManagementReceipt{}, err
	}
	var op contract.ManagementReceipt
	state, err := awaitOwnerDecision(ctx, session, preview.Message, func(c context.Context) (string, error) {
		e := h.controlCall(c, "receipt", credential, map[string]string{"id": id}, &op)
		return op.Status, e
	}, func(c context.Context, accept bool) (string, error) {
		e := h.controlCall(c, "decide", credential, map[string]any{"id": id, "decision": preview.Decision, "accept": accept}, &op)
		return op.Status, e
	})
	if err != nil {
		return op, err
	}
	if state == "approved" {
		// Approval may have survived an interrupted execution. Resume that
		// same authorized request; a status query itself never executes it.
		err = h.controlCall(ctx, "decide", credential, map[string]any{"id": id, "decision": preview.Decision, "accept": true}, &op)
		if err != nil {
			return op, err
		}
	}
	return op, nil
}

func hostConfirm(ctx context.Context, session *mcp.ServerSession, message string) (bool, error) {
	result, err := session.Elicit(ctx, &mcp.ElicitParams{Mode: "form", Message: message, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{"confirm": map[string]any{"type": "boolean", "title": "确认以上操作"}}, "required": []string{"confirm"}}})
	if err != nil {
		return false, fmt.Errorf("宿主尚未完成可信确认，原请求保持未执行: %w", err)
	}
	confirmed, _ := result.Content["confirm"].(bool)
	return result.Action == "accept" && confirmed, nil
}

func (h *hostConnector) controlCall(ctx context.Context, path, credential string, input, output any) error {
	if h.remote != nil {
		return remoteCall(ctx, h.remote.Client, h.remote.Material.Location, controlPrefix+path, credential, input, output)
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
	request, err := http.NewRequestWithContext(ctx, method, h.descriptor.Endpoint+controlPrefix+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+h.descriptor.BearerToken)
	request.Header.Set(principalHeader, credential)
	request.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("管理连接未完成: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return &controlError{Status: response.StatusCode}
	}
	if err := json.NewDecoder(response.Body).Decode(output); err != nil {
		return errors.New("管理入口返回格式无效")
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
	return fmt.Sprintf("管理入口拒绝操作（HTTP %d）", e.Status)
}

func (h *hostConnector) remember(id string) error {
	h.mu.Lock()
	if !slices.Contains(h.record.Pending, id) {
		h.record.Pending = append(h.record.Pending, id)
	}
	h.mu.Unlock()
	return h.save()
}

func (h *hostConnector) ensureOwner(ctx context.Context, session *mcp.ServerSession) (string, error) {
	credential, err := h.owner()
	if err == nil {
		var p contract.Principal
		err = h.controlCall(ctx, "self", credential, nil, &p)
		if err == nil && slices.Contains(p.Permissions, contract.ManagePermission) {
			return credential, nil
		}
		var denied *controlError
		if err != nil && (!errors.As(err, &denied) || denied.Status != 403) {
			return "", err
		}
	}
	if err := h.restoreOwner(ctx, session); err != nil {
		return "", err
	}
	return h.owner()
}

func (h *hostConnector) restoreOwner(ctx context.Context, session *mcp.ServerSession) error {
	if h.remote != nil {
		return errors.New("此操作等待已授权管理宿主批准，不能在普通远程连接中恢复所有者")
	}
	message := "使用当前受保护的系统账户恢复你的 Ownward 管理连接吗？资料和接入者身份保留，旧管理凭据失效，然后继续原任务。"
	if h.system == "" {
		message = "在当前系统账户下建立属于你的 Ownward 信息体系，并继续原任务吗？"
	}
	accepted, err := hostConfirm(ctx, session, message)
	if err != nil {
		return err
	}
	if !accepted {
		return errors.New("用户未批准建立管理连接")
	}
	proof, err := h.ownerVault().Load(h.recoveryScope, "owner-recovery")
	if err != nil {
		return errors.New("当前系统账户无法打开受保护的所有者恢复入口")
	}
	var result struct {
		System string `json:"system_id"`
	}
	if err := h.controlCall(ctx, "recover", proof, struct{}{}, &result); err != nil {
		return err
	}
	h.system = result.System
	return nil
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
	return errors.New("管理工具未返回结构化回执")
}

func (h *hostConnector) ownerVault() localowner.Vault {
	if h.descriptor != nil && h.descriptor.ManagedRoot != "" {
		return localowner.Vault{Root: filepath.Join(h.descriptor.ManagedRoot, "protected"), Machine: true}
	}
	return h.vault
}

func receiptResult(op contract.ManagementReceipt) *mcp.CallToolResult {
	data, _ := json.Marshal(op)
	return &mcp.CallToolResult{StructuredContent: op, Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}
}

func decodeManagementHeader(ctx context.Context, request *mcp.CallToolRequest, result *mcp.CallToolResult) (string, string, *rpcstream.Call, error) {
	if scope := rpcstream.FromContext(ctx); scope != nil {
		if call, err := scope.Resolve(request.Params.Name, request.Params.Arguments); err == nil {
			var opID, opStatus string
			hasOutput, hErr := call.OutputHeader(func(node streamjson.Node) error {
				stNode, ok, e := node.Field("status")
				if e != nil {
					return e
				}
				if ok && stNode.Kind == '"' {
					if opStatus, e = stNode.String(128); e != nil {
						return e
					}
				}
				reqNode, ok, e := node.Field("request")
				if e != nil {
					return e
				}
				if ok && reqNode.Kind == '{' {
					idNode, idOK, ie := reqNode.Field("id")
					if ie != nil {
						return ie
					}
					if idOK && idNode.Kind == '"' {
						if opID, ie = idNode.String(1024); ie != nil {
							return ie
						}
					}
				}
				return nil
			})
			if hErr != nil {
				return "", "", nil, hErr
			}
			if hasOutput {
				return opID, opStatus, call, nil
			}
		}
	}
	var op contract.ManagementReceipt
	if err := decodeTool(result, &op); err != nil {
		return "", "", nil, err
	}
	return op.Request.ID, op.Status, nil, nil
}

func (h *hostConnector) ownerTool(ctx context.Context, name string, args json.RawMessage) (*mcp.CallToolResult, error) {
	owner, err := h.owner()
	if err != nil {
		return nil, err
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "ownward-owner-channel", Version: version}, nil)
	var transport http.RoundTripper = bearerTransport{token: h.descriptor.BearerToken, base: http.DefaultTransport, credential: func() string { return owner }}
	if scope := rpcstream.FromContext(ctx); scope != nil {
		transport = &rpcstream.RoundTripper{Scope: scope, Next: transport}
	}
	httpClient := &http.Client{Transport: transport}
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: h.descriptor.Endpoint, HTTPClient: httpClient, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	return session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

func (h *hostConnector) appendReceipts(ctx context.Context, session *mcp.ClientSession, result *mcp.CallToolResult) error {
	h.mu.Lock()
	pending := slices.Clone(h.record.Pending)
	h.mu.Unlock()
	var delivered []string
	for _, id := range pending {
		value, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "ownward_management_status", Arguments: map[string]string{"id": id}})
		if err != nil || value.IsError {
			continue
		}
		var op contract.ManagementReceipt
		if decodeTool(value, &op) != nil {
			continue
		}
		if op.Terminal() {
			result.Content = append(result.Content, receiptResult(op).Content...)
			delivered = append(delivered, id)
		} else if op.Status == "awaiting_approval" || op.Status == "declined" || op.Error != "" {
			result.Content = append(result.Content, receiptResult(op).Content...)
		}
	}
	if len(delivered) > 0 {
		h.mu.Lock()
		h.record.LastDelivered = slices.Clone(delivered)
		h.record.Pending = slices.DeleteFunc(h.record.Pending, func(id string) bool { return slices.Contains(delivered, id) })
		h.mu.Unlock()
		return h.save()
	}
	return nil
}
