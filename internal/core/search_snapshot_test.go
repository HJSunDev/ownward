package core

import (
	"fmt"
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
)

func TestArchivedBrowseResumesAfterUnrelatedWrite(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	const matches = 105
	expected := make(map[string]string)
	var targets []contract.CurateTarget
	for i := 0; i <= matches; i++ {
		value := "A"
		if i == matches {
			value = "B"
		}
		asset, err := s.Create(ctx, contract.CreateInput{Content: fmt.Sprintf("archive item %d", i), Contexts: []domain.Context{{Key: "project", Value: value}}})
		if err != nil {
			t.Fatal(err)
		}
		targets = append(targets, contract.CurateTarget{ID: asset.ID, ExpectedRevision: asset.Revision})
		if len(targets) == contract.MaxLifecycleTargets || i == matches {
			archived, err := s.Curate(ctx, contract.CurateRequest{Action: contract.CurateActionRemove, Targets: targets})
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range targets {
				expected[target.ID] = archived.ArchiveOp
			}
			targets = nil
		}
		if i == matches {
			delete(expected, asset.ID)
		}
	}
	q := contract.SearchInput{Scope: contract.LifecycleArchived, Contexts: []domain.Context{{Key: "project", Value: "A"}}, Limit: 19}
	for pageNumber := 0; len(expected) > 0; pageNumber++ {
		size := min(q.Limit, len(expected))
		page, err := s.SearchPage(ctx, q)
		if err != nil || len(page.Results) != size || page.ReturnedCount != size {
			t.Fatalf("page %d: expected %d items, got %d, %v", pageNumber, size, len(page.Results), err)
		}
		for _, hit := range page.Results {
			op, ok := expected[hit.ID]
			if !ok || hit.LifecycleState != contract.LifecycleArchived || hit.ArchiveOp != op || hit.Basis != "" || hit.UsableDirectly {
				t.Fatalf("incorrect archived locator: %+v", hit)
			}
			delete(expected, hit.ID)
		}
		if page.Incomplete != (len(expected) > 0) || (page.NextCursor != "") != page.Incomplete {
			t.Fatal("incorrect archive completion", pageNumber)
		}
		q.Cursor = page.NextCursor
		if pageNumber == 0 {
			if _, err = s.Create(ctx, contract.CreateInput{Content: "unrelated active write"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	q.Contexts = []domain.Context{{Key: "project", Value: "absent"}}
	q.Cursor = ""
	raw, err := streamValue[map[string]any](ctx, s, "ownward_search", map[string]any{"query": "", "scope": "archived", "contexts": q.Contexts})
	if err != nil || raw["returned_count"] != float64(0) {
		t.Fatal("empty result page count", raw["returned_count"], err)
	}

}
