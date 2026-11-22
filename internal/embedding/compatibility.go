package embedding

// SpaceEquivalence declares a verified representation-equivalence relation
// between two sealed vector spaces produced by distinct runtime artifacts.
// Equivalence is never inferred from dimensions or file names alone.
type SpaceEquivalence struct {
	Source        string
	Target        string
	Dimensions    int
	Bidirectional bool
	Basis         string
}

var verifiedSpaceEquivalences = []SpaceEquivalence{
	{
		Source:        "emb_79f072bf21c0c0f5226fa4fe6f1946a5",
		Target:        "emb_3ea351940b656cd8366a5581c2758852",
		Dimensions:    512,
		Bidirectional: true,
		Basis:         "allocation-only runtime upgrade verified against 39 vectors in bounded-unit-one-20260916.json; identical model bytes, tokenization, dimensions and floating-point output",
	},
}

// VerifiedEquivalences returns a copy of all explicitly verified space
// equivalence declarations.
func VerifiedEquivalences() []SpaceEquivalence {
	out := make([]SpaceEquivalence, len(verifiedSpaceEquivalences))
	copy(out, verifiedSpaceEquivalences)
	return out
}

// LookupEquivalence returns the verified equivalence declaration between source
// and target when one exists.
func LookupEquivalence(source, target string) (SpaceEquivalence, bool) {
	if source == "" || target == "" {
		return SpaceEquivalence{}, false
	}
	for _, eq := range verifiedSpaceEquivalences {
		if eq.Source == source && eq.Target == target {
			return eq, true
		}
		if eq.Bidirectional && eq.Target == source && eq.Source == target {
			return SpaceEquivalence{
				Source:        source,
				Target:        target,
				Dimensions:    eq.Dimensions,
				Bidirectional: eq.Bidirectional,
				Basis:         eq.Basis,
			}, true
		}
	}
	return SpaceEquivalence{}, false
}

// CompatibleSpace reports whether target can reuse vectors stored under source
// without re-embedding (same space or explicitly verified equivalence).
func CompatibleSpace(source, target string) bool {
	if source == "" || target == "" {
		return false
	}
	if source == target {
		return true
	}
	_, ok := LookupEquivalence(source, target)
	return ok
}

// BidirectionalCompatibleSpace reports whether source and target are either
// identical or linked by a verified bidirectional representation equivalence,
// permitting lossless reverse relabeling after post-switch writes.
func BidirectionalCompatibleSpace(source, target string) bool {
	if source == "" || target == "" {
		return false
	}
	if source == target {
		return true
	}
	eq, ok := LookupEquivalence(source, target)
	return ok && eq.Bidirectional
}
