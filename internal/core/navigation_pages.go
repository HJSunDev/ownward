package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/streamjson"
)

const navBudget = 48000

type navCursor struct {
	Access             boundedstore.CursorAccess
	Generation         string
	Roots, Types       []string `json:",omitempty"`
	RootHash, TypeHash string   `json:",omitempty"`
	Before             boundedstore.NavigationPath
	Expires            int64
	Depth, Limit       int
	PartID             string          `json:",omitempty"`
	Extra              []navSourceSpan `json:",omitempty"`
	Part, Field        int             `json:",omitempty"`
	Item, Byte, Rune   int64           `json:",omitempty"`
}
type navEnvelope struct {
	Edges          []json.RawMessage         `json:"edges"`
	Nodes          []contract.NavigationNode `json:"nodes"`
	Incomplete     bool                      `json:"incomplete,omitempty"`
	ResumeRequires []string                  `json:"resume_requires,omitempty"`
	Continuation   string                    `json:"continuation,omitempty"`
}

func navList(args streamjson.Node, key string, sortValues bool) ([]string, bool, error) {
	n, ok, err := args.Field(key)
	if err != nil || !ok {
		return nil, ok, err
	}
	if n.Kind == 'n' {
		return nil, false, nil
	}
	var in []string
	if err = n.DecodeSmall(&in, 64*1024); err != nil {
		return nil, false, err
	}
	if !sortValues && len(in) > 16 {
		return nil, false, errors.New("导航起点最多十六项")
	}
	for _, v := range in {
		if strings.TrimSpace(v) == "" {
			return nil, false, errors.New("导航参数不能为空")
		}
	}
	return boundedstore.NormalizeNavigationList(in, sortValues), true, nil
}
func navListID(values []string) (string, int) {
	b, _ := json.Marshal(values)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), len(b)
}

func navigationPayload(st navCursor) (navCursor, []string) {
	var requires []string
	if st.RootHash != "" {
		st.Roots = nil
		requires = append(requires, "ids")
	}
	if st.TypeHash != "" {
		st.Types = nil
		requires = append(requires, "relation_types")
	}
	return st, requires
}

func (s *StreamingAssets) navigationCursor(ctx context.Context, st navCursor) (string, []string, error) {
	st, requires := navigationPayload(st)
	token, e := s.sealProductCursor(ctx, "nav3:", st)
	return token, requires, e
}

func (s *StreamingAssets) navigateTool(ctx context.Context, args streamjson.Node) (*contract.StreamResult, error) {
	roots, gotRoots, e := navList(args, "ids", false)
	if e != nil {
		return nil, e
	}
	types, gotTypes, e := navList(args, "relation_types", true)
	if e != nil {
		return nil, e
	}
	depth, e := integerField(args, "depth")
	if e != nil {
		return nil, e
	}
	limit, e := integerField(args, "limit")
	if e != nil {
		return nil, e
	}
	raw, e := optionalString(args, "continuation", navBudget)
	if e != nil {
		return nil, e
	}
	st := navCursor{Roots: roots, Types: types, Depth: depth, Limit: limit}
	if raw == "" {
		st.Expires = time.Now().Add(30 * time.Minute).Unix()
		if len(roots) == 0 {
			return nil, errors.New("导航首包需要起点")
		}
		if st.Depth == 0 {
			st.Depth = 1
		}
		if st.Limit == 0 {
			st.Limit = 50
		}
		if st.Depth < 1 || st.Depth > 2 || st.Limit < 1 || st.Limit > 100 {
			return nil, errors.New("导航深度或数量无效")
		}
		if h, n := navListID(roots); n > 2048 {
			st.RootHash = h
		}
		if h, n := navListID(types); n > 2048 {
			st.TypeHash = h
		}
	} else {
		if e = s.openProductCursor(ctx, "nav3:", raw, &st); e != nil {
			return nil, e
		}
		if st.Expires <= time.Now().Unix() {
			return nil, boundedstore.ErrNavigationExpired
		}
		if depth != 0 && depth != st.Depth || limit != 0 && limit != st.Limit {
			return nil, errors.New("续页深度或数量冲突")
		}
		for _, x := range []struct {
			name, hash string
			given      []string
			present    bool
			out        *[]string
		}{
			{"ids", st.RootHash, roots, gotRoots, &st.Roots}, {"relation_types", st.TypeHash, types, gotTypes, &st.Types},
		} {
			if x.hash != "" {
				h, _ := navListID(x.given)
				if !x.present || h != x.hash {
					return nil, errors.New("请沿用原 " + x.name)
				}
				*x.out = x.given
			} else if x.present {
				h, _ := navListID(*x.out)
				given, _ := navListID(x.given)
				if h != given {
					return nil, errors.New("导航参数冲突：" + x.name)
				}
			}
		}
	}
	initial := st
	return s.buildRetrieval(ctx, func(ctx context.Context, w io.Writer) error {
		st := initial
		gen, _, e := s.Store.Generation(ctx)
		if errors.Is(e, sql.ErrNoRows) {
			gen = ""
		} else if e != nil {
			return e
		}
		access, e := s.Store.CursorAccess(ctx)
		if e != nil {
			return e
		}
		if raw != "" && (st.Access != access || gen != st.Generation) {
			return boundedstore.ErrNavigationExpired
		}
		st.Access, st.Generation = access, gen
		texts := &streamingTexts{ctx: ctx, s: s, bodies: map[string]*streamedBody{}, revisions: map[string]uint64{}, maxBodies: 8}
		defer texts.close()
		out := navEnvelope{Edges: []json.RawMessage{}, Nodes: []contract.NavigationNode{}}
		inPage := map[string]bool{}
		resuming := st.PartID != ""
		visited := false
		e = s.Store.WalkNavigation(ctx, gen, st.Roots, st.Types, st.Depth, st.Before, func(ctx context.Context, edge boundedstore.Edge, position [2]int64, path boundedstore.NavigationPath) (bool, bool, error) {
			texts.ctx = ctx
			visited = true
			var grounded *contract.RelationEvidence
			var doc *streamjson.Document
			if st.PartID == "" {
				grounded, e = s.relationEvidenceWithTexts(ctx, edge, texts)
				if e != nil {
					return false, false, e
				}
				doc, e = streamjson.Build(ctx, s.Scratch, s.currentBudget(ctx), s.DiskBytes, func(dst io.Writer) error {
					v := contract.NavigationEdge{SourceID: edge.SourceID, TargetID: edge.TargetID, Type: edge.Type, Depth: edge.Depth, Confidence: edge.Confidence, Grounded: grounded}
					if grounded == nil {
						v.Evidence = edge.Evidence
						return writeJSON(dst, v)
					}
					return s.writeProjected(ctx, dst, v, map[string]func(io.Writer) error{"grounded": func(w io.Writer) error { return s.writeRelation(ctx, w, *grounded, edge) }})
				})
				if e != nil {
					return false, false, e
				}
			}
			accepted, finished, e := func() (bool, bool, error) {
				if doc != nil {
					defer doc.Close()
				}
				next := st
				next.Before = path
				next.PartID, next.Extra = "", nil
				next.Part, next.Field = 0, 0
				next.Item, next.Byte, next.Rune = 0, 0, 0
				trial := out
				trial.Nodes = append([]contract.NavigationNode(nil), out.Nodes...)
				trial.Edges = append([]json.RawMessage(nil), out.Edges...)
				if trial.Nodes == nil {
					trial.Nodes = []contract.NavigationNode{}
				}
				for i, id := range []string{edge.SourceID, edge.TargetID} {
					if inPage[id] || i == 1 && id == edge.SourceID {
						continue
					}
					node, er := s.navNode(ctx, gen, id)
					if er != nil {
						return false, false, er
					}
					trial.Nodes = append(trial.Nodes, node)
				}
				trial.Incomplete = true
				payload, requires := navigationPayload(next)
				b, er := json.Marshal(payload)
				if er != nil {
					return false, false, er
				}
				trial.Continuation = strings.Repeat("x", len("nav3:")+base64.RawURLEncoding.EncodedLen(len(b)+32))
				trial.ResumeRequires = requires
				if doc != nil && doc.Root().End-doc.Root().Start <= 4*navBudget {
					root := doc.Root()
					value, er := io.ReadAll(root.Raw())
					if er != nil {
						return false, false, er
					}
					trial.Edges = append(trial.Edges, value)
					size, er := jsonUnits(trial)
					if er != nil {
						return false, false, er
					}
					if size <= navBudget {
						out = trial
						inPage[edge.SourceID], inPage[edge.TargetID] = true, true
						st = next
						return true, false, nil
					}
					trial.Edges = trial.Edges[:len(trial.Edges)-1]
				}
				if len(out.Edges) > 0 {
					return false, true, nil
				}
				identity, er := s.navEdgeIdentity(ctx, edge, position)
				if er != nil {
					return false, false, er
				}
				if st.PartID != "" && st.PartID != identity {
					return false, false, boundedstore.ErrNavigationExpired
				}
				if st.PartID == "" {
					st.Extra = extraNavigationSpans(edge, grounded)
				}
				st.PartID = identity
				pending := st
				pending.Part++
				pending.Field = 99
				pending.Item, pending.Byte, pending.Rune = 1<<60, 1<<60, 1<<60
				large, needs, er := s.navigationCursor(ctx, pending)
				if er != nil {
					return false, false, er
				}
				if len(large) > len(trial.Continuation) {
					trial.Continuation, trial.ResumeRequires = large, needs
				}
				trial.Incomplete = true
				base, er := jsonUnits(trial)
				if er != nil {
					return false, false, er
				}
				fragment, complete, er := s.navFragment(ctx, edge, &st, navBudget-base-256)
				if er != nil {
					return false, false, er
				}
				trial.Edges = []json.RawMessage{fragment}
				out = trial
				if complete {
					st = next
					out.Incomplete = true
				} else {
					st.Part++
					out.Incomplete = true
				}
				return true, true, nil
			}()
			if e != nil {
				return false, false, e
			}
			if !accepted || finished || len(out.Edges) >= st.Limit {
				out.Incomplete = true
				out.Continuation, out.ResumeRequires, e = s.navigationCursor(ctx, st)
				return accepted, true, e
			}
			out.Incomplete = false
			out.Continuation = ""
			out.ResumeRequires = nil
			return true, false, nil
		})
		if e != nil {
			return e
		}
		if resuming && !visited {
			return boundedstore.ErrNavigationExpired
		}
		size, e := jsonUnits(out)
		if e != nil {
			return e
		}
		if size > navBudget {
			return errors.New("导航输出超过字符预算")
		}
		return writeJSON(w, out)
	})
}

func (s *StreamingAssets) navNode(ctx context.Context, gen, id string) (contract.NavigationNode, error) {
	hit, m, e := s.compactStreaming(ctx, gen, id, 0, nil)
	if e != nil {
		return contract.NavigationNode{}, e
	}
	node := contract.NavigationNode{ID: id, Kind: m.Kind, UpdatedAt: m.UpdatedAt, Summary: truncate(hit.Summary, 600)}
	merged, e := s.mergedContextDocument(ctx, id, hit.Contexts)
	if e != nil {
		return node, e
	}
	defer merged.Close()
	it := merged.Root().Children()
	used := 2
	for {
		r, e := it.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return node, e
		}
		if r.End-r.Start > 8000 {
			break
		}
		var v domain.Context
		if e = r.DecodeSmall(&v, 8000); e != nil {
			return node, e
		}
		n, e := jsonUnits(v)
		if e != nil {
			return node, e
		}
		if used+n+1 > 2000 {
			break
		}
		node.Contexts = append(node.Contexts, v)
		used += n + 1
	}
	return node, nil
}
