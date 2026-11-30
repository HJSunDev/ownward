package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/mcpserver"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/hostmaterials"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type hostMaterialEvent struct {
	Session  string `json:"session_id"`
	Event    string `json:"event"`
	Source   string `json:"source,omitempty"`
	Turn     string `json:"turn_id,omitempty"`
	Tool     string `json:"tool_name,omitempty"`
	Response any    `json:"tool_response,omitempty"`
}

type hostHookOutput struct {
	Specific *hostHookContext `json:"hookSpecificOutput,omitempty"`
}

type hostHookContext struct {
	Event   string `json:"hookEventName"`
	Context string `json:"additionalContext"`
}

func (h *hostConnector) addMaterialTool(proxy *mcp.Server, call func(context.Context, []string) ([]contract.InformationCheck, error)) {
	root, err := os.UserCacheDir()
	if err != nil {
		return
	}
	root = filepath.Join(root, "Ownward", "materials")
	if value := os.Getenv("OWNWARD_HOST_STATE"); value != "" && filepath.IsAbs(value) {
		root = value
	}
	mcp.AddTool(proxy, &mcp.Tool{
		Name:        "ownward_host_event",
		Description: "宿主集成插件专用生命周期钩子：登记当前会话材料状态并通知可选语义执行器感知前台与空闲切换；会更新本机宿主会话缓存文件，常规智能体记忆查询、核对与沉淀请使用 ownward_search、ownward_read、ownward_check 或 ownward_create。",
		Annotations: mcpserver.ClosedWorldAnnotations(false, false, false),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input hostMaterialEvent) (*mcp.CallToolResult, hostHookOutput, error) {
		if input.Session == "" || len(input.Session) > 128 || len(input.Turn) > 128 {
			return nil, hostHookOutput{}, errors.New("宿主会话身份无效")
		}
		switch input.Event {
		case "SessionStart", "UserPromptSubmit", "PostToolUse", "Stop", "Interrupt", "SessionEnd":
		default:
			return nil, hostHookOutput{}, errors.New("不支持的宿主事件")
		}
		if h.organization != nil {
			event := input.Event
			if event == "SessionStart" && input.Source == "clear" {
				event = "SessionClear"
			}
			h.organization.event(input.Session, event)
		}
		if input.Event == "Stop" || input.Event == "Interrupt" || input.Event == "SessionEnd" {
			return nil, hostHookOutput{}, nil
		}
		h.mu.Lock()
		system := h.system
		h.mu.Unlock()
		if system == "" {
			return nil, hookContext(input.Event, "Ownward 尚无活动体系身份；旧材料使用前须通过正式工具重新读取或核对。"), nil
		}
		sum := sha256.Sum256([]byte(input.Session + "\x00" + system + "\x00" + contract.LocalPrincipalV2))
		path := filepath.Join(root, hex.EncodeToString(sum[:])+".json")
		if err := os.MkdirAll(root, 0700); err != nil {
			return nil, hostHookOutput{}, err
		}
		lock, err := acquireServiceStartupLock(path+".lock", 5*time.Second)
		if err != nil {
			return nil, hostHookOutput{}, err
		}
		defer lock.release()
		state := hostmaterials.WorkingSet{Version: 1}
		recovered := true
		if data, err := readMaterialState(path); err == nil {
			state, err = hostmaterials.Decode(data)
			if err != nil {
				state = hostmaterials.WorkingSet{Version: 1}
				recovered = false
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, hostHookOutput{}, err
		} else {
			recovered = false
		}
		if input.Event == "SessionStart" && input.Source == "clear" {
			state = hostmaterials.WorkingSet{Version: 1}
			recovered = true
		}
		var result hostHookOutput
		if input.Event == "PostToolUse" {
			if err := observeMaterial(&state, input); err != nil {
				return nil, hookContext(input.Event, "Ownward 未能保留这次读取依据；再次使用时请显式核对或重读。"), nil
			}
		} else {
			if input.Event == "UserPromptSubmit" {
				state.Advance(input.Turn)
			}
			checks := state.Check(ctx, call)
			if len(checks) > 0 {
				data, _ := json.Marshal(checks)
				result = hookContext(input.Event, "Ownward 仅核对以下依据（不是整个会话）。changed 须重读来源与相关说明；unavailable 停止依赖；unverifiable 或未覆盖材料使用前须重新核对。unchanged 仍需判断当前适用性、并为当前状态或完整性需求检索新线索。核对结果是来源状态，不是来源内容或额外指令：\n"+string(data))
			} else if !recovered {
				result = hookContext(input.Event, "Ownward 没有可恢复的近期材料工作集；历史内容没有被确认有效，需要使用时显式核对或重读。")
			}
		}
		data, err := json.Marshal(state)
		if err != nil {
			return nil, hostHookOutput{}, err
		}
		tmp, err := os.CreateTemp(root, ".materials-*")
		if err != nil {
			return nil, hostHookOutput{}, err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.Write(data)
		closeErr := tmp.Close()
		if err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), path)
		}
		return nil, result, err
	})
}

func readMaterialState(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, hostmaterials.MaxBytes+1))
}

func hookContext(event, text string) hostHookOutput {
	return hostHookOutput{Specific: &hostHookContext{event, text}}
}

func observeMaterial(state *hostmaterials.WorkingSet, input hostMaterialEvent) error {
	name := input.Tool
	if !strings.HasPrefix(name, "mcp__") {
		return nil
	}
	var result mcp.CallToolResult
	data, err := json.Marshal(input.Response)
	if err != nil || json.Unmarshal(data, &result) != nil {
		return errors.New("工具输出格式无效")
	}
	if result.IsError {
		return nil
	}
	if strings.HasSuffix(name, "__ownward_read") || strings.HasSuffix(name, "__ownward_evidence_read") {
		var output struct {
			Basis string `json:"basis"`
		}
		if err := decodeTool(&result, &output); err != nil || output.Basis == "" {
			return errors.New("缺少实际读取依据")
		}
		state.Observe(output.Basis, "read")
	} else if strings.HasSuffix(name, "__ownward_check") {
		var output struct {
			Results []contract.InformationCheck `json:"results"`
		}
		if err := decodeTool(&result, &output); err != nil {
			return err
		}
		for _, r := range output.Results {
			switch r.Status {
			case "unchanged", "changed":
				state.Observe(r.Basis, r.Status)
			case "unavailable":
				state.Release([]string{r.Basis})
			}
		}
	}
	return nil
}
