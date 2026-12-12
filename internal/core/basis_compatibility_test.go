package core

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
)

func TestCheckEarlierBasisAgainstCurrentStore(t *testing.T) {
	ctx, s, db := openAuthenticatedStreaming(t)
	m, e := s.Create(ctx, contract.CreateInput{Content: "unchanged input"})
	if e != nil {
		t.Fatal(e)
	}
	original, e := s.Read(ctx, m.ID)
	if e != nil {
		t.Fatal(e)
	}
	raw, e := json.Marshal(original)
	if e != nil {
		t.Fatal(e)
	}
	content := sha256.Sum256(raw)
	notes := sha256.Sum256([]byte("[]"))
	access, e := db.BeginAccess(ctx, "", contract.ReadPermission)
	if e != nil {
		t.Fatal(e)
	}
	ep, e := db.SourceEpoch(ctx, m.ID)
	if e != nil {
		t.Fatal(e)
	}
	legacy := informationBasis{Schema: contract.BasisSchema, System: contract.InformationSystem(access), ID: m.ID, Revision: 1, Content: hex.EncodeToString(content[:]), Notes: hex.EncodeToString(notes[:]), End: len(original.Content), SourceEpoch: ep}
	encoded, _ := json.Marshal(legacy)
	basis := "b1-" + base64.RawURLEncoding.EncodeToString(encoded)
	check, e := s.CheckInformation(ctx, []string{basis, m.Basis})
	if e != nil || len(check) != 2 || check[0].Status != "unchanged" || check[1].Status != "unchanged" {
		t.Fatal("valid bases no longer verify", check, e)
	}
	c := []domain.Context{{Key: "phase", Value: "new"}}
	if _, e = s.Update(ctx, contract.UpdateInput{ID: m.ID, ExpectedRevision: 1, Contexts: &c}); e != nil {
		t.Fatal(e)
	}
	check, e = s.CheckInformation(ctx, []string{basis, m.Basis})
	if e != nil || check[0].Status != "changed" || check[1].Status != "changed" {
		t.Fatal("metadata update not detected", check, e)
	}
}
