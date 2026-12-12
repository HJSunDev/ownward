package core

import (
	"fmt"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
	"strings"
	"testing"
)

func TestFullLexicalEvidenceAcrossModelWindows(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	s.Embedder = nil
	word := strings.Repeat("abcdefgh", 100)
	for _, tc := range []struct{ q, body, want string }{
		{word, "preamble " + word + " applies.", word},
		{"甲乙", strings.Repeat("x", 317) + "甲乙结束。", "甲乙"},
		{"the", strings.Repeat("bay ", 79) + " thermostat inspected.", ""},
	} {
		m, err := s.Create(ctx, contract.CreateInput{Content: tc.body})
		if err != nil {
			t.Fatal(err)
		}
		q := contract.EvidenceSearchInput{SourceID: m.ID, Query: tc.q, Limit: 1}
		found := false
		for n := 0; ; n++ {
			if n > 32 {
				t.Fatal("no end to small source")
			}
			page, err := s.SearchEvidencePage(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			for _, ref := range page.Evidence {
				got, err := s.ReadEvidenceWithBasis(ctx, ref.ID)
				if err != nil || got.Basis == "" || got.SourceRevision != 1 {
					t.Fatal("invalid source evidence", err)
				}
				if tc.want == "" {
					t.Fatal("a clipped part became a whole-word hit")
				}
				if strings.Contains(got.Text, tc.want) {
					found = true
				}
			}
			if !page.Incomplete {
				break
			}
			if q.Cursor == page.NextCursor || page.NextCursor == "" {
				t.Fatal("no progress")
			}
			q.Cursor = page.NextCursor
		}
		if tc.want != "" && !found {
			t.Fatal("whole word missing from source evidence")
		}
	}
}

func TestDistinctObjectRangesInsideOneModelWindow(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	org := &semantics.Organization{Schema: semantics.OrganizationSchema}
	remaining := map[string]bool{}
	var parts []string
	for i := 0; i < 10; i++ {
		name := fmt.Sprintf("Name%02d", i)
		text := name + " holds a key."
		parts = append(parts, text)
		remaining[text] = true
		org.Units = append(org.Units, semantics.SemanticUnit{ID: fmt.Sprint("u", i), Statement: text, Selector: domain.TextSelector{Exact: text}, Mentions: []semantics.Mention{{ID: "holder", Name: name, Role: "custodian", Selector: domain.TextSelector{Exact: name}}}})
	}
	m, e := s.Create(ctx, contract.CreateInput{Content: strings.Join(parts, " ")})
	if e != nil {
		t.Fatal(e)
	}
	work, e := s.SemanticWorkFor(ctx, []string{m.ID})
	if e != nil || len(work) != 1 {
		t.Fatal(e)
	}
	_, e = s.SubmitSemantic(ctx, semantics.Submission{Schema: semantics.SubmissionSchema, Status: "complete", WorkID: work[0].ID, AssetID: m.ID, Revision: 1, Capability: semantics.Capability{ID: "fixture", Version: "1"}, Analysis: semantics.Analysis{Summary: "rooms", Organization: org}})
	if e != nil {
		t.Fatal(e)
	}
	s.Embedder = nil
	q := contract.EvidenceSearchInput{SourceID: m.ID, Query: "custodian", Limit: 2}
	for n := 0; ; n++ {
		if n > 12 {
			t.Fatal("native ranges did not finish")
		}
		page, e := s.SearchEvidencePage(ctx, q)
		if e != nil {
			t.Fatal(e)
		}
		for _, ref := range page.Evidence {
			item, e := s.ReadEvidenceWithBasis(ctx, ref.ID)
			if e != nil || item.Basis == "" || !remaining[item.Text] {
				t.Fatalf("unexpected native range %q: %v", item.Text, e)
			}
			delete(remaining, item.Text)
		}
		if !page.Incomplete {
			break
		}
		if q.Cursor == page.NextCursor || page.NextCursor == "" {
			t.Fatal("no native progress")
		}
		q.Cursor = page.NextCursor
	}
	if len(remaining) != 0 {
		t.Fatal("omitted native ranges", remaining)
	}
}

func TestKnownLexicalPassageBeyondFirstStripe(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	s.Embedder = nil
	body := strings.Repeat("padding\n", 4110) + "\nThe thermostat was repaired."
	m, err := s.Create(ctx, contract.CreateInput{Content: body})
	if err != nil {
		t.Fatal(err)
	}
	q := contract.EvidenceSearchInput{SourceID: m.ID, Query: "thermostat", Limit: 1}
	page, err := s.SearchEvidencePage(ctx, q)
	if err != nil || len(page.Evidence) != 1 {
		t.Fatal("known source position missing on first page", err)
	}
	got, err := s.ReadEvidenceWithBasis(ctx, page.Evidence[0].ID)
	if err != nil || got.Basis == "" || !strings.Contains(got.Text, "thermostat") {
		t.Fatal("wrong lexical source", err)
	}
	retry, err := s.SearchEvidencePage(ctx, q)
	if err != nil || len(retry.Evidence) != 1 || retry.Evidence[0].ID != page.Evidence[0].ID {
		t.Fatal("unstable first result", err)
	}
}

func TestUnrelatedQueryCannotSupplyEvidence(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	s.Embedder = nil
	asset, e := s.Create(ctx, contract.CreateInput{Content: strings.Repeat("x", 382) + "\n\nThe thermostat was repaired."})
	if e != nil {
		t.Fatal(e)
	}
	for i, q := range []string{"volcano", "thermostat", "volcano"} {
		got, e := s.SearchEvidencePage(ctx, contract.EvidenceSearchInput{SourceID: asset.ID, Query: q})
		if e != nil || (len(got.Evidence) > 0) != (i == 1) {
			t.Fatalf("query %q: %d references, %v", q, len(got.Evidence), e)
		}
	}
}
