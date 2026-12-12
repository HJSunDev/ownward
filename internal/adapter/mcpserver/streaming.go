package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"github.com/HJSunDev/ownward/internal/semantics"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/rpcstream"
	"github.com/HJSunDev/ownward/internal/streamjson"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type StorageServer struct {
	product, semantic *rpcstream.HTTPBridge
}

func NewStreamingStorage(service contract.StreamingProduct, version, dir string, budget *resourcebudget.Budget, diskBytes int64) *StorageServer {
	resourcebudget.LimitRuntime(20 * resourcebudget.MiB)
	newServer := func(instructions string) *mcp.Server {
		return mcp.NewServer(&mcp.Implementation{Name: "ownward", Version: version}, &mcp.ServerOptions{PageSize: 1, Instructions: instructions, Capabilities: &mcp.ServerCapabilities{Experimental: map[string]any{"ownward.bounded-storage": map[string]any{"version": 1}}}})
	}
	server := newServer(core.CollaborationRules)
	semantic := newServer("按工作租约读取原文及其完整分页，根据工作单公布的语义契约提交。")
	registerStream[RulesInput, RulesOutput](server, service, "ownward_rules", DescRules, true, false, true)
	registerStream[CheckInput, CheckOutput](server, service, "ownward_check", DescCheck, true, false, true)
	registerStream[CreateInput, CreateOutput](server, service, "ownward_create", DescCreate, false, false, false)
	registerStream[CreateBatchInput, CreateBatchOutput](server, service, "ownward_create_batch", DescCreateBatch, false, false, false)
	registerStream[ReadInput, ReadOutput](server, service, "ownward_read", DescRead, true, false, true)
	registerStream[SearchInput, SearchOutput](server, service, "ownward_search", DescSearch, true, false, true)
	registerStream[NavigateInput, NavigateOutput](server, service, "ownward_navigate", DescNavigate, true, false, true)
	registerStream[EvidenceSearchInput, EvidenceSearchOutput](server, service, "ownward_evidence_search", DescEvidenceSearch, true, false, true)
	registerStream[EvidenceReadInput, EvidenceReadOutput](server, service, "ownward_evidence_read", DescEvidenceRead, true, false, true)
	registerStream[contract.OrganizationJobRequest, contract.OrganizationJobResult](semantic, service, "ownward_semantic_jobs", DescSemanticJobs, false, false, false)
	registerStream[SemanticWorkInput, SemanticWorkOutput](semantic, service, "ownward_semantic_work", DescSemanticWork, false, false, true)
	registerStream[SemanticSubmitInput, SemanticSubmitOutput](semantic, service, "ownward_semantic_submit", DescSemanticSubmit, false, false, true)
	registerStream[SemanticSubmitBatchInput, SemanticSubmitBatchOutput](semantic, service, "ownward_semantic_submit_batch", DescSemanticSubmitBatch, false, false, true)
	registerStream[UpdateInput, UpdateOutput](server, service, "ownward_update", DescUpdate, false, false, false)
	registerStream[CurateInput, CurateOutput](server, service, "ownward_curate", DescCurate, false, false, false)
	registerStream[PurgeInput, PurgeOutput](server, service, "ownward_purge", DescPurge, false, true, false)
	disk := resourcebudget.NewDisk(diskBytes)
	newBridge := func(panel *mcp.Server, backlog int) *rpcstream.HTTPBridge {
		h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return panel }, &mcp.StreamableHTTPOptions{JSONResponse: true})
		b := rpcstream.HTTP(h, dir, budget, disk, backlog, panel == semantic)
		if receiver, ok := service.(interface {
			ConfirmSemanticPage(context.Context, string) error
		}); ok {
			b.ConfirmSemanticPage = receiver.ConfirmSemanticPage
		}
		if authority, ok := service.(interface {
			VerifyDeliveryLease(context.Context, contract.DeliveryLeaseRequest) (contract.DeliveryLeaseResponse, error)
		}); ok {
			b.Delivery = authority.VerifyDeliveryLease
		}
		if holder, ok := service.(interface {
			PinDelivery(context.Context, string) (io.Closer, error)
		}); ok {
			b.PinDelivery = holder.PinDelivery
		}
		panel.AddReceivingMiddleware(b.Middleware)
		return b
	}
	return &StorageServer{product: newBridge(server, 64), semantic: newBridge(semantic, 16)}
}

func registerStream[T, O any](server *mcp.Server, service contract.StreamingProduct, name, description string, read, destructive, idempotent bool) {
	schema, err := jsonschema.For[T](nil)
	if name == "ownward_semantic_submit" || name == "ownward_semantic_submit_batch" {
		schema = semanticInputSchema[T]()
	}
	if err != nil {
		panic(err)
	}
	setProductBounds(schema, name)
	output, err := productOutputSchema[O](name)
	if err != nil {
		panic(err)
	}
	server.AddTool(&mcp.Tool{Name: name, OutputSchema: output, Description: description, InputSchema: schema, Annotations: ClosedWorldAnnotations(read, destructive, idempotent)}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		scope := rpcstream.FromContext(ctx)
		if scope == nil {
			return nil, fmt.Errorf("缺少有界协议接入")
		}
		call, err := scope.Resolve(request.Params.Name, request.Params.Arguments)
		if err != nil {
			return nil, err
		}
		if err = call.Arguments.Validate(ctx, schema); err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
		}
		isMutating := !read
		if name == "ownward_purge" {
			if actNode, hasAct, aErr := call.Arguments.Field("action"); aErr == nil && hasAct && actNode.Kind == '"' {
				if actStr, sErr := actNode.String(64); sErr == nil && strings.TrimSpace(actStr) == contract.PurgeActionStatus {
					isMutating = false
				}
			}
		}
		if isMutating {
			op, _ := contract.Operation(ctx)
			metaOp := ""
			var metaGen uint64
			if value, ok := request.Params.Meta["ownward/operation"].(string); ok && strings.TrimSpace(value) != "" {
				metaOp = strings.TrimSpace(value)
				metaGen, _ = strconv.ParseUint(fmt.Sprint(request.Params.Meta["ownward/generation"]), 10, 64)
			}
			headerOp := ""
			var headerGen uint64
			if request.Extra != nil && strings.TrimSpace(request.Extra.Header.Get("X-Ownward-Operation")) != "" {
				headerOp = strings.TrimSpace(request.Extra.Header.Get("X-Ownward-Operation"))
				headerGen, _ = strconv.ParseUint(request.Extra.Header.Get("X-Ownward-Generation"), 10, 64)
			}
			fieldOp := ""
			if fNode, ok, fErr := call.Arguments.Field("client_operation_id"); fErr != nil {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: fErr.Error()}}}, nil
			} else if ok && fNode.Kind != 'n' {
				rawOp, sErr := fNode.String(256)
				if sErr != nil || strings.TrimSpace(rawOp) == "" {
					return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "client_operation_id 无效"}}}, nil
				}
				fieldOp = strings.TrimSpace(rawOp)
			}
			chosenID := strings.TrimSpace(op.ID)
			chosenGen := op.Generation
			for _, cand := range []struct {
				id  string
				gen uint64
			}{{metaOp, metaGen}, {headerOp, headerGen}, {fieldOp, 0}} {
				if cand.id == "" {
					continue
				}
				if chosenID != "" && chosenID != cand.id {
					return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "client_operation_id 与传输操作身份不一致"}}}, nil
				}
				chosenID = cand.id
				if cand.gen != 0 {
					if chosenGen != 0 && chosenGen != cand.gen {
						return nil, errors.New("操作代次冲突")
					}
					chosenGen = cand.gen
				}
			}
			if chosenID != "" {
				op.ID = chosenID
				op.Generation = chosenGen
				ctx = contract.WithOperation(ctx, op)
			}
		}
		buildOnce := func(execCtx context.Context) (*mcp.CallToolResult, error) {
			result, e := call.Execute(execCtx, service)
			if e != nil {
				var invalid *semantics.ValidationError
				if errors.As(e, &invalid) {
					return &mcp.CallToolResult{IsError: true, StructuredContent: invalid, Content: []mcp.Content{&mcp.TextContent{Text: invalid.Error()}}}, nil
				}
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: e.Error()}}}, nil
			}
			out, e := call.Result(execCtx, func(w io.Writer) error {
				r, oErr := result.Value.Open(execCtx)
				if oErr != nil {
					return oErr
				}
				_, oErr = io.CopyBuffer(w, r, make([]byte, streamjson.BufferBytes))
				return errors.Join(oErr, r.Close())
			}, func() error {
				if result.Check == nil {
					return nil
				}
				checking, cancel := call.WorkContext(call.Context())
				defer cancel()
				return result.Check(checking)
			}, result.Retain)
			if err := call.FinishResult(result, e); err != nil {
				return nil, err
			}
			return out, nil
		}
		if read {
			call.SetServerRetry(func(retryCtx context.Context) error {
				out, rErr := buildOnce(retryCtx)
				if rErr != nil {
					return rErr
				}
				if out != nil && out.IsError {
					return fmt.Errorf("重试构建返回错误")
				}
				return nil
			})
		}
		return buildOnce(ctx)
	})
}

func setProductBounds(schema *jsonschema.Schema, name string) {
	items := func(field string, low, high int) {
		if v := schema.Properties[field]; v != nil {
			v.MinItems = &low
			v.MaxItems = &high
		}
	}
	number := func(field string, low, high float64) {
		if v := schema.Properties[field]; v != nil {
			v.Minimum = &low
			v.Maximum = &high
		}
	}
	switch name {
	case "ownward_create_batch":
		items("items", 1, 20)
	case "ownward_update":
		items("patches", 1, 16)
	case "ownward_evidence_read":
		items("ids", 1, 16)
		number("context_runes", 0, 2000)
	case "ownward_evidence_search":
		number("limit", 1, 20)
	case "ownward_read":
		number("max_runes", 0, 64000)
		if v := schema.Properties["version_target"]; v != nil {
			v.Enum = []any{"current", "original"}
		}
	case "ownward_search":
		number("limit", 1, 100)
		if v := schema.Properties["scope"]; v != nil {
			v.Enum = []any{"active", "archived", "all"}
		}
	case "ownward_navigate":
		items("ids", 1, 16)
		number("depth", 1, 2)
		number("limit", 1, 100)
	case "ownward_check":
		items("bases", 1, 64)
	}
}

func (s *StorageServer) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Origin")) > 0 {
			http.Error(w, "origin not supported", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case rpcstream.ProductPath, rpcstream.ProductRelayPath:
			s.product.ServeHTTP(w, r)
		case rpcstream.SemanticPath, rpcstream.SemanticRelayPath:
			s.semantic.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}
func (s *StorageServer) Close() { s.product.Close(); s.semantic.Close() }
