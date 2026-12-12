package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/semantics"
	"strings"
	"testing"
)

type streamRecoveryVector struct {
	streamTestVector
	fail bool
}

func (v *streamRecoveryVector) EmbedDocuments(ctx context.Context, texts []string) ([][]float32, error) {
	if v.fail {
		return nil, errors.New("review: temporary local embedding failure")
	}
	return v.streamTestVector.EmbedDocuments(ctx, texts)
}
func streamRecoverySubmission(w semantics.Work) semantics.Submission {
	return semantics.Submission{Schema: semantics.SubmissionSchema, WorkID: w.ID, AssetID: w.Asset.ID, Revision: w.Asset.Revision, Capability: semantics.Capability{ID: "fixed-fixture", Version: "1"}, Status: semantics.SubmissionComplete, Analysis: semantics.Analysis{Summary: "Fixed source summary.", Organization: &semantics.Organization{Schema: semantics.OrganizationSchema, Units: []semantics.SemanticUnit{{ID: "whole"}}, Links: []semantics.GroundedLink{}}}}
}
func TestStreamingAcceptedResultNotRedispatched(t *testing.T) {
	vectors := &streamRecoveryVector{fail: true}
	f := newStreamReplayFixture(t, vectors)
	var created CreateOutput
	f.decode(f.call("ownward_create", "save", map[string]any{"content": strings.Repeat("long source. ", 40)}), &created)
	id := created.ID
	var work SemanticWorkOutput
	f.decode(f.call("ownward_semantic_work", "", map[string]any{"asset_ids": []string{id}}), &work)
	if len(work.Work) != 1 {
		t.Fatalf("initial work count %d", len(work.Work))
	}
	sub := streamRecoverySubmission(work.Work[0])
	var accepted SemanticSubmitOutput
	f.decode(f.call("ownward_semantic_submit", "submit", map[string]any{"submission": sub}), &accepted)
	if accepted.Organization.Status != "indexing" {
		t.Fatal("expected local-vector pending", accepted)
	}
	var queued SemanticWorkOutput
	f.decode(f.call("ownward_semantic_work", "", map[string]any{"limit": 20}), &queued)
	if len(queued.Work) != 0 {
		t.Fatalf("accepted result remains in AI queue: %d", len(queued.Work))
	}
	var after SemanticWorkOutput
	f.decode(f.call("ownward_semantic_work", "", map[string]any{"asset_ids": []string{id}}), &after)
	t.Logf("accepted status=%s; subsequent work count=%d", accepted.Organization.Status, len(after.Work))
	vectors.fail = false
	var recovered SemanticSubmitOutput
	f.decode(f.call("ownward_semantic_submit", "retry", map[string]any{"submission": sub}), &recovered)
	if recovered.Organization.Status != "organized" {
		t.Fatalf("saved-result recovery failed: %+v", recovered)
	}
	if len(after.Work) != 0 {
		t.Errorf("already accepted semantic result dispatched again; only local vector remains")
	}
}

func TestEdgeIdentityByPublisher(t *testing.T) {
	for _, mode := range []string{"dual", "different", "grounded", "conditions", "reverse"} {
		t.Run(mode, func(t *testing.T) {
			f := newStreamReplayFixture(t, streamTestVector{})
			var a, b CreateOutput
			f.decode(f.call("ownward_create", "b", map[string]any{"content": "Budget document."}), &b)
			f.decode(f.call("ownward_create", "a", map[string]any{"content": "Budget explanation."}), &a)
			for i, v := range []struct{ source, target, dir string }{{a.ID, b.ID, "outgoing"}, {b.ID, a.ID, "incoming"}} {
				var work SemanticWorkOutput
				f.decode(f.call("ownward_semantic_work", "", map[string]any{"asset_ids": []string{v.source}}), &work)
				if len(work.Work) != 1 {
					t.Fatal(len(work.Work))
				}
				sub := streamRecoverySubmission(work.Work[0])
				rel := semantics.Relation{Type: "supports", TargetID: v.target, TargetRevision: 1, Confidence: 1, Direction: v.dir, Evidence: "Budget evidence."}
				if mode == "different" && i == 1 {
					rel.Evidence = "Budget other evidence."
				}
				sub.Analysis.Relations = []semantics.Relation{rel}
				if mode == "grounded" || mode == "conditions" {
					sub.Analysis.Relations = nil
					link := semantics.GroundedLink{Source: semantics.GraphEndpoint{AssetID: a.ID}, Target: semantics.GraphEndpoint{AssetID: b.ID}, Type: "supports", Meaning: "Budget evidence."}
					if mode == "conditions" && i == 1 {
						link.Conditions = []semantics.GraphEndpoint{{AssetID: b.ID}}
					}
					sub.Analysis.Organization.Links = []semantics.GroundedLink{link}
				}
				if mode == "reverse" && i == 1 {
					sub.Analysis.Relations[0].Direction = "outgoing"
				}
				var accepted SemanticSubmitOutput
				f.decode(f.call("ownward_semantic_submit", fmt.Sprintf("submit%d", i), map[string]any{"submission": sub}), &accepted)
				if accepted.Organization.Status != "organized" {
					t.Fatal(accepted.Organization)
				}
			}
			for _, root := range []string{a.ID, b.ID} {
				for _, limit := range []int{1, 50} {
					args := map[string]any{"ids": []string{root}, "limit": limit}
					count := 0
					for n := 0; n < 5; n++ {
						var page NavigateOutput
						f.decode(f.call("ownward_navigate", "", args), &page)
						count += len(page.Edges)
						if !page.Incomplete {
							break
						}
						if n == 4 || page.Continuation == "" {
							t.Fatal("navigation did not finish")
						}
						args = map[string]any{"continuation": page.Continuation}
					}
					want := 1
					if mode == "different" || mode == "conditions" || mode == "reverse" {
						want = 2
					}
					if count != want {
						t.Errorf("limit=%d got %d want %d", limit, count, want)
					}
				}
			}
		})
	}
}
func TestStreamingExplicitRelationWinsIncomingInference(t *testing.T) {
	f := newStreamReplayFixture(t, streamTestVector{})
	var b CreateOutput
	f.decode(f.call("ownward_create", "b", map[string]any{"content": "Budget document."}), &b)
	var a CreateOutput
	f.decode(f.call("ownward_create", "a", map[string]any{"content": "Budget explanation.", "explicit_relations": []domain.ExplicitRelation{{Type: "supports", TargetID: b.ID}}}), &a)
	id := a.ID
	var works SemanticWorkOutput
	f.decode(f.call("ownward_semantic_work", "", map[string]any{"asset_ids": []string{id}}), &works)
	if len(works.Work) != 1 {
		t.Fatalf("work count %d", len(works.Work))
	}
	sub := streamRecoverySubmission(works.Work[0])
	sub.Analysis.Relations = []semantics.Relation{{Type: "contradicts", TargetID: b.ID, TargetRevision: 1, Confidence: 1, Direction: "incoming", Evidence: "Budget evidence."}}
	var accepted SemanticSubmitOutput
	f.decode(f.call("ownward_semantic_submit", "submit", map[string]any{"submission": sub}), &accepted)
	var nav NavigateOutput
	f.decode(f.call("ownward_navigate", "", map[string]any{"ids": []string{id}}), &nav)
	t.Logf("navigation edges=%+v", nav.Edges)
	for _, edge := range nav.Edges {
		if edge.Type == "contradicts" {
			t.Errorf("incoming inference overrides explicit target priority: %+v", edge)
		}
	}
}
