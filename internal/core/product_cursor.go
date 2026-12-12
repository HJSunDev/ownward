package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

func (s *StreamingAssets) sealProductCursor(ctx context.Context, prefix string, value any) (string, error) {
	payload, e := json.Marshal(value)
	if e != nil {
		return "", e
	}
	sig, e := s.Store.SignCursorPayload(ctx, prefix, payload)
	if e != nil {
		return "", e
	}
	return prefix + base64.RawURLEncoding.EncodeToString(append(payload, sig[:]...)), nil
}
func (s *StreamingAssets) openProductCursor(ctx context.Context, prefix, token string, out any) error {
	bound := 8192
	if prefix == "nav3:" {
		bound = navBudget
	}
	if !strings.HasPrefix(token, prefix) || len(token) > bound {
		return errors.New("无效的续页游标")
	}
	b, e := base64.RawURLEncoding.DecodeString(token[len(prefix):])
	if e != nil || len(b) <= 32 {
		return errors.New("无效的续页游标")
	}
	payload, sig := b[:len(b)-32], b[len(b)-32:]
	ok, e := s.Store.VerifyCursorPayload(ctx, prefix, payload, sig)
	if e != nil {
		return e
	}
	if !ok || json.Unmarshal(payload, out) != nil {
		return errors.New("续页游标身份无效")
	}
	return nil
}

const navBudget = 48000
