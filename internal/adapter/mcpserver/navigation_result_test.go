package mcpserver

import (
	"encoding/json"
	"fmt"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
	"github.com/google/jsonschema-go/jsonschema"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestOversizeNavigationPreservesEveryReference(t *testing.T) {
	f := newStreamReplayFixture(t, streamTestVector{})
	ctx, s := f.ctx, f.service
	if _, err := f.store.InitializeGeneration(ctx, s.Embedder.Space().ID); err != nil {
		t.Fatal(err)
	}
	var schema *jsonschema.Resolved
	for tool, err := range f.session.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		if tool.Name != "ownward_navigate" {
			continue
		}
		raw, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var declared jsonschema.Schema
		if err = json.Unmarshal(raw, &declared); err != nil {
			t.Fatal(err)
		}
		schema, err = declared.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if schema == nil {
		t.Fatal("missing navigation tool")
	}
	readPage := func(args map[string]any) contract.NavigationResult {
		t.Helper()
		out := f.call("ownward_navigate", "", args)
		var page contract.NavigationResult
		f.decode(out, &page)
		if err := schema.Validate(out.StructuredContent); err != nil {
			t.Fatalf("public navigation schema: %v", err)
		}
		raw, err := json.Marshal(out.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(utf16.Encode([]rune(string(raw)))); n > 48000 {
			t.Fatalf("over budget: %d", n)
		}
		return page
	}
	var body strings.Builder
	org := &semantics.Organization{Schema: semantics.OrganizationSchema}
	for i := 0; i < 18; i++ {
		label := fmt.Sprintf("unit_%02d.", i)
		fmt.Fprintln(&body, label)
		u := semantics.SemanticUnit{ID: fmt.Sprintf("u%d", i), Statement: label, Selector: domain.TextSelector{Exact: label}}
		for j := 0; j < 16; j++ {
			label = fmt.Sprintf("context_%02d_%02d.", i, j)
			fmt.Fprintln(&body, label)
			fmt.Fprintln(&body, "unrelated text")
			u.Context = append(u.Context, domain.TextSelector{Exact: label})
		}
		org.Units = append(org.Units, u)
	}
	m, e := s.Create(ctx, contract.CreateInput{Content: body.String()})
	if e != nil {
		t.Fatal(e)
	}
	ep := func(i int) semantics.GraphEndpoint {
		return semantics.GraphEndpoint{AssetID: m.ID, UnitID: org.Units[i].ID}
	}
	link := semantics.GroundedLink{Type: "supports", Meaning: strings.Repeat("qualified statement ", 38) + "only when funded", Source: ep(0), Target: ep(1)}
	for i := 2; i < 18; i++ {
		link.Conditions = append(link.Conditions, ep(i))
	}
	org.Links = []semantics.GroundedLink{link}
	work, e := s.SemanticWorkFor(ctx, []string{m.ID})
	if e != nil || len(work) != 1 {
		t.Fatal(work, e)
	}
	sub := semantics.Submission{Schema: semantics.SubmissionSchema, Status: "complete", WorkID: work[0].ID, AssetID: m.ID, Revision: 1, Capability: semantics.Capability{ID: "fixture", Version: "1"}, Analysis: semantics.Analysis{Summary: "short", Organization: org}}
	if _, e = s.SubmitSemantic(ctx, sub); e != nil {
		t.Fatal(e)
	}
	target, e := s.Create(ctx, contract.CreateInput{Content: "linked document"})
	if e != nil {
		t.Fatal(e)
	}
	plain, e := s.Create(ctx, contract.CreateInput{Content: "source", Relations: []domain.ExplicitRelation{{Type: "supports", TargetID: target.ID}}})
	if e != nil {
		t.Fatal(e)
	}
	ordinary := readPage(map[string]any{"ids": []string{plain.ID}, "depth": 1, "limit": 1})
	if len(ordinary.Edges) != 1 || ordinary.Edges[0].Part != nil {
		t.Fatal("missing ordinary edge")
	}
	args := map[string]any{"ids": []string{m.ID}, "depth": 1, "limit": 1}
	seen := map[string]bool{}
	count := 0
	complete := false
	var firstCursor, partID, meaning string
	for n := 0; n < 12; n++ {
		page := readPage(args)
		for _, edge := range page.Edges {
			if edge.Part == nil || edge.Part.Index != count {
				t.Fatal("missing or misplaced edge part", edge.Part)
			}
			if count == 0 {
				partID = edge.Part.ID
			}
			if edge.Part.ID != partID {
				t.Fatal("different partial edge")
			}
			for _, f := range edge.Fields {
				switch f.Field {
				case "grounded.meaning":
					if json.Unmarshal(f.Value, &meaning) != nil {
						t.Fatal("meaning unreadable")
					}
				case "grounded.context":
					var ref domain.EvidenceReference
					if json.Unmarshal(f.Value, &ref) != nil || seen[ref.ID] {
						t.Fatal("missing or duplicate reference")
					}
					seen[ref.ID] = true
				}
			}
			count++
			complete = edge.Part.Complete
		}
		if !page.Incomplete {
			break
		}
		if n == 0 {
			firstCursor = page.Continuation
			if _, e = s.Create(ctx, contract.CreateInput{Content: "unrelated navigation activity"}); e != nil {
				t.Fatal(e)
			}
		}
		args = map[string]any{"continuation": page.Continuation}
	}
	if !complete || count < 2 || len(seen) != 288 || meaning != link.Meaning {
		t.Fatalf("parts=%d complete=%v references=%d meaning=%d", count, complete, len(seen), len(meaning))
	}
	replacement := "changed source"
	if _, e = s.Update(ctx, contract.UpdateInput{ID: m.ID, ExpectedRevision: 1, Content: &replacement}); e != nil {
		t.Fatal(e)
	}
	if out := f.call("ownward_navigate", "", map[string]any{"continuation": firstCursor}); !out.IsError {
		t.Fatal("old partial edge survived a source change")
	}
}
