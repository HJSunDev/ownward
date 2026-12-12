package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func isAssetMutation(name string) bool {
	return name == "ownward_create" || name == "ownward_create_batch" || name == "ownward_update" || name == "ownward_curate" || name == "ownward_purge"
}

func isMutatingToolCall(ctx context.Context, request *mcp.CallToolRequest) bool {
	if request == nil || !isAssetMutation(request.Params.Name) {
		return false
	}
	if request.Params.Name != "ownward_purge" {
		return true
	}
	if scope := rpcstream.FromContext(ctx); scope != nil && rpcstream.StorageTool(request.Params.Name) {
		if call, err := scope.Resolve(request.Params.Name, request.Params.Arguments); err == nil {
			if actNode, ok, fErr := call.Arguments.Field("action"); fErr == nil && ok && actNode.Kind == '"' {
				if act, sErr := actNode.String(64); sErr == nil && strings.TrimSpace(act) == contract.PurgeActionStatus {
					return false
				}
			}
			return true
		}
	}
	if len(request.Params.Arguments) > 0 {
		var obj struct {
			Action string `json:"action"`
		}
		if json.Unmarshal(request.Params.Arguments, &obj) == nil && strings.TrimSpace(obj.Action) == contract.PurgeActionStatus {
			return false
		}
	}
	return true
}

func mutationDigest(name string, args json.RawMessage) string {
	var value any
	if json.Unmarshal(args, &value) == nil {
		if m, ok := value.(map[string]any); ok {
			delete(m, "client_operation_id")
			delete(m, "organization_mode")
			if name == "ownward_create_batch" {
				if items, ok := m["items"].([]any); ok {
					for _, item := range items {
						if im, ok := item.(map[string]any); ok {
							delete(im, "client_operation_id")
							delete(im, "organization_mode")
						}
					}
				}
			}
			value = m
		}
	}
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(append([]byte(name+":"), data...))
	return hex.EncodeToString(sum[:])
}

func requestMutationDigest(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if scope := rpcstream.FromContext(ctx); scope != nil && rpcstream.StorageTool(name) {
		call, err := scope.Resolve(name, args)
		if err != nil {
			return "", err
		}
		return rpcstream.CanonicalCallDigest(ctx, call.Tool, call.Arguments)
	}
	return mutationDigest(name, args), nil
}

func extractRequestClientOperationID(ctx context.Context, request *mcp.CallToolRequest) (string, error) {
	metaID := ""
	if request.Params.Meta != nil {
		if raw, ok := request.Params.Meta["ownward/operation"].(string); ok && strings.TrimSpace(raw) != "" {
			metaID = strings.TrimSpace(raw)
		}
	}
	fieldID := ""
	if scope := rpcstream.FromContext(ctx); scope != nil && rpcstream.StorageTool(request.Params.Name) {
		if call, err := scope.Resolve(request.Params.Name, request.Params.Arguments); err == nil {
			if n, ok, fErr := call.Arguments.Field("client_operation_id"); fErr != nil {
				return "", fErr
			} else if ok && n.Kind != 'n' {
				if n.Kind != '"' {
					return "", errors.New("client_operation_id 必须为字符串")
				}
				val, sErr := n.String(256)
				if sErr != nil || strings.TrimSpace(val) == "" {
					return "", errors.New("client_operation_id 无效")
				}
				fieldID = strings.TrimSpace(val)
			}
		}
	} else if len(request.Params.Arguments) > 0 {
		var obj map[string]json.RawMessage
		if json.Unmarshal(request.Params.Arguments, &obj) == nil {
			if raw, exists := obj["client_operation_id"]; exists && string(raw) != "null" {
				var s string
				if json.Unmarshal(raw, &s) != nil || strings.TrimSpace(s) == "" || len(s) > 256 {
					return "", errors.New("client_operation_id 无效")
				}
				fieldID = strings.TrimSpace(s)
			}
		}
	}
	if metaID != "" && fieldID != "" && metaID != fieldID {
		return "", errors.New("client_operation_id 与传输操作身份不一致")
	}
	if fieldID != "" {
		return fieldID, nil
	}
	return metaID, nil
}

func connectionID() string {
	var data [24]byte
	if _, err := rand.Read(data[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(data[:])
}

func (h *hostConnector) callProduct(ctx context.Context, request *mcp.CallToolRequest, session *mcp.ClientSession) (*mcp.CallToolResult, error) {
	active := h.currentSession(session)
	if !isMutatingToolCall(ctx, request) {
		res, err := active.CallTool(ctx, &mcp.CallToolParams{Name: request.Params.Name, Arguments: request.Params.Arguments})
		if err != nil && ctx.Err() == nil {
			if next, rErr := h.reconnectSession(ctx, active); rErr == nil {
				return next.CallTool(ctx, &mcp.CallToolParams{Name: request.Params.Name, Arguments: request.Params.Arguments})
			}
		}
		return res, err
	}

	explicitID, err := extractRequestClientOperationID(ctx, request)
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
	}
	digest, err := requestMutationDigest(ctx, request.Params.Name, request.Params.Arguments)
	if err != nil {
		return nil, err
	}
	var state struct {
		Generation uint64 `json:"generation"`
	}
	if err := h.controlCall(ctx, "generation", nil, &state); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if next, rErr := h.reconnectSession(ctx, active); rErr == nil {
			active = next
			if cErr := h.controlCall(ctx, "generation", nil, &state); cErr != nil {
				return nil, cErr
			}
		} else {
			return nil, err
		}
	}
	if state.Generation == 0 {
		return nil, errors.New("服务未提供提交接续能力")
	}
	opID := explicitID
	if opID == "" {
		opID = connectionID()
	}
	op := contract.OperationIdentity{
		ID:         opID,
		Generation: state.Generation,
		Kind:       request.Params.Name,
		Digest:     digest,
	}
	params := &mcp.CallToolParams{
		Meta:      mcp.Meta{"ownward/operation": op.ID, "ownward/generation": op.Generation},
		Name:      request.Params.Name,
		Arguments: request.Params.Arguments,
	}
	opCtx := contract.WithOperation(ctx, op)
	result, err := active.CallTool(opCtx, params)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		next, rErr := h.reconnectSession(ctx, active)
		if rErr != nil {
			return nil, errUpstreamUnavailable
		}
		result, err = next.CallTool(opCtx, params)
		if err != nil {
			return nil, errUpstreamUnavailable
		}
	}
	if result != nil && !result.IsError && h.organization != nil {
		select {
		case h.organization.wake <- struct{}{}:
		default:
		}
	}
	return result, nil
}
