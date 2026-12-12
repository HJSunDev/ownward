package core

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
)

func TestPatchCoverageAndRelationCarry(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	in := contract.CreateInput{Content: "原始限定语保留。", Relations: []domain.ExplicitRelation{{Type: "qualifies", TargetID: "$self", Selector: &domain.TextSelector{Exact: "限定语"}}}}
	m, e := s.Create(ctx, in)
	if e != nil {
		t.Fatal(e)
	}
	if m.Basis == "" || len(m.Clarifications) != 1 || !m.Clarifications[0].Covered {
		t.Fatalf("full submission: %+v", m)
	}
	a, b := int64(0), int64(0)
	change := contract.UpdateInput{ID: m.ID, ExpectedRevision: 1, ClientOperationID: "insert-heading", Patches: []contract.TextPatch{{StartRune: &a, EndRune: &b, Replacement: "序："}}}
	u, e := s.Update(ctx, change)
	if e != nil {
		t.Fatal(e)
	}
	if u.Basis == "" || len(u.Clarifications) != 1 || u.Clarifications[0].Covered {
		t.Fatal("patch did not distinguish carried correction", u)
	}
	replay, e := s.Update(ctx, change)
	if e != nil || replay.Revision != u.Revision || replay.Basis != u.Basis {
		t.Fatal(replay, e)
	}
	current, e := s.Read(ctx, m.ID)
	if e != nil || current.Content != "序：原始限定语保留。" {
		t.Fatal(current, e)
	}
	check, e := s.ReadEvidenceWithBasis(ctx, u.Clarifications[0].Evidence.ID)
	if e != nil || check.Text != "限定语" || check.StartRune != 4 {
		t.Fatal(check, e)
	}
	next := []domain.Context{{Key: "project", Value: "A"}}
	if _, e = s.Update(ctx, contract.UpdateInput{ID: m.ID, ExpectedRevision: 2, Contexts: &next}); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Update(ctx, contract.UpdateInput{ID: m.ID, ExpectedRevision: 3, Patches: []contract.TextPatch{{Selector: &domain.TextSelector{Exact: "限定语"}, Replacement: "说明"}}}); e == nil {
		t.Fatal("overlapping carried relationship accepted")
	}
}

func TestReadCoordinatesAcrossChunkBoundary(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	body := strings.Repeat("a", 65535) + "🍀\x00中"
	m, e := s.Create(ctx, contract.CreateInput{Content: body})
	if e != nil {
		t.Fatal(e)
	}
	next := "当前内容"
	if _, e = s.Update(ctx, contract.UpdateInput{ID: m.ID, ExpectedRevision: 1, Content: &next, KeepOriginal: true}); e != nil {
		t.Fatal(e)
	}
	zero := 0
	metadata, e := s.ReadInformation(ctx, m.ID, contract.ReadOptions{VersionTarget: "original", MaxRunes: &zero})
	if e != nil || metadata.TotalRunes != int64(utf8.RuneCountInString(body)) || metadata.Original == nil || metadata.Basis != "" || metadata.Content != "" || metadata.HasMore {
		t.Fatal(metadata, e)
	}
	offset := int64(65534)
	window := 4
	got, e := s.ReadInformation(ctx, m.ID, contract.ReadOptions{VersionTarget: "original", OffsetRunes: &offset, MaxRunes: &window})
	if e != nil || got.Content != "a🍀\x00中" || got.Basis != "" || got.Revision != 1 || got.HasMore {
		t.Fatal(got, e)
	}
	outside := int64(99)
	got, e = s.ReadInformation(ctx, m.ID, contract.ReadOptions{OffsetRunes: &outside})
	if e != nil || got.ReturnedRunes != 0 || got.Basis != "" {
		t.Fatal(got, e)
	}
}

func TestMixedPatchBatchResolvesOneSourceRevision(t *testing.T) {
	ctx, s, _ := openAuthenticatedStreaming(t)
	padding := strings.Repeat("x", 65530)
	body := padding + "前🍀目标甲后｜前🍀目标乙后｜短｜终"
	m, e := s.Create(ctx, contract.CreateInput{Content: body})
	if e != nil {
		t.Fatal(e)
	}
	start, end := int64(1), int64(2)
	change := contract.UpdateInput{ID: m.ID, ExpectedRevision: 1, Patches: []contract.TextPatch{
		{Selector: &domain.TextSelector{Exact: "🍀目标", Prefix: "前", Suffix: "乙后"}, Replacement: "B"},
		{StartRune: &start, EndRune: &end, Replacement: "R"},
		{Selector: &domain.TextSelector{Exact: "短"}, Replacement: ""},
		{Selector: &domain.TextSelector{Exact: "🍀目标", Suffix: "甲后"}, Replacement: "A"},
	}}
	if _, e = s.Update(ctx, change); e != nil {
		t.Fatal(e)
	}
	got, e := s.Read(ctx, m.ID)
	if e != nil || got.Content != "xR"+padding[2:]+"前A甲后｜前B乙后｜｜终" {
		t.Fatalf("mixed batch damaged source: %v", e)
	}
	change.ExpectedRevision = 2
	change.Patches = []contract.TextPatch{{Selector: &domain.TextSelector{Exact: "后"}, Replacement: "?"}}
	if _, e = s.Update(ctx, change); e == nil {
		t.Fatal("ambiguous selector accepted")
	}
}
