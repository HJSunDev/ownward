package embedding

import "testing"

func TestSpaceEquivalenceRegistry(t *testing.T) {
	oldSpace := "emb_79f072bf21c0c0f5226fa4fe6f1946a5"
	newSpace := "emb_3ea351940b656cd8366a5581c2758852"

	if !CompatibleSpace(oldSpace, oldSpace) {
		t.Fatal("same space must be compatible")
	}
	if CompatibleSpace("", newSpace) || CompatibleSpace(oldSpace, "") {
		t.Fatal("empty space must never be compatible")
	}
	if !CompatibleSpace(oldSpace, newSpace) {
		t.Fatal("verified runtime equivalence must be compatible")
	}
	eq, ok := LookupEquivalence(oldSpace, newSpace)
	if !ok || eq.Dimensions != 512 || eq.Basis == "" {
		t.Fatalf("unexpected equivalence entry: %+v (ok=%v)", eq, ok)
	}
	if !BidirectionalCompatibleSpace(oldSpace, newSpace) || !BidirectionalCompatibleSpace(newSpace, oldSpace) {
		t.Fatal("verified bidirectional equivalence must support both directions")
	}
	if CompatibleSpace(oldSpace, "emb_unverified_other_space_12345678") {
		t.Fatal("unverified space must not be treated as compatible")
	}
	if len(VerifiedEquivalences()) == 0 {
		t.Fatal("expected at least one verified equivalence")
	}
}
