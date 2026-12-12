package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestStreamingStorageActualHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	root := t.TempDir()
	budget, _ := resourcebudget.New(12*resourcebudget.MiB, resourcebudget.MiB)
	store, err := boundedstore.Open(ctx, filepath.Join(root, "ownward.sqlite"), boundedstore.Options{Budget: budget})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err = store.PublishAccess(ctx, boundedstore.AccessHeader{System: "system", Revision: 1}, 0); err != nil {
		t.Fatal(err)
	}
	service := &core.StreamingAssets{Store: store, Budget: budget, Scratch: root, DiskBytes: 64 * resourcebudget.MiB}
	server := NewStreamingStorage(service, "unit-one", root, budget, 64*resourcebudget.MiB)
	httpServer := httptest.NewServer(server.HTTPHandler())
	defer httpServer.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "external-client", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL + "/mcp", DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name, operation string, args any) *mcp.CallToolResult {
		t.Helper()
		result, e := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args, Meta: mcp.Meta{"ownward/operation": operation, "ownward/generation": 1}})
		if e != nil {
			t.Fatal(e)
		}
		return result
	}
	decode := func(result *mcp.CallToolResult, out any) {
		t.Helper()
		if result.IsError {
			t.Fatalf("工具失败: %+v", result.Content)
		}
		b, e := json.Marshal(result.StructuredContent)
		if e != nil {
			t.Fatal(e)
		}
		if e = json.Unmarshal(b, out); e != nil {
			t.Fatal(e)
		}
	}
	content := strings.Repeat("保留原文：中文、引号\"、换行\n、反斜线\\。", 20000) + "末尾唯一的附加说明。\b\f"
	args := CreateInput{Content: content, Contexts: []domain.Context{{Key: " 项目 ", Value: " A "}, {Key: "项目", Value: "a"}}, Source: domain.Source{Ref: "report"}}
	var created CreateOutput
	firstWrite := call("ownward_create", "op-create", args)
	decode(firstWrite, &created)
	var shape map[string]json.RawMessage
	decode(firstWrite, &shape)
	if shape["content"] != nil || shape["information"] != nil {
		t.Fatal("write receipt echoed the input document")
	}
	if created.Basis == "" || len(created.Contexts) != 1 || created.Contexts[0].Value != "A" {
		t.Fatal("原文或场景归一化发生变化")
	}
	var retry CreateOutput
	decode(call("ownward_create", "op-create", args), &retry)
	if retry.ID != created.ID {
		t.Fatal("重复操作创建了新资产")
	}
	changed := args
	changed.Content = "different"
	if !call("ownward_create", "op-create", changed).IsError {
		t.Fatal("同操作更换正文未被拒绝")
	}
	var read ReadOutput
	decode(call("ownward_read", "", ReadInput{ID: created.ID}), &read)
	var joined strings.Builder
	current := read
	for {
		joined.WriteString(current.Content)
		if !current.HasMore {
			break
		}
		var next ReadOutput
		decode(call("ownward_read", "", ReadInput{ReadOptions: contract.ReadOptions{Continuation: current.Continuation}}), &next)
		current = next
	}
	if joined.String() != content || len(read.Clarifications) != 0 {
		t.Fatal("读回结果不一致")
	}
	basis, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(read.Basis, "b1-"))
	if err != nil {
		t.Fatal(err)
	}
	var identity struct {
		Content string `json:"c"`
	}
	json.Unmarshal(basis, &identity)
	expected := sha256.Sum256([]byte(content))
	if identity.Content != hex.EncodeToString(expected[:]) {
		t.Fatal("来源正文摘要不一致")
	}
	updated := "更新后仍是完整原文。"
	var update UpdateOutput
	decode(call("ownward_update", "op-update", UpdateInput{ID: read.ID, ExpectedRevision: 1, Content: &updated}), &update)
	var changedRead ReadOutput
	decode(call("ownward_read", "", ReadInput{ID: read.ID}), &changedRead)
	if update.Revision != 2 || changedRead.Content != updated || update.Basis != changedRead.Basis {
		t.Fatal("更新失败")
	}
	if !call("ownward_update", "op-stale", UpdateInput{ID: read.ID, ExpectedRevision: 1, Content: &updated}).IsError {
		t.Fatal("过期修订覆盖成功")
	}
	var batch CreateBatchOutput
	decode(call("ownward_create_batch", "op-batch", CreateBatchInput{Items: []CreateInput{{Content: "有效资料"}, {Content: "  "}}}), &batch)
	if len(batch.Results) != 2 || batch.Results[0].Result == nil || batch.Results[1].Error == "" {
		t.Fatal("批量逐项结果丢失")
	}
	var note CreateOutput
	selectors := []*domain.TextSelector{{Exact: "项目甲"}, {Exact: "仅适用于", Prefix: "资料"}}
	decode(call("ownward_create", "op-note", map[string]any{"content": "这份资料仅适用于项目甲。\b\f", "source": map[string]string{"actor": "", "ref": ""}, "explicit_relations": []domain.ExplicitRelation{{Type: "qualifies", TargetID: read.ID}, {Type: "qualifies", TargetID: read.ID, Selector: selectors[0]}, {Type: "qualifies", TargetID: read.ID, Selector: selectors[1]}}}), &note)
	decode(call("ownward_read", "", ReadInput{ID: read.ID}), &read)
	if len(read.Clarifications) != 3 || read.Clarifications[0].SourceID != note.ID || read.Clarifications[0].Evidence != nil || read.Clarifications[1].Evidence == nil || read.Clarifications[1].Covered || read.Clarifications[2].Evidence == nil {
		t.Fatal("明确说明未随来源交付", read.Clarifications)
	}
	noteBody := "这份资料仅适用于项目甲。\b\f"
	noteHash := sha256.Sum256([]byte(noteBody))
	epoch, e := store.SourceEpoch(ctx, note.ID)
	if e != nil {
		t.Fatal(e)
	}
	expectedSet := sha256.New()
	enc := json.NewEncoder(expectedSet)
	m, err := store.ReadAssetMeta(ctx, note.ID, note.Revision)
	if err != nil {
		t.Fatal(err)
	}
	metaHash := sha256.New()
	if err = json.NewEncoder(metaHash).Encode([]any{m.ID, m.Revision, m.CreatedAt, m.UpdatedAt, m.Kind}); err != nil {
		t.Fatal(err)
	}
	metaReader, err := store.OpenDetails(ctx, note.ID, note.Revision)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(metaHash, metaReader)
	metaReader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if e = enc.Encode([]any{note.ID, note.Revision, epoch, hex.EncodeToString(noteHash[:]), hex.EncodeToString(metaHash.Sum(nil))}); e != nil {
		t.Fatal(e)
	}
	if err := enc.Encode([3]int64{0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	for i, sel := range selectors {
		prefix := strings.Index(noteBody, sel.Exact)
		st := utf8.RuneCountInString(noteBody[:prefix])
		if e = enc.Encode([3]int64{int64(i + 1), int64(st), int64(st + utf8.RuneCountInString(sel.Exact))}); e != nil {
			t.Fatal(e)
		}
	}
	encodedBasis, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(read.Basis, "b1-"))
	var notesIdentity struct {
		Notes string `json:"n"`
	}
	json.Unmarshal(encodedBasis, &notesIdentity)
	if notesIdentity.Notes != hex.EncodeToString(expectedSet.Sum(nil)) {
		t.Fatal("依据没有绑定完整更正集合")
	}
	if err = store.PublishAccess(ctx, boundedstore.AccessHeader{System: "system", Revision: 2, Stopping: true}, 1); err != nil {
		t.Fatal(err)
	}
	if !call("ownward_read", "", ReadInput{ID: read.ID}).IsError {
		t.Fatal("停止后仍可读取")
	}
}

func TestInputPressurePreservesWriteLifetime(t *testing.T) {
	f := newStreamReplayFixture(t)
	var releases []func()
	for size := int64(16 << 20); size > 0; size /= 2 {
		if release, ok := f.service.Budget.TryAcquire(size); ok {
			releases = append(releases, release)
		}
	}
	free := func() {
		for _, r := range releases {
			r()
		}
		releases = nil
	}
	defer free()
	type reply struct {
		result *mcp.CallToolResult
		err    error
	}
	finished := make(chan reply, 1)
	go func() {
		result, err := f.session.CallTool(f.ctx, &mcp.CallToolParams{Name: "ownward_create", Arguments: map[string]any{"client_operation_id": "wait-for-input-room", "content": "write under temporary pressure"}})
		finished <- reply{result, err}
	}()
	select {
	case r := <-finished:
		t.Fatalf("ordinary write returned before budget was available: %v", r.err)
	case <-time.After(contract.EvidenceSearchTimeout + 150*time.Millisecond):
	}
	free()
	select {
	case r := <-finished:
		if r.err != nil {
			t.Fatal(r.err)
		}
		var receipt contract.MutationResult
		f.decode(r.result, &receipt)
		if receipt.ID == "" {
			t.Fatal("write did not commit")
		}
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
}
