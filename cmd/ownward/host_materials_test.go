package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/hostmaterials"
)

func TestCodexConfigureLocalModeAndRejectsRetiredConnectionFlag(t *testing.T) {
	var out bytes.Buffer
	if err := configureCodex(nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "本机") {
		t.Fatalf("unexpected codex-configure output: %s", out.String())
	}
	if err := configureCodex([]string{"--connection", "retired.json"}, io.Discard, io.Discard); err == nil {
		t.Fatal("expected retired --connection flag to fail")
	}
}

func TestHostCheckBatchWaitingCost(t *testing.T) {
	f := newHostFixture(t)
	s, _ := f.connect(t, "cost-sample")
	refs := make([]string, 0, 32)
	for i := 0; i < 32; i++ {
		v := hostCall(t, s, "ownward_create", map[string]any{"content": fmt.Sprintf("资料%d。%s", i, strings.Repeat("用户信息。", 400))}, true)
		var created struct {
			Result contract.MutationResult `json:"result"`
		}
		if err := decodeTool(v, &created); err != nil {
			t.Fatal(err)
		}
		var read contract.InformationRead
		if err := decodeTool(hostCall(t, s, "ownward_read", map[string]string{"id": created.Result.Information.ID}, true), &read); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, read.Basis)
	}
	start := time.Now()
	for i := 0; i < 20; i++ {
		var checks struct {
			Results []contract.InformationCheck `json:"results"`
		}
		if err := decodeTool(hostCall(t, s, "ownward_check", map[string]any{"bases": refs}, true), &checks); err != nil {
			t.Fatal(err)
		}
		if len(checks.Results) != 32 {
			t.Fatal("遗漏核对")
		}
		for _, c := range checks.Results {
			if c.Status != "unchanged" {
				t.Fatal(c)
			}
		}
	}
	t.Logf("32项 MCP 批量核对，20轮平均 %.3f ms；没有外部模型调用", float64(time.Since(start).Microseconds())/20000)
}

func TestHostMaterialsContinueAcrossSessionsZeroSetup(t *testing.T) {
	f := newHostFixture(t)
	t.Setenv("OWNWARD_HOST_STATE", filepath.Join(t.TempDir(), "materials"))
	s, h := f.connect(t, "native-codex")
	value := hostCall(t, s, "ownward_create", map[string]any{"content": "我一直住北京。"}, true)
	var c struct {
		Result contract.MutationResult `json:"result"`
	}
	if err := decodeTool(value, &c); err != nil {
		t.Fatal(err)
	}
	read := hostCall(t, s, "ownward_read", map[string]string{"id": c.Result.Information.ID}, true)
	var r contract.InformationRead
	if err := decodeTool(read, &r); err != nil {
		t.Fatal(err)
	}
	hostCall(t, s, "ownward_host_event", map[string]any{"event": "PostToolUse", "session_id": "session-one", "tool_name": "mcp__ownward__ownward_read", "tool_response": read}, true)
	hostCall(t, s, "ownward_update", map[string]any{"id": r.Information.ID, "expected_revision": 1, "content": "此前住北京，2026年9月搬到杭州。"}, true)
	output := hostCall(t, s, "ownward_host_event", map[string]any{"event": "UserPromptSubmit", "session_id": "session-one", "turn_id": "t2"}, true)
	var hook hostHookOutput
	if err := decodeTool(output, &hook); err != nil {
		t.Fatal(err)
	}
	if hook.Specific == nil || !strings.Contains(hook.Specific.Context, `"status":"changed"`) || !strings.Contains(hook.Specific.Context, r.Basis) || strings.Contains(hook.Specific.Context, "搬到杭州") {
		t.Fatal("失效状态或原文边界错误", hook)
	}
	resumed, h2 := f.connect(t, "native-codex")
	output = hostCall(t, resumed, "ownward_host_event", map[string]any{"event": "SessionStart", "source": "resume", "session_id": "session-one"}, true)
	if err := decodeTool(output, &hook); err != nil || hook.Specific == nil || !strings.Contains(hook.Specific.Context, `"status":"changed"`) {
		t.Fatal(hook, err)
	}
	if h2.system == "" || h2.system != h.system {
		t.Fatalf("未恢复同一体系身份: %q vs %q", h.system, h2.system)
	}
	read = hostCall(t, resumed, "ownward_read", map[string]string{"id": r.Information.ID}, true)
	hostCall(t, resumed, "ownward_host_event", map[string]any{"event": "PostToolUse", "session_id": "session-one", "tool_name": "mcp__ownward__ownward_read", "tool_response": read}, true)
	output = hostCall(t, resumed, "ownward_host_event", map[string]any{"event": "SessionStart", "source": "clear", "session_id": "session-one"}, true)
	if err := decodeTool(output, &hook); err != nil {
		t.Fatal(err)
	}
}

func TestHookDoesNotTrackReasoningBasisOrOtherTools(t *testing.T) {
	state := hostmaterials.WorkingSet{Version: 1}
	data := json.RawMessage(`{"structuredContent":{"basis":{"established":"not a source"}}}`)
	if err := observeMaterial(&state, hostMaterialEvent{Tool: "mcp__other__analyze", Response: data}); err != nil {
		t.Fatal(err)
	}
	if len(state.Materials) != 0 {
		t.Fatal("思考字段被当成来源引用")
	}
}
