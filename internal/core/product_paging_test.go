package core

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/derived"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
)

func TestProductMetadataFragmentsAndEvidenceBudget(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	body := strings.Repeat("雪\x00🍀", 10000)
	source := domain.Source{Actor: "fixture", Ref: strings.Repeat("很长的定位🍀<&>", 14000)}
	m, e := s.Create(ctx, contract.CreateInput{Content: body, Source: source})
	if e != nil {
		t.Fatal(e)
	}
	zero := 0
	opts := contract.ReadOptions{MaxRunes: &zero}
	var all strings.Builder
	pages := 0
	for {
		r, e := s.ReadInformation(ctx, m.ID, opts)
		if e != nil {
			t.Fatal(e)
		}
		raw, _ := json.Marshal(r)
		if hostVisibleUnits(string(raw)) > 64000 || r.Content != "" || r.Basis != "" {
			t.Fatal("bad metadata-only envelope")
		}
		for _, f := range r.Fragments {
			if f.Field == "source" {
				if int64(utf8.RuneCountInString(all.String())) != f.Offset {
					t.Fatal("fragment gap")
				}
				all.WriteString(f.Text)
			}
		}
		pages++
		if !r.HasMore {
			break
		}
		if r.Continuation == "" || pages > 40 {
			t.Fatal("metadata did not advance")
		}
		if pages == 1 {
			if _, e = s.Create(ctx, contract.CreateInput{Content: "unrelated"}); e != nil {
				t.Fatal(e)
			}
		}
		opts = contract.ReadOptions{Continuation: r.Continuation}
	}
	var reconstructed domain.Source
	if pages < 2 || json.Unmarshal([]byte(all.String()), &reconstructed) != nil || reconstructed != source {
		t.Fatal("source metadata not recoverable")
	}
	d := sha256.Sum256([]byte(body))
	ref, e := derived.StreamEvidenceReference(m.ID, 1, 0, utf8.RuneCountInString(body), 0, len(body), hex.EncodeToString(d[:]))
	if e != nil {
		t.Fatal(e)
	}
	out, e := streamValue[contract.EvidenceReadPage](ctx, s, "ownward_evidence_read", contract.EvidenceReadInput{IDs: []string{ref.ID, "stale", ref.ID}})
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(out)
	if hostVisibleUnits(string(raw)) > 48000 || len(out.Items) == 0 || !out.Items[0].Truncated || out.Items[0].Basis == "" || !out.Incomplete || len(out.OmittedIDs) == 0 {
		t.Fatalf("batch budget/progress: %d items=%d omitted=%d", hostVisibleUnits(string(raw)), len(out.Items), len(out.OmittedIDs))
	}
	b, e := decodeInformationBasis(out.Items[0].Basis)
	if e != nil || b.End != out.Items[0].EndRune || b.End != utf8.RuneCountInString(out.Items[0].Text) {
		t.Fatal("basis exceeds verified text", b, e)
	}
}

func TestNavigationReplaysOnlyRequestedLargeFilter(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	target, e := s.Create(ctx, contract.CreateInput{Content: "target"})
	if e != nil {
		t.Fatal(e)
	}
	var types []string
	var links []domain.ExplicitRelation
	for i := 0; i < 58; i++ {
		var label strings.Builder
		for j := 0; label.Len() < 1000; j++ {
			d := sha256.Sum256([]byte(fmt.Sprintf("filter %d %d", i, j)))
			label.WriteString(base64.RawURLEncoding.EncodeToString(d[:]))
		}
		v := label.String()[:1000]
		types = append(types, v)
		links = append(links, domain.ExplicitRelation{TargetID: target.ID, Type: v})
	}
	src, e := s.Create(ctx, contract.CreateInput{Content: "origin", Relations: links})
	if e != nil {
		t.Fatal(e)
	}
	for _, n := range []int{48, 58} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			types := types[:n]
			call := func(args map[string]any) (contract.NavigationResult, error) {
				return streamValue[contract.NavigationResult](ctx, s, "ownward_navigate", args)
			}
			first, e := call(map[string]any{"ids": []string{src.ID}, "relation_types": types, "limit": 1})
			if e != nil {
				t.Fatal(e)
			}
			if len(first.Edges) != 1 || len(first.ResumeRequires) != 1 || first.ResumeRequires[0] != "relation_types" || first.Continuation == "" {
				t.Fatalf("missing resume contract: %+v", first)
			}
			for _, args := range []map[string]any{{"continuation": first.Continuation}, {"continuation": first.Continuation, "relation_types": []string{"different"}}} {
				if _, e = call(args); e == nil {
					t.Fatal("resumed without original filter")
				}
			}
			next, e := call(map[string]any{"continuation": first.Continuation, "relation_types": types})
			if e != nil || len(next.Edges) != 1 || next.Edges[0].Type == first.Edges[0].Type {
				t.Fatal(next, e)
			}
			wire, _ := json.Marshal(first)
			if hostVisibleUnits(string(wire)) > 48000 {
				t.Fatal("filter filled output")
			}
		})
	}
}

func TestEvidenceExpansionRechecksSourceRevision(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	body := "A distinct source statement."
	asset, e := s.Create(ctx, contract.CreateInput{Content: body})
	if e != nil {
		t.Fatal(e)
	}
	d := sha256.Sum256([]byte(body))
	ref, e := derived.StreamEvidenceReference(asset.ID, 1, 0, len(body), 0, len(body), hex.EncodeToString(d[:]))
	if e != nil {
		t.Fatal(e)
	}
	var correction strings.Builder
	var rels []domain.ExplicitRelation
	for i := 0; i < 80; i++ {
		clause := fmt.Sprintf("condition-%03d.", i)
		correction.WriteString(clause + " ")
		rels = append(rels, domain.ExplicitRelation{Type: "qualifies", TargetID: asset.ID, Selector: &domain.TextSelector{Exact: clause}})
	}
	if _, e = s.Create(ctx, contract.CreateInput{Content: correction.String(), Relations: rels}); e != nil {
		t.Fatal(e)
	}
	got, e := s.ReadEvidenceWithBasis(ctx, ref.ID)
	if e != nil || !got.HasUnshownClarifications || got.Basis != "" || got.SourceRevision != 1 {
		t.Fatal("unshown corrections must withhold basis", e)
	}
	next := "Inserted explanation. " + body
	if _, e = s.Update(ctx, contract.UpdateInput{ID: asset.ID, ExpectedRevision: 1, Content: &next}); e != nil {
		t.Fatal(e)
	}
	limit := len(body)
	now, e := s.ReadInformation(ctx, asset.ID, contract.ReadOptions{MaxRunes: &limit})
	if e != nil || now.Revision == got.SourceRevision || now.Content == got.Text {
		t.Fatal("revision difference is not visible to caller", now.Revision, e)
	}
	if _, e = s.ReadEvidenceWithBasis(ctx, ref.ID); e == nil {
		t.Fatal("old locator still accepted after source edit")
	}
}

func TestNavigationMeaningResumesAtItsSignedOffset(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	asset, e := s.Create(ctx, contract.CreateInput{Content: "First fact.\nSecond fact."})
	if e != nil {
		t.Fatal(e)
	}
	ep := func(id string) semantics.GraphEndpoint { return semantics.GraphEndpoint{AssetID: asset.ID, UnitID: id} }
	meaning := strings.Repeat("长说明<包含条件>🍀。", 12000) + "只有最终限定有效。"
	org := &semantics.Organization{Schema: semantics.OrganizationSchema,
		Units: []semantics.SemanticUnit{
			{ID: "first", Statement: "First fact.", Selector: domain.TextSelector{Exact: "First fact."}},
			{ID: "second", Statement: "Second fact.", Selector: domain.TextSelector{Exact: "Second fact."}},
		},
		Links: []semantics.GroundedLink{{Source: ep("first"), Target: ep("second"), Type: "supports", Meaning: meaning}},
	}
	work, e := s.SemanticWorkFor(ctx, []string{asset.ID})
	if e != nil || len(work) != 1 {
		t.Fatal(e)
	}
	_, e = s.SubmitSemantic(ctx, semantics.Submission{Schema: semantics.SubmissionSchema, Status: "complete", WorkID: work[0].ID, AssetID: asset.ID, Revision: 1, Capability: semantics.Capability{ID: "fixture", Version: "1"}, Analysis: semantics.Analysis{Summary: "two facts", Organization: org}})
	if e != nil {
		t.Fatal(e)
	}
	ids := []string{asset.ID}
	var encoded strings.Builder
	var offset int64
	pages := 0
	for ; pages < 32; pages++ {
		page, err := s.Navigate(ctx, ids, nil, 1, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, edge := range page.Edges {
			for _, field := range edge.Fields {
				if field.Field != "grounded.meaning" {
					continue
				}
				f := field.Fragment
				if f == nil || f.Offset != offset {
					t.Fatalf("meaning gap at %d", offset)
				}
				encoded.WriteString(f.Text)
				offset += int64(utf8.RuneCountInString(f.Text))
			}
		}
		if !page.Incomplete {
			break
		}
		ids = []string{page.Continuation}
	}
	var result string
	if err := json.Unmarshal([]byte(encoded.String()), &result); err != nil || result != meaning || pages < 3 {
		t.Fatalf("large meaning incomplete after %d pages: %v", pages+1, err)
	}
	t.Logf("complete long meaning: %d source bytes, %d navigation pages", len(meaning), pages+1)
}

func TestNavigationSharedEdgesAcrossRootsAndPages(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	create := func(text string, refs ...string) string {
		var rels []domain.ExplicitRelation
		for _, v := range refs {
			rels = append(rels, domain.ExplicitRelation{Type: "supports", TargetID: v})
		}
		got, e := s.Create(ctx, contract.CreateInput{Content: text, Relations: rels})
		if e != nil {
			t.Fatal(e)
		}
		return got.ID
	}
	d := create("d")
	c := create("c", d)
	b := create("b", c, d, c)
	a := create("a", b, c)
	for _, root := range [][]string{{a}, {b, a}, {a, b, c}} {
		for _, limit := range []int{1, 50} {
			ids := root
			seen := map[[2]string]bool{}
			for n := 0; n < 8; n++ {
				page, e := s.Navigate(ctx, ids, nil, 2, limit)
				if e != nil {
					t.Fatal(e)
				}
				for _, edge := range page.Edges {
					pair := [2]string{edge.SourceID, edge.TargetID}
					if seen[pair] {
						t.Fatalf("repeated %v roots=%v", pair, root)
					}
					seen[pair] = true
				}
				if !page.Incomplete {
					break
				}
				ids = []string{page.Continuation}
			}
			if len(seen) != 5 {
				t.Fatalf("roots=%v limit=%d saw %v", root, limit, seen)
			}
		}
	}
}

func TestReturnedMaterials(t *testing.T) {
	for _, tool := range []string{"ownward_search", "ownward_evidence_read"} {
		t.Run(tool, func(t *testing.T) {
			ctx, k, _ := openAuthenticatedStreaming(t)
			k.Embedder = nil
			var ids, refs []string
			for _, text := range []string{"atlas atlas atlas", "atlas appendix"} {
				if tool == "ownward_evidence_read" {
					text += strings.Repeat(" large", 4980)
				}
				o, e := k.Create(ctx, contract.CreateInput{Content: text})
				if e != nil {
					t.Fatal(e)
				}
				ids = append(ids, o.ID)
				hash := sha256.Sum256([]byte(text))
				ref, e := derived.StreamEvidenceReference(o.ID, 1, 0, len(text), 0, len(text), fmt.Sprintf("%x", hash))
				if e != nil {
					t.Fatal(e)
				}
				refs = append(refs, ref.ID)
			}
			in := []byte(`{"query":"atlas","limit":1}`)
			if tool == "ownward_evidence_read" {
				in, _ = json.Marshal(map[string]any{"ids": refs})
			}
			res, e := k.ExecuteStream(ctx, contract.StreamRequest{Operation: tool, Arguments: boundedstore.StringSource(in)})
			if e != nil {
				t.Fatal(e)
			}
			defer res.Close()
			r, e := res.Value.Open(ctx)
			if e != nil {
				t.Fatal(e)
			}
			var out struct {
				Results []struct{ ID string }
				Items   []contract.EvidenceRead
				Omitted []string `json:"omitted_ids"`
			}
			e = json.NewDecoder(r).Decode(&out)
			r.Close()
			if e != nil {
				t.Fatal(e)
			}
			if tool == "ownward_search" {
				if len(out.Results) != 1 {
					t.Fatal("bad count")
				}
				if out.Results[0].ID == ids[1] {
					ids[0], ids[1] = ids[1], ids[0]
				}
			} else if len(out.Items) != 1 || out.Items[0].SourceID != ids[0] || len(out.Omitted) != 1 {
				t.Fatalf("items=%d omitted=%d", len(out.Items), len(out.Omitted))
			}
			reg, e := res.AcquireDelivery(ctx)
			if e != nil {
				t.Fatal(e)
			}

			change := func(id string) {
				v := "unrelated content"
				if _, e = k.Update(ctx, contract.UpdateInput{ID: id, ExpectedRevision: 1, Content: &v}); e != nil {
					t.Fatal(e)
				}
			}
			check := func(phase string, changed bool) {
				ck := res.Check(ctx)
				_, rv := k.VerifyDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "reverify", LeaseID: reg.LeaseID})
				if (ck != nil) != changed || (rv != nil) != changed {
					t.Errorf("%s: check=%v reverify=%v", phase, ck, rv)
				}
			}
			check("before", false)
			change(ids[1])
			check("omitted", false)
			change(ids[0])
			check("shown", true)
			_, _ = k.VerifyDeliveryLease(ctx, contract.DeliveryLeaseRequest{Action: "release", LeaseID: reg.LeaseID})
		})
	}
}

func TestMixedSelfNote(t *testing.T) {
	ctx, k, _ := openAuthenticatedStreaming(t)
	k.Embedder = nil
	a, e := k.Create(ctx, contract.CreateInput{Content: "budget meeting note", Relations: []domain.ExplicitRelation{{Type: "qualifies", TargetID: "$self", Selector: &domain.TextSelector{Exact: "note"}}}})
	if e != nil {
		t.Fatal(e)
	}
	verify := func(direct bool) {
		p, e := k.SearchPage(ctx, contract.SearchInput{Query: a.ID, Limit: 1})
		if e != nil || len(p.Results) != 1 {
			t.Fatal(e)
		}
		h := p.Results[0]
		if len(h.Clarifications) == 0 {
			t.Fatal("missing clarification")
		}
		if h.UsableDirectly != direct {
			t.Error("unexpected eligibility")
		}
		for _, n := range h.Clarifications {
			if n.Covered != (n.SourceID == a.ID && direct) {
				t.Error("coverage without corresponding body")
			}
		}
	}
	verify(true)
	_, e = k.Create(ctx, contract.CreateInput{Content: "external", Relations: []domain.ExplicitRelation{{Type: "qualifies", TargetID: a.ID}}})
	if e != nil {
		t.Fatal(e)
	}
	verify(false)
}

func TestNavigationSecondPageTracksPathAndSkipsUnshownRoot(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	s.Embedder = nil
	create := func(text string, targets ...string) string {
		t.Helper()
		var links []domain.ExplicitRelation
		for _, id := range targets {
			links = append(links, domain.ExplicitRelation{TargetID: id, Type: "supports"})
		}
		item, err := s.Create(ctx, contract.CreateInput{Content: text, Relations: links})
		if err != nil {
			t.Fatal(err)
		}
		return item.ID
	}
	d, c := create("other root"), create("end")
	b := create("middle", d, c)
	a := create("start", b)
	first, err := s.Navigate(ctx, []string{a, d}, nil, 2, 1)
	if err != nil || !first.Incomplete {
		t.Fatal(first, err)
	}
	in, _ := json.Marshal(map[string]string{"continuation": first.Continuation})
	next, err := s.ExecuteStream(ctx, contract.StreamRequest{Operation: "ownward_navigate", Arguments: boundedstore.StringSource(in)})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	replacement := "changed"
	if _, err = s.Update(ctx, contract.UpdateInput{ID: d, ExpectedRevision: 1, Content: &replacement}); err != nil {
		t.Fatal(err)
	}
	if err = next.Check(ctx); err != nil {
		t.Fatal("skipped neighbor invalidated the page", err)
	}
	noLinks := []domain.ExplicitRelation{}
	if _, err = s.Update(ctx, contract.UpdateInput{ID: a, ExpectedRevision: 1, Relations: &noLinks}); err != nil {
		t.Fatal(err)
	}
	if next.Check(ctx) == nil {
		t.Fatal("removed path remained usable")
	}
}

func TestNavigationSelectorIdentityIsIndependentOfPageSize(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	target, err := s.Create(ctx, contract.CreateInput{Content: "draft"})
	if err != nil {
		t.Fatal(err)
	}
	link := func(exact string) domain.ExplicitRelation {
		return domain.ExplicitRelation{Type: "qualifies", TargetID: target.ID, Selector: &domain.TextSelector{Exact: exact}}
	}
	src, err := s.Create(ctx, contract.CreateInput{Content: "first then second", Relations: []domain.ExplicitRelation{link("first"), link("second"), link("first")}})
	if err != nil {
		t.Fatal(err)
	}
	var want string
	for _, root := range []string{src.ID, target.ID} {
		for _, limit := range []int{1, 50} {
			ids := []string{root}
			var spans []string
			for i := 0; i < 4; i++ {
				page, err := s.Navigate(ctx, ids, []string{"qualifies"}, 1, limit)
				if err != nil {
					t.Fatal(err)
				}
				for _, edge := range page.Edges {
					spans = append(spans, edge.Evidence)
				}
				if !page.Incomplete {
					break
				}
				ids = []string{page.Continuation}
			}
			if len(spans) != 2 || spans[0] == spans[1] || spans[0] == "" || spans[1] == "" {
				t.Fatalf("limit=%d spans=%v", limit, spans)
			}
			if got := strings.Join(spans, "|"); want == "" {
				want = got
			} else if want != got {
				t.Fatalf("page dependent %q != %q", got, want)
			}
		}
	}
}

func TestQuietMatchesAndFoldedContexts(t *testing.T) {
	ctx, s, db := openAuthenticatedStreaming(t)
	s.Embedder = nil
	topic := []domain.Context{{Key: "Σ", Value: "甲"}, {Key: "ς", Value: "甲"}, {Key: "σ", Value: "乙"}}
	a, err := s.Create(ctx, contract.CreateInput{Content: "fixture fixture fixture isotope", Contexts: topic})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Create(ctx, contract.CreateInput{Content: "fixture paper reference other general purpose"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Curate(ctx, contract.CurateRequest{Action: "quiet", Targets: []contract.CurateTarget{{ID: a.ID, ExpectedRevision: 1}}}); err != nil {
		t.Fatal(err)
	}
	first := func(query string, contexts []domain.Context, want string) {
		t.Helper()
		page, err := s.SearchPage(ctx, contract.SearchInput{Query: query, Contexts: contexts, Limit: 1})
		if err != nil || len(page.Results) != 1 || page.Results[0].ID != want {
			t.Fatalf("%s %#v: %+v, %v", query, contexts, page, err)
		}
	}
	first("fixture", nil, b.ID)
	first("fixture isotope", nil, a.ID)
	first(a.ID, nil, a.ID)
	first("fixture", []domain.Context{{Key: "ς", Value: "乙"}}, a.ID)
	first("fixture", []domain.Context{{Key: "ς", Value: "丙"}}, b.ID)
	first("fixture", []domain.Context{{Key: "undeclared", Value: "乙"}}, b.ID)
	if allowed, e := db.InferredContextAllowed(ctx, a.ID, "ς", "丙"); e != nil || allowed {
		t.Fatal("conflicting inferred context accepted", e)
	}
	info, e := s.ReadInformation(ctx, a.ID)
	if e != nil || len(info.Contexts) != 2 {
		t.Fatal(info.Contexts, e)
	}
	if _, err = s.Curate(ctx, contract.CurateRequest{Action: "normal", Targets: []contract.CurateTarget{{ID: a.ID, ExpectedRevision: 1}}}); err != nil {
		t.Fatal(err)
	}
	first("fixture", nil, a.ID)
}

func TestTypedMutationChecksDeclaredDigest(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	bad := contract.WithOperation(ctx, contract.OperationIdentity{ID: "claimed", Kind: "ownward_create", Digest: "unexpected"})
	if _, e := s.Create(bad, contract.CreateInput{Content: "never published"}); e == nil || !strings.Contains(e.Error(), "真实参数") {
		t.Fatal(e)
	}
	if _, e := s.Create(ctx, contract.CreateInput{ClientOperationID: "claimed", Content: "accepted"}); e != nil {
		t.Fatal(e)
	}
}
