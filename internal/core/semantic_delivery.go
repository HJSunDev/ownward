package core

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/semantics"
)

// A page has no side effects while it is being prepared, revalidated or
// discarded. The recipient commits this exact range only after complete output.
type semanticDelivery struct {
	Asset      string `json:"a"`
	Revision   uint64 `json:"r"`
	Generation string `json:"g"`
	Work       string `json:"w"`
	Lease      string `json:"l"`
	Start      int64  `json:"s"`
	End        int64  `json:"e"`
}

const semanticDeliveryDomain = "semantic-page-delivery/v1"

func (s *StreamingAssets) sealPage(ctx context.Context, p semanticDelivery) (string, error) {
	raw, e := json.Marshal(p)
	if e != nil {
		return "", e
	}
	sig, e := s.Store.SignCursorPayload(ctx, semanticDeliveryDomain, raw)
	if e != nil {
		return "", e
	}
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(sig[:]), nil
}

func (s *StreamingAssets) ConfirmSemanticPage(ctx context.Context, ticket string) error {
	invalid := errors.New("语义页交付凭据无效")
	if len(ticket) > 4096 {
		return invalid
	}
	a, b, ok := strings.Cut(ticket, ".")
	if !ok {
		return invalid
	}
	raw, e := base64.RawURLEncoding.DecodeString(a)
	if e != nil {
		return invalid
	}
	sig, e := base64.RawURLEncoding.DecodeString(b)
	if e != nil {
		return invalid
	}
	ctx, e = s.Store.BeginAccess(ctx, contract.AuthenticationDigest(ctx), contract.MaintainPermission)
	if e != nil {
		return e
	}
	verified, e := s.Store.VerifyCursorPayload(ctx, semanticDeliveryDomain, raw, sig)
	if e != nil {
		return e
	}
	if !verified {
		return invalid
	}
	var p semanticDelivery
	if json.Unmarshal(raw, &p) != nil || p.Lease == "" || p.Start < 0 || p.End < p.Start {
		return invalid
	}
	return s.Store.CoverOrganizationPage(ctx, p.Asset, p.Revision, p.Generation, p.Work, p.Lease, p.Start, p.End)
}

// An unleased reader receives a self-contained proof only if the single result
// contains the entire target. No shared anonymous row can attest to another read.
func (s *StreamingAssets) wholeWorkID(ctx context.Context, ref *semantics.WorkReference) (string, error) {
	raw, e := json.Marshal([]any{ref.AssetID, ref.Revision, ref.Generation, ref.ID})
	if e != nil {
		return "", e
	}
	sig, e := s.Store.SignCursorPayload(ctx, "semantic-whole-work/v1", raw)
	if e != nil {
		return "", e
	}
	return ref.ID + "." + base64.RawURLEncoding.EncodeToString(sig[:]), nil
}
func (s *StreamingAssets) unpackWorkID(ctx context.Context, ref *semantics.WorkReference, id string) (whole bool, err error) {
	if id == ref.ID {
		return false, nil
	}
	want, e := s.wholeWorkID(ctx, ref)
	if e != nil {
		return false, e
	}
	if !hmac.Equal([]byte(id), []byte(want)) {
		return false, errors.New("工作身份与当前原文版本不符")
	}
	return true, nil
}
