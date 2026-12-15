package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/HJSunDev/ownward/internal/testenv"
)

func TestEmbeddingWindowsRespectWholeRunesAndSampling(t *testing.T) {
	for _, body := range []string{"", strings.Repeat("乙丙甲", 4551) + "q", strings.Repeat("x", 40960), strings.Repeat("星河🌍", 104857) + "tail"} {
		var windows []string
		err := visitRawWindows(context.Background(), strings.NewReader(body), int64(len(body)), func(w string) error {
			if len(w) > 320 || !utf8.ValidString(w) {
				t.Fatal("invalid embedding window")
			}
			windows = append(windows, w)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(body) <= 40960 {
			if strings.Join(windows, "") != body {
				t.Fatal("ordinary source has gaps")
			}
		} else if len(windows) != 130 || !strings.HasPrefix(body, windows[0]) || !strings.HasSuffix(body, windows[len(windows)-1]) {
			t.Fatal("unevenly bounded sample", len(windows))
		}
	}
}

type overlapEmbedder struct {
	embedding.HashForTesting
	started, resume        chan struct{}
	once                   sync.Once
	background, foreground atomic.Int32
}

func (e *overlapEmbedder) EmbedDocumentsBackground(ctx context.Context, v []string) ([][]float32, error) {
	e.background.Add(int32(len(v)))
	e.once.Do(func() {
		close(e.started)
		select {
		case <-e.resume:
		case <-ctx.Done():
		}
	})
	return e.HashForTesting.EmbedDocuments(ctx, v)
}
func (e *overlapEmbedder) EmbedDocuments(ctx context.Context, v []string) ([][]float32, error) {
	e.foreground.Add(int32(len(v)))
	return e.HashForTesting.EmbedDocuments(ctx, v)
}
func TestWorkerSharesOnlySameRevisionInFlight(t *testing.T) {
	m := &overlapEmbedder{HashForTesting: embedding.HashForTesting{Dimensions: 512}, started: make(chan struct{}), resume: make(chan struct{})}
	s, db, ctx := openTestStreamingCore(t, m)
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	a, err := s.Create(ctx, contract.CreateInput{Content: strings.Repeat("z", 640)})
	if err != nil {
		t.Fatal(err)
	}
	candidates, e := db.BaseVectorCandidates(ctx, 1, "", 0)
	if e != nil || len(candidates) != 1 || candidates[0].Meta.ID != a.ID {
		t.Fatal(candidates, e)
	}
	c := candidates[0]
	done := make(chan error, 1)
	go func() {
		_, err := s.computeBase(ctx, c, workerWindowEmbedder{VectorCapability: m, owner: s, background: true, bytes: 128 * 1024})
		done <- err
	}()
	select {
	case <-m.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go func() { time.Sleep(50 * time.Millisecond); close(m.resume) }()
	v, e := s.organizationBase(WithOrganizationWorker(ctx), c.Meta, c.Generation, c.ExpectedHeadID)
	if e != nil || len(v) != 512 {
		t.Fatal(e, len(v))
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if m.background.Load() != 2 || m.foreground.Load() != 0 {
		t.Fatal("unexpected duplicate windows", m.background.Load(), m.foreground.Load())
	}
	if _, e = s.organizationBase(WithOrganizationWorker(ctx), c.Meta, c.Generation, c.ExpectedHeadID); e != nil || m.background.Load() != 4 || m.foreground.Load() != 0 {
		t.Fatal(e, m.background.Load(), m.foreground.Load())
	}
}

func TestBaseVectorSurvivesMetadataOnlyUpdateAndArchivedFill(t *testing.T) {
	v := &hookedVector{base: embedding.HashForTesting{Dimensions: 512}, spaceID: "bounded-space"}
	s, db, ctx := openTestStreamingCore(t, v)
	m, e := s.Create(ctx, contract.CreateInput{Content: strings.Repeat("文字 material ", 90)})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.DrainShortVectors(ctx); e != nil {
		t.Fatal(e)
	}
	g, _, e := db.Generation(ctx)
	if e != nil {
		t.Fatal(e)
	}
	original, e := db.CurrentOrganization(ctx, g, m.ID)
	if e != nil {
		t.Fatal(e)
	}
	before, e := db.RawEmbedding(ctx, original)
	if e != nil || len(before) != 512 {
		t.Fatal(e)
	}
	contexts := []domain.Context{{Key: "project", Value: "synthetic"}}
	if _, e = s.Update(ctx, contract.UpdateInput{ID: m.ID, ExpectedRevision: 1, Contexts: &contexts}); e != nil {
		t.Fatal(e)
	}
	after, e := db.CurrentOrganization(ctx, g, m.ID)
	if e != nil || after.ID == original.ID {
		t.Fatal(after, e)
	}
	newVector, e := db.RawEmbedding(ctx, after)
	if e != nil || len(newVector) != len(before) {
		t.Fatal(e)
	}
	for i, x := range before {
		if x != newVector[i] {
			t.Fatal("raw vector changed on metadata update")
		}
	}
	second, e := s.Create(ctx, contract.CreateInput{Content: "other archived material"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Curate(ctx, contract.CurateRequest{Action: "remove", Targets: []contract.CurateTarget{{ID: second.ID, ExpectedRevision: 1}}}); e != nil {
		t.Fatal(e)
	}
	if e = s.DrainShortVectors(ctx); e != nil {
		t.Fatal(e)
	}
	state, e := s.Organization(second.ID)
	if e != nil || state.Status != "local_vector_ready" {
		t.Fatal(state, e)
	}
}

func TestSemanticPageCoverageBoundToActualLease(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	body := strings.Repeat("片段 🌍 repeated text \"\n", 7200)
	m, e := s.Create(ctx, contract.CreateInput{Content: body})
	if e != nil {
		t.Fatal(e)
	}
	id := m.ID
	claim := func(idempotency string) contract.OrganizationLease {
		v, e := s.OrganizationJobs(ctx, contract.OrganizationJobRequest{Action: "claim", RequestID: idempotency, AssetID: id})
		if e != nil || v.Claim == nil {
			t.Fatal(v, e)
		}
		return *v.Claim
	}
	l := claim("p1")
	first, e := s.LeasedWorkPage(ctx, l, 0)
	if e != nil {
		t.Fatal(e)
	}
	check := func(w semantics.Work) {
		b, e := json.Marshal(struct {
			Work []semantics.Work `json:"work"`
		}{[]semantics.Work{w}})
		if e != nil || len(b) > semanticPageBytes || len(w.Passages) == 0 {
			t.Fatalf("invalid work page %d %v", len(b), e)
		}
	}
	check(first)
	if first.TargetComplete || first.NextPassageOffset == nil || first.CoveredEndRune != first.PageEndRune {
		t.Fatal(first.CoveredEndRune)
	}
	tail, e := s.LeasedWorkPage(ctx, l, first.TotalPassages-1)
	if e != nil {
		t.Fatal(e)
	}
	check(tail)
	if tail.TargetComplete || tail.CoveredEndRune != first.CoveredEndRune {
		t.Fatal("jump advanced coverage")
	}
	sub := semantics.Submission{Schema: semantics.SubmissionSchema, WorkID: first.ID, AssetID: id, Revision: 1, ExecutionLease: l.Lease, Capability: semantics.Capability{ID: "fixture", Version: "1"}, Status: "complete", Analysis: semantics.Analysis{Summary: "synthetic"}}
	if _, e = s.SubmitSemantic(ctx, sub); e == nil {
		t.Fatal("partial work was accepted")
	}
	if _, e = s.OrganizationJobs(ctx, contract.OrganizationJobRequest{Action: "release", AssetID: id, Lease: l.Lease}); e != nil {
		t.Fatal(e)
	}
	l = claim("p2")
	tail, e = s.LeasedWorkPage(ctx, l, first.TotalPassages-1)
	if e != nil || tail.CoveredEndRune != 0 {
		t.Fatal(tail.CoveredEndRune, e)
	}
	var content strings.Builder
	for offset := 0; ; {
		page, e := s.LeasedWorkPage(ctx, l, offset)
		if e != nil {
			t.Fatal(e)
		}
		check(page)
		for _, p := range page.Passages {
			content.WriteString(p.Text)
		}
		if page.TargetComplete {
			break
		}
		if page.NextPassageOffset == nil || *page.NextPassageOffset <= offset {
			t.Fatal("no progress")
		}
		offset = *page.NextPassageOffset
	}
	if content.String() != body {
		t.Fatal("source coverage mismatch")
	}
	sub.ExecutionLease = l.Lease
	if _, e = s.SubmitSemantic(ctx, sub); e != nil {
		t.Fatal(e)
	}
}

func TestBatchOnlySuccessfulSubmissionHasOrganization(t *testing.T) {
	raw, err := json.Marshal([]contract.SemanticSubmissionResult{
		{WorkID: "failed", Error: "rejected"},
		{WorkID: "accepted", Organization: contract.OrganizationState{Status: "organized"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]json.RawMessage
	if err = json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || len(rows[0]) != 2 || rows[0]["work_id"] == nil || rows[0]["error"] == nil ||
		rows[0]["organization"] != nil || string(rows[1]["organization"]) != `{"status":"organized"}` || rows[1]["error"] != nil {
		t.Fatalf("wrong public batch result: %s", raw)
	}
}

func TestReasonOwnedByOrganization(t *testing.T) {
	for _, archive := range []bool{false, true} {
		t.Run(fmt.Sprint(archive), func(t *testing.T) {
			ctx, s, db := openAuthenticatedStreaming(t)
			s.BindRelatedCleanup()
			const quote = "supplement-four-flags"
			b, e := s.Create(ctx, contract.CreateInput{Content: quote})
			if e != nil {
				t.Fatal(e)
			}
			a, e := s.Create(ctx, contract.CreateInput{Content: "primary", Relations: []domain.ExplicitRelation{{Type: "supports", TargetID: b.ID}}})
			if e != nil {
				t.Fatal(e)
			}
			ws, e := s.SemanticWorkFor(ctx, []string{a.ID})
			if e != nil || len(ws) != 1 {
				t.Fatal(e)
			}
			w := ws[0]
			if len(w.Candidates) == 0 || w.Candidates[0].ID != b.ID {
				t.Fatal("missing reference")
			}
			sub := semantics.Submission{Schema: semantics.SubmissionSchema, WorkID: w.ID, AssetID: a.ID, Revision: 1, Status: "uncertain", Uncertainty: quote, Capability: semantics.Capability{ID: "fixture", Version: "1"}}
			if st, e := s.SubmitSemantic(ctx, sub); e != nil || st.Error != quote {
				t.Fatal("missing valid explanation", e)
			}
			if archive {
				if _, e := s.Curate(ctx, contract.CurateRequest{Action: "remove", Targets: []contract.CurateTarget{{ID: a.ID, ExpectedRevision: 1}}}); e != nil {
					t.Fatal(e)
				}
			}
			probe := func(phase string, want bool) {
				r, err := s.ReadInformation(ctx, a.ID, contract.ReadOptions{IncludeArchived: archive})
				if err != nil {
					t.Fatal(err)
				}
				t.Log("archive", archive, phase, "exposed", r.Organization.Error == quote)
				if (r.Organization.Error == quote) != want {
					t.Error("incorrect reason ownership", phase)
				}
			}
			probe("before", true)
			op, e := db.Purge(ctx, contract.PurgeRequest{Action: "execute", Scope: "asset", Targets: []contract.PurgeTarget{{ID: b.ID, ExpectedRevision: 1}}})
			if e != nil {
				t.Fatal(e)
			}
			probe("barrier", false)
			if e = db.DrainMaintenance(ctx); e != nil {
				t.Fatal(e)
			}
			state, e := db.Purge(ctx, contract.PurgeRequest{Action: "status", OperationID: op.OperationID})
			if e != nil || state.State != "completed" {
				t.Fatal(state, e)
			}
			probe("completed", false)
			view, e := sql.Open("sqlite", filepath.Join(s.Scratch, "test.sqlite"))
			if e != nil {
				t.Fatal(e)
			}
			defer view.Close()
			var count int
			if e = view.QueryRow("SELECT count(*) FROM organization_execution WHERE last_block_reason=?", quote).Scan(&count); e != nil || count != 0 {
				t.Error("execution record retained quotation", count, e)
			}
		})
	}
}

func TestSemanticPassageSelectorAndUncertainState(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	body := "duplicate paragraph\nunique middle\nduplicate paragraph\n"
	makeWork := func(text string) semantics.Work {
		m, e := s.Create(ctx, contract.CreateInput{Content: text})
		if e != nil {
			t.Fatal(e)
		}
		ws, e := s.SemanticWorkFor(ctx, []string{m.ID})
		if e != nil || len(ws) != 1 {
			t.Fatal(e)
		}
		return ws[0]
	}
	w := makeWork(body)
	index := 2
	outside := 3
	sub := semantics.Submission{Schema: semantics.SubmissionSchema, WorkID: w.ID, AssetID: w.Asset.ID, Revision: w.Asset.Revision, Status: "complete", Capability: semantics.Capability{ID: "fixture", Version: "1"}, Analysis: semantics.Analysis{Summary: "middle", Organization: &semantics.Organization{Schema: semantics.OrganizationSchema, Units: []semantics.SemanticUnit{{ID: "paragraph", PassageStart: &index, PassageEnd: &outside}}, Links: []semantics.GroundedLink{}}}}
	if _, e := s.SubmitSemantic(ctx, sub); e == nil || !strings.Contains(e.Error(), "/analysis/organization/units/0") {
		t.Fatalf("missing actionable pointer: %v", e)
	}
	sub.Analysis.Organization.Units[0].PassageEnd = &index
	state, e := s.SubmitSemantic(ctx, sub)
	if e != nil || state.Status != "organized" {
		t.Fatal(state, e)
	}
	w = makeWork("uncertain material")
	sub = semantics.Submission{Schema: semantics.SubmissionSchema, WorkID: w.ID, AssetID: w.Asset.ID, Revision: w.Asset.Revision, Status: "uncertain", Uncertainty: "no grounded relation", Capability: semantics.Capability{ID: "fixture", Version: "1"}}
	state, e = s.SubmitSemantic(ctx, sub)
	if e != nil || state.Status != "local_vector_ready" || state.Error != sub.Uncertainty {
		t.Fatal(state, e)
	}
	jobs, e := s.SemanticWork(ctx, 20)
	if e != nil || len(jobs) != 0 {
		t.Fatal(len(jobs), e)
	}
	state, e = s.Organization(w.Asset.ID)
	if e != nil || state.Status != "local_vector_ready" || state.Error != sub.Uncertainty {
		t.Fatal(state, e)
	}
	if _, e = s.Maintain(ctx, true); e != nil {
		t.Fatal(e)
	}
	fresh, e := s.SemanticWorkFor(ctx, []string{w.Asset.ID})
	if e != nil || len(fresh) != 1 || fresh[0].ID == w.ID {
		t.Fatalf("new generation did not reissue the uncertain work: %d %v", len(fresh), e)
	}
}

func TestBackgroundVectorPublicationAtDeltaBoundary(t *testing.T) {
	for _, mode := range []string{"local", "semantic"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			path := filepath.Join(root, "delta.sqlite")
			budget, e := resourcebudget.NewWithBackground(20*resourcebudget.MiB, 4*resourcebudget.MiB, 3840*1024)
			if e != nil {
				t.Fatal(e)
			}
			store, e := boundedstore.Open(ctx, path, boundedstore.Options{Budget: budget, PauseMaintenance: true})
			if e != nil {
				t.Fatal(e)
			}
			defer store.Close()
			if e = store.PublishAccess(ctx, boundedstore.AccessHeader{System: "review", Revision: 1}, 0); e != nil {
				t.Fatal(e)
			}
			vec := embedding.HashForTesting{Dimensions: 512}
			gen, e := store.InitializeGeneration(ctx, vec.Space().ID)
			if e != nil {
				t.Fatal(e)
			}
			s := &StreamingAssets{Store: store, Embedder: vec, Budget: budget, Scratch: root, DiskBytes: 32 * resourcebudget.MiB}
			defer s.Close()
			seed, e := s.Create(ctx, contract.CreateInput{Content: "alpha sample vector source"})
			if e != nil {
				t.Fatal(e)
			}
			if e = s.DrainShortVectors(ctx); e != nil {
				t.Fatal(e)
			}
			head, e := store.CurrentOrganization(ctx, gen, seed.ID)
			if e != nil {
				t.Fatal(e)
			}
			target, e := s.Create(ctx, contract.CreateInput{Content: "omega target source"})
			if e != nil {
				t.Fatal(e)
			}
			db, e := sql.Open("sqlite", path)
			if e != nil {
				t.Fatal(e)
			}
			defer db.Close()
			tx, e := db.Begin()
			if e != nil {
				t.Fatal(e)
			}
			defer tx.Rollback()
			for n := 0; n < 991; n++ {
				id := fmt.Sprintf("sample-copy-%04d", n)
				payload := id + "-payload"
				commands := []struct {
					q    string
					args []any
				}{
					{`INSERT INTO payloads(id,operation,state,asset_id,source_epoch,content_bytes,details_bytes,digest) SELECT ?,operation,state,?,source_epoch,content_bytes,details_bytes,digest FROM payloads WHERE id=(SELECT payload FROM assets WHERE id=?)`, []any{payload, id, seed.ID}},
					{`INSERT INTO content_chunks SELECT ?,part,ordinal,bytes FROM content_chunks WHERE payload=(SELECT payload FROM assets WHERE id=?)`, []any{payload, seed.ID}},
					{`INSERT INTO assets SELECT ?,revision,created,updated,kind,?,lifecycle_state,retrieval_tier,archived_at,archive_op FROM assets WHERE id=?`, []any{id, payload, seed.ID}},
					{`INSERT INTO source_epochs SELECT ?,revision FROM source_epochs WHERE id=?`, []any{id, seed.ID}},
					{`INSERT INTO organizations(gen_id,asset,revision,source_epoch,snapshot,state,status,work_id,expected,pub_seq) SELECT gen_id,?,revision,source_epoch,snapshot,state,status,work_id,expected,pub_seq FROM organizations WHERE id=?`, []any{id, head.ID}},
					{`INSERT INTO organization_headers SELECT (SELECT id FROM organizations WHERE asset=?),data FROM organization_headers WHERE organization=?`, []any{id, head.ID}},
					{`INSERT INTO vectors SELECT (SELECT id FROM organizations WHERE asset=?),data,digest FROM vectors WHERE organization=?`, []any{id, head.ID}},
					{`INSERT INTO vector_delta VALUES((SELECT id FROM organizations WHERE asset=?),?)`, []any{id, vec.Space().ID}},
				}
				for _, c := range commands {
					if _, e = tx.Exec(c.q, c.args...); e != nil {
						t.Fatal(e)
					}
				}
			}
			if e = tx.Commit(); e != nil {
				t.Fatal(e)
			}
			var count int
			if e = db.QueryRow("SELECT count(*) FROM vector_delta").Scan(&count); e != nil || count != 992 {
				t.Fatal(count, e)
			}
			var issues int
			if e = db.QueryRow("SELECT count(*) FROM pragma_foreign_key_check").Scan(&issues); e != nil || issues != 0 {
				t.Fatal(issues, e)
			}

			deadline, cancel := context.WithTimeout(ctx, 10*time.Second*testenv.WatchdogScale)
			defer cancel()
			if mode == "local" {
				if e = s.DrainShortVectors(deadline); e != nil {
					t.Fatal(e)
				}
			} else {
				claim, e := s.OrganizationJobs(ctx, contract.OrganizationJobRequest{Action: "claim", AssetID: target.ID, RequestID: "delta"})
				if e != nil || claim.Claim == nil {
					t.Fatal(claim, e)
				}
				page, e := s.LeasedWorkPage(WithOrganizationWorker(deadline), *claim.Claim, 0)
				if e != nil || len(page.Passages) == 0 {
					t.Fatal(e)
				}
			}
			if e = db.QueryRow("SELECT count(*) FROM vector_blocks WHERE state='active'").Scan(&count); e != nil || count == 0 {
				t.Fatal("backlog was not packed", count, e)
			}
		})
	}
}

func TestDirectJobHandoff(t *testing.T) {
	for _, lease := range []bool{false, true} {
		ctx, k, _ := openAuthenticatedStreaming(t)
		a, e := k.Create(ctx, contract.CreateInput{Content: "independent work"})
		if e != nil {
			t.Fatal(e)
		}
		claim := func() string {
			j, err := k.OrganizationJobs(ctx, contract.OrganizationJobRequest{Action: "claim", AssetID: a.ID, RequestID: "guard"})
			if err != nil || j.Claim == nil {
				t.Fatal(err)
			}
			return j.Claim.Lease
		}
		tok := ""
		if lease {
			tok = claim()
		}
		in := fmt.Sprintf(`{"asset_ids":["%s"],"lease":"%s"}`, a.ID, tok)
		r, e := k.ExecuteStream(ctx, contract.StreamRequest{Operation: "ownward_semantic_work", Arguments: boundedstore.StringSource(in)})
		if e != nil {
			t.Fatal(e)
		}
		if e = r.Check(ctx); e != nil {
			t.Fatal(e)
		}
		if lease {
			if _, e = k.OrganizationJobs(ctx, contract.OrganizationJobRequest{Action: "release", AssetID: a.ID, Lease: tok}); e != nil {
				t.Fatal(e)
			}
		} else {
			_ = claim()
		}
		g, err := r.AcquireDelivery(ctx)
		t.Log("leased", lease, "accepted", g.OK, "err", err)
		if err == nil || g.OK {
			t.Error("superseded job was admitted")
		}
		if g.LeaseID != "" {
			_, _ = k.VerifyDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "release", LeaseID: g.LeaseID})
		}
		if e = r.Close(); e != nil {
			t.Fatal(e)
		}
	}
}

func TestUndeliveredPageAndReleasedCoverage(t *testing.T) {
	ctx, k, store := openAuthenticatedStreaming(t)
	item, e := k.Create(ctx, contract.CreateInput{Content: strings.Repeat("one synthetic paragraph. ", 4000)})
	if e != nil {
		t.Fatal(e)
	}
	id := item.ID
	job, e := k.OrganizationJobs(ctx, contract.OrganizationJobRequest{Action: "claim", RequestID: "coverage-owner", AssetID: id})
	if e != nil || job.Claim == nil {
		t.Fatal(e)
	}
	l := *job.Claim
	auth, e := store.BeginAccess(ctx, "", contract.MaintainPermission)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(map[string]any{"asset_ids": []string{id}, "lease": l.Lease})
	pending, e := k.ExecuteStream(ctx, contract.StreamRequest{Operation: "ownward_semantic_work", Arguments: boundedstore.StringSource(raw)})
	if e != nil {
		t.Fatal(e)
	}
	if e = k.cleanDeliveryMaterials(false); e != nil {
		t.Fatal(e)
	}
	if e = pending.Close(); e != nil {
		t.Fatal(e)
	}
	n, e := store.OrganizationPrefix(auth, id, l.Revision, l.Generation, l.Lease)
	if e != nil || n != 0 {
		t.Fatal(n, e)
	}
	for off := 0; ; {
		p, e := k.LeasedWorkPage(ctx, l, off)
		if e != nil {
			t.Fatal(e)
		}
		if p.TargetComplete {
			break
		}
		off = *p.NextPassageOffset
	}
	if _, e = k.OrganizationJobs(ctx, contract.OrganizationJobRequest{Action: "release", AssetID: id, Lease: l.Lease}); e != nil {
		t.Fatal(e)
	}
	w, e := k.SemanticWorkFor(ctx, []string{id})
	if e != nil || len(w) != 1 || w[0].TargetComplete || w[0].CoveredEndRune != w[0].PageEndRune {
		t.Fatal("released prefix leaked", e)
	}
	if _, e = k.SubmitSemantic(ctx, semantics.Submission{Schema: semantics.SubmissionSchema, WorkID: w[0].ID, AssetID: id, Revision: 1, Status: "complete", Capability: semantics.Capability{ID: "synthetic", Version: "1"}, Analysis: semantics.Analysis{Summary: "synthetic"}}); e == nil {
		t.Fatal("anonymous preview accepted as a full target")
	}
}

type countedQueries struct {
	embedding.HashForTesting
	calls int
}

func (m *countedQueries) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	m.calls++
	return m.HashForTesting.EmbedQuery(ctx, text)
}
func TestLongQuestionReusesOnlyFirstFourVectors(t *testing.T) {
	model := &countedQueries{HashForTesting: embedding.HashForTesting{Dimensions: 512}}
	s := &StreamingAssets{Embedder: model}
	q := querySelection{}
	for _, v := range []string{"who", "what", "when", "where", "why", "which"} {
		q.windows = append(q.windows, queryWindow{text: v})
	}
	var first [][]float32
	cached, err := s.sourceQueryVectors(context.Background(), q, nil, func(v []float32) { first = append(first, v) })
	if err != nil || len(cached) != 4 || model.calls != 6 {
		t.Fatal(len(cached), model.calls, err)
	}
	idx := 0
	_, err = s.sourceQueryVectors(context.Background(), q, cached, func(v []float32) {
		if idx >= len(first) || !slices.Equal(v, first[idx]) {
			t.Fatal("order or query changed")
		}
		idx++
	})
	if err != nil || idx != 6 || model.calls != 8 {
		t.Fatal(idx, model.calls, err)
	}
}
