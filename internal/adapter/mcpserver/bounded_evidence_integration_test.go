package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestBundledEvidenceFromLateOriginal(t *testing.T)          { testBundledLateSource(t, false) }
func TestBundledEvidenceFromLateNonRepresentative(t *testing.T) { testBundledLateSource(t, true) }

func testBundledLateSource(t *testing.T, sharedHeading bool) {
	bundlePath := os.Getenv("OWNWARD_EMBEDDING_TEST_BUNDLE")
	if bundlePath == "" {
		t.Skip("requires pinned local embedding bundle")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	bundle, e := embedding.InspectBundle(bundlePath)
	if e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	budget, e := resourcebudget.NewWithBackground(20<<20, 4<<20, 3840<<10)
	if e != nil {
		t.Fatal(e)
	}
	open := func() *boundedstore.Store {
		t.Helper()
		s, e := boundedstore.Open(ctx, filepath.Join(root, "source.sqlite"), boundedstore.Options{Budget: budget, PauseMaintenance: true})
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	store := open()
	if e = store.PublishAccess(ctx, boundedstore.AccessHeader{System: "late-source", Revision: 1}, 0); e != nil {
		t.Fatal(e)
	}
	if _, e = store.InitializeGeneration(ctx, bundle.Manifest.Space.ID); e != nil {
		t.Fatal(e)
	}
	seed := &core.StreamingAssets{Store: store, Budget: budget, Scratch: root, DiskBytes: 128 << 20}
	noise := []string{"馆员整理期刊并更新索引。", "园艺队为步道清除断枝。", "编辑核实引文页码。", "会计核对发票金额。", "面包店清点烤盘。", "志愿者分发饮水。", "检修组替换灯泡。", "站务员记录车次。", "教师收集家庭作业。", "场务复核座位编号。"}
	target := "大楼市电意外中断时，柴油发电机为疫苗冷库供电，使药品持续保持低温。"
	transit := "药品在公路转运途中靠装有干冰的保温箱持续保持低温，送达后入疫苗冷库。"
	lines := make([]string, 780)
	for i := range lines {
		line := fmt.Sprintf("工作笔记%04d。", i)
		for n := 0; len(line) < 265; n++ {
			line += noise[(i+i/11+n)%len(noise)]
		}
		lines[i] = line
	}
	lines[777], lines[80] = target, transit
	for j, i := range []int{21, 95, 174, 260, 368, 481, 622, 704} {
		lines[i] = fmt.Sprintf("轮值%02d。大楼市电意外中断时，柴油发电机为楼道照明供电，疫苗冷库未接入该回路。", j)
	}
	for j, i := range []int{6, 158, 338, 507} {
		lines[i] = fmt.Sprintf("轮值%02d。运输保温箱在仓库盘点时备用，空箱与药品分开，不用于现场冷库供电。", j)
	}
	if sharedHeading {
		heading := strings.Repeat("现场资料副本。", 8)
		for _, i := range []int{777, 80, 21, 95, 174, 260, 368, 481, 622, 704, 6, 158, 338, 507} {
			lines[i] = heading + lines[i]
		}
		// These expected complete original passages were fixed before inference.
		target, transit = heading+target, heading+transit
	}
	body := strings.Join(lines, "\n")
	asset, e := seed.Create(ctx, contract.CreateInput{Content: body})
	if e != nil {
		t.Fatal(e)
	}
	if e = seed.Close(); e != nil {
		t.Fatal(e)
	}
	cold := time.Now()
	m, e := embedding.OpenVerifiedManaged(bundle, true)
	if e != nil {
		t.Fatal(e)
	}
	defer m.Close()
	var session *mcp.ClientSession
	connect := func() func() {
		t.Helper()
		store := open()
		s := &core.StreamingAssets{Store: store, Budget: budget, Scratch: root, DiskBytes: 128 << 20, Embedder: m}
		s.BindRelatedCleanup()
		server := NewStreamingStorage(s, "real-b3", root, budget, 128<<20)
		host := httptest.NewServer(server.HTTPHandler())
		var err error
		session, err = mcp.NewClient(&mcp.Implementation{Name: "source-check", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: host.URL + "/mcp", DisableStandaloneSSE: true}, nil)
		if err != nil {
			host.Close()
			server.Close()
			s.Close()
			t.Fatal(err)
		}
		return func() {
			session.Close()
			host.Close()
			server.Close()
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	closeHost := connect()
	defer func() {
		if closeHost != nil {
			closeHost()
		}
	}()
	call := func(ctx context.Context, name string, args, out any) error {
		r, e := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if e != nil {
			return e
		}
		if r.IsError {
			if len(r.Content) > 0 {
				if msg, ok := r.Content[0].(*mcp.TextContent); ok {
					return fmt.Errorf("tool %s: %s", name, msg.Text)
				}
			}
			return fmt.Errorf("tool %s failed", name)
		}
		raw, e := json.Marshal(r.StructuredContent)
		if e != nil {
			return e
		}
		return json.Unmarshal(raw, out)
	}
	common := "I am comparing the safeguard in the original operating record. One incident happened inside the facility and another during distribution. The measures are different. I need a grounded answer for the particular event described here, with the mechanism and its applicable condition supported by the text. "
	questions := []string{common + "This was a sudden loss of municipal electricity inside the clinic, while the doses were in their usual storage room, not in transit. Which safeguard kept the doses cold?", common + "This was a road delivery outside the building, with the doses in a carrier, not a loss of electricity at the clinic. Which safeguard kept the doses cold?"}
	for j, q := range []string{questions[0], questions[0], questions[1]} {
		start := time.Now()
		targetTime := 2 * time.Second
		totalTime := 4 * time.Second
		want := target
		if j == 0 {
			start = cold
			targetTime = 6 * time.Second
			totalTime = 8 * time.Second
		}
		if j == 2 {
			want = transit
		}
		round, end := context.WithDeadline(ctx, start.Add(8*time.Second))
		in := contract.EvidenceSearchInput{SourceID: asset.ID, Query: q, Limit: 8}
		verified := false
		searches, reads := 0, 0
		for time.Now().Before(start.Add(8 * time.Second)) {
			var p contract.EvidenceSearchPage
			e = call(round, "ownward_evidence_search", in, &p)
			if e != nil {
				break
			}
			searches++
			ids := make([]string, 0, len(p.Evidence))
			for _, r := range p.Evidence {
				ids = append(ids, r.ID)
			}
			if len(ids) > 0 {
				var got contract.EvidenceReadPage
				e = call(round, "ownward_evidence_read", contract.EvidenceReadInput{IDs: ids}, &got)
				if e != nil {
					break
				}
				reads++
				for _, r := range got.Items {
					if r.SourceID == asset.ID && r.SourceRevision == 1 && r.Basis != "" && !r.HasUnshownClarifications && r.Text == want {
						verified = true
						break
					}
				}
			}
			if verified || !p.Incomplete || p.NextCursor == "" || p.NextCursor == in.Cursor {
				break
			}
			in.Cursor = p.NextCursor
		}
		end()
		elapsed := time.Since(start)
		t.Logf("case=%d source_bytes=%d query_bytes=%d searches=%d batch_reads=%d verified=%v elapsed=%v", j, len(body), len(q), searches, reads, verified, elapsed)
		if !verified || e != nil || elapsed > targetTime || elapsed > totalTime {
			t.Errorf("did not reach correct evidence and waiting target: %v", e)
		}
	}
	// Evict from the one-source pool with another search, then restart the
	// store and kernel. Each comparison uses only the public continuation.
	in := contract.EvidenceSearchInput{SourceID: asset.ID, Query: questions[0], Limit: 8}
	var first, next, again contract.EvidenceSearchPage
	if e = call(ctx, "ownward_evidence_search", in, &first); e != nil || !first.Incomplete || first.NextCursor == "" {
		t.Fatalf("missing continuation: %v", e)
	}
	in.Cursor = first.NextCursor
	if e = call(ctx, "ownward_evidence_search", in, &next); e != nil || len(next.Evidence) == 0 || next.NextCursor == in.Cursor {
		t.Fatalf("no progress: %v", e)
	}
	changed := in
	changed.Query = questions[1]
	if e = call(ctx, "ownward_evidence_search", changed, &again); e == nil {
		t.Fatal("accepted a different query")
	}
	var other contract.MutationResult
	if e = call(ctx, "ownward_create", map[string]any{"content": "另一个资料库条目。", "client_operation_id": "eviction-control"}, &other); e != nil {
		t.Fatal(e)
	}
	if e = call(ctx, "ownward_evidence_search", contract.EvidenceSearchInput{SourceID: other.ID, Query: questions[0]}, &again); e != nil {
		t.Fatal(e)
	}
	checkReplay := func(stage string) {
		t.Helper()
		var page contract.EvidenceSearchPage
		if e := call(ctx, "ownward_evidence_search", in, &page); e != nil || !reflect.DeepEqual(page, next) {
			t.Fatalf("changed continuation after %s: %v", stage, e)
		}
	}
	checkReplay("eviction")
	closeHost()
	closeHost = nil
	closeHost = connect()
	checkReplay("store reopen")
	var update contract.MutationResult
	if e = call(ctx, "ownward_update", map[string]any{"id": asset.ID, "expected_revision": 1, "content": "现行版本已经改变。", "client_operation_id": "changed-source"}, &update); e != nil {
		t.Fatal(e)
	}
	if e = call(ctx, "ownward_evidence_search", in, &again); e == nil {
		t.Fatal("accepted old cursor after source revision")
	}

}
