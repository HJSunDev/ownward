package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/HJSunDev/ownward/internal/adapter/mcpserver"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func organizeRequestID(principal, asset string) string {
	sum := sha256.Sum256([]byte("organize\x00" + principal + "\x00" + asset))
	return "organize-" + hex.EncodeToString(sum[:16])
}

func (h *hostConnector) addOrganizationDemand(proxy *mcp.Server, call func(ctx context.Context, request *mcp.CallToolRequest, name string, args any) (*mcp.CallToolResult, error)) {
	mcp.AddTool(proxy, &mcp.Tool{
		Name:        "ownward_organize",
		Description: "仅当当前需求确需某份待办长资料的完整语义组织与图关系时使用：为该资产领取执行凭据并返回组织工作材料，分析完成后须用 ownward_semantic_submit 携带 execution_lease 提交结果；普通原文读取或词法检索无需调用本工具。",
		Annotations: mcpserver.ClosedWorldAnnotations(false, false, false),
	}, func(ctx context.Context, request *mcp.CallToolRequest, in struct {
		ID string `json:"id"`
	}) (*mcp.CallToolResult, map[string]any, error) {
		if in.ID == "" || len(in.ID) > 256 {
			return nil, nil, errors.New("资料身份无效")
		}
		result, err := call(ctx, request, "ownward_status", map[string]any{"id": in.ID})
		if err != nil || result.IsError {
			return result, nil, err
		}
		var status struct {
			Organization contract.OrganizationState
		}
		if err = decodeTool(result, &status); err != nil {
			return nil, nil, err
		}
		if status.Organization.Status == "ready" || status.Organization.Status == "uncertain" {
			return result, nil, nil
		}
		if status.Organization.RequiredAction != "ownward_semantic_jobs" {
			return result, nil, nil
		}
		claimResult, err := call(ctx, request, "ownward_semantic_jobs", map[string]any{"action": "claim", "asset_id": in.ID, "request_id": organizeRequestID(contract.LocalPrincipalV2, in.ID)})
		if err != nil {
			return nil, nil, err
		}
		if claimResult.IsError {
			return claimResult, nil, nil
		}
		var claim contract.OrganizationJobResult
		if err = decodeTool(claimResult, &claim); err != nil {
			return nil, nil, err
		}
		if claim.Claim == nil {
			return nil, map[string]any{
				"status":       "held",
				"id":           in.ID,
				"organization": status.Organization,
				"message":      "组织待办已存在但当前不可领取（已有持有者或正在完成）；待办保留，可用 ownward_status 核对，待凭据释放或到期后重试。",
			}, nil
		}
		workResult, err := call(ctx, request, "ownward_semantic_work", map[string]any{"asset_ids": []string{claim.Claim.AssetID}, "lease": claim.Claim.Lease})
		if err != nil {
			return nil, nil, err
		}
		if workResult.IsError {
			return nil, map[string]any{"status": "claimed", "id": in.ID, "lease": claim.Claim, "message": "已领取但组织材料暂不可用；凭据有效期内可重试 ownward_semantic_work，或释放后重试。"}, nil
		}
		var work struct {
			Work json.RawMessage `json:"work"`
		}
		if err = decodeTool(workResult, &work); err != nil {
			return nil, nil, err
		}
		return nil, map[string]any{
			"status": "claimed",
			"id":     in.ID,
			"lease":  claim.Claim,
			"work":   work.Work,
			"submit": "完成后用 ownward_semantic_submit 提交，execution_lease 填入每项 submission；同一工作不会被重复领取。",
		}, nil
	})
}
