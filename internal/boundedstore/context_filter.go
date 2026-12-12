package boundedstore

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

func ContextDigest(ctx context.Context, n contract.ContentSource) ([32]byte, error) {
	r, err := n.Open(ctx)
	if err != nil {
		return [32]byte{}, err
	}
	defer r.Close()
	return streamjson.FoldedDigest(r)
}

// Explicit keys suppress same-key inferences. An undeclared key remains compatible.
func matchEffectiveContextRows(ctx context.Context, q queryer, payload string, organization any, contexts []domain.Context) (bool, error) {
	return compareContextRows(ctx, q, payload, organization, contexts, false)
}

func compareContextRows(ctx context.Context, q queryer, payload string, organization any, contexts []domain.Context, requireDeclared bool) (bool, error) {
	return visitRequiredContexts(ctx, contexts, func(key, value [32]byte) (bool, error) {
		var declared, compatible int
		err := q.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(value=?),0)
 FROM (SELECT key,value FROM lexical_contexts WHERE payload=?
 UNION ALL SELECT i.key,i.value FROM organization_contexts i WHERE i.organization=?
 AND NOT EXISTS (SELECT 1 FROM lexical_contexts x WHERE x.payload=? AND x.key=i.key))
 WHERE key=?`, value[:], payload, organization, payload, key[:]).Scan(&declared, &compatible)
		return compatible > 0 || (!requireDeclared && declared == 0), err
	})
}

type requiredContextsKey struct{}

type foldedCondition struct{ key, value [32]byte }

// 常用条件在单次请求内折叠一次。更大的条件表沿用原始文档流式过滤。
func WithContextFilter(ctx context.Context, n streamjson.Node) (context.Context, error) {
	streamed := context.WithValue(ctx, requiredContextsKey{}, n)
	if n.Count > 64 {
		return streamed, nil
	}
	conditions := make([]foldedCondition, 0, n.Count)
	_, err := visitRequiredContexts(streamed, nil, func(k, v [32]byte) (bool, error) {
		conditions = append(conditions, foldedCondition{k, v})
		return true, nil
	})
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, requiredContextsKey{}, conditions), nil
}
func hasRequiredContexts(ctx context.Context, values []domain.Context) bool {
	switch f := ctx.Value(requiredContextsKey{}).(type) {
	case []foldedCondition:
		return len(f) > 0
	case streamjson.Node:
		return f.Count > 0
	}
	return len(values) > 0
}

func visitRequiredContexts(ctx context.Context, values []domain.Context, visit func([32]byte, [32]byte) (bool, error)) (bool, error) {
	if f, ok := ctx.Value(requiredContextsKey{}).([]foldedCondition); ok {
		for _, c := range f {
			if matched, err := visit(c.key, c.value); err != nil || !matched {
				return matched, err
			}
		}
		return true, nil
	}
	if n, ok := ctx.Value(requiredContextsKey{}).(streamjson.Node); ok {
		if n.Kind == 'n' {
			return true, nil
		}
		if n.Kind != '[' {
			return false, errors.New("上下文必须为数组")
		}
		it := n.Children()
		for {
			item, e := it.Next()
			if e == io.EOF {
				return true, nil
			}
			if e != nil {
				return false, e
			}
			var digests [2][32]byte
			for i, field := range []string{"key", "value"} {
				v, ok, e := item.Field(field)
				if e != nil {
					return false, e
				}
				if !ok {
					digests[i], _ = streamjson.FoldedDigest(strings.NewReader(""))
					continue
				}
				text, e := v.Trimmed(ctx)
				if e != nil {
					return false, e
				}
				r, e := text.Open(ctx)
				if e != nil {
					return false, e
				}
				digests[i], e = streamjson.FoldedDigest(r)
				r.Close()
				if e != nil {
					return false, e
				}
			}
			ok, e := visit(digests[0], digests[1])
			if e != nil || !ok {
				return ok, e
			}
		}
	}
	for _, v := range values {
		kd, _ := streamjson.FoldedDigest(strings.NewReader(v.Key))
		vd, _ := streamjson.FoldedDigest(strings.NewReader(v.Value))
		ok, e := visit(kd, vd)
		if e != nil || !ok {
			return ok, e
		}
	}
	return true, nil
}

func (s *Store) InferredContextAllowed(ctx context.Context, id, key, value string) (bool, error) {
	var count, matches int
	kd, _ := streamjson.FoldedDigest(strings.NewReader(key))
	vd, _ := streamjson.FoldedDigest(strings.NewReader(value))
	e := s.view(ctx, func(q queryer) error {
		return q.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(c.value=?),0) FROM lexical_contexts c JOIN live_assets a ON a.payload=c.payload WHERE a.id=? AND c.key=?", vd[:], id, kd[:]).Scan(&count, &matches)
	})
	return count == 0 || matches > 0, e
}
