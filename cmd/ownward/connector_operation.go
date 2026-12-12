package main

import (
	"context"
	"crypto/rand"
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
	if scope := rpcstream.FromContext(ctx); scope != nil && request.Params.Name == "ownward_evidence_search" {
		call, err := scope.Resolve(request.Params.Name, request.Params.Arguments)
		if err != nil {
			return nil, err
		}
		var cancel context.CancelFunc
		ctx, cancel = call.WorkContext(ctx)
		defer cancel()
	}
	if !isMutatingToolCall(ctx, request) {
		return h.forward(ctx, session, &mcp.CallToolParams{Name: request.Params.Name, Arguments: request.Params.Arguments})
	}

	explicitID, err := extractRequestClientOperationID(ctx, request)
	if err != nil {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
	}
	var state struct {
		Generation uint64 `json:"generation"`
	}
	if err := h.controlWithReconnect(ctx, "generation", nil, &state); err != nil {
		return nil, err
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
	}
	params := &mcp.CallToolParams{
		Meta:      mcp.Meta{"ownward/operation": op.ID, "ownward/generation": op.Generation},
		Name:      request.Params.Name,
		Arguments: request.Params.Arguments,
	}
	opCtx := contract.WithOperation(ctx, op)
	return h.forward(opCtx, session, params)
}
