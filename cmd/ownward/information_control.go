package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const controlPrefix = "/__ownward/control/"

type controlHTTPServer struct {
	server          httpMCPServer
	control         *informationcontrol.Control
	product         *informationcontrol.Product
	kernel          contract.ProductCapability
	runtime         *assembly.Runtime
	generation      func() uint64
	dataDir         string
	serviceIdentity string
	controlToken    string
}

func (s controlHTTPServer) streaming() *core.StreamingAssets {
	if s.runtime != nil && s.runtime.Streaming() != nil {
		return s.runtime.Streaming()
	}
	if st, ok := s.kernel.(*core.StreamingAssets); ok {
		return st
	}
	return nil
}

func (s controlHTTPServer) store() *boundedstore.Store {
	if st := s.streaming(); st != nil {
		return st.Store
	}
	return nil
}

func (s controlHTTPServer) StoreID() string {
	if st := s.store(); st != nil {
		return st.StoreID()
	}
	return ""
}

func (s controlHTTPServer) HasPendingForget(ctx context.Context) bool {
	st := s.store()
	if st == nil {
		return false
	}
	pending, err := st.HasPendingForget(ctx)
	if err != nil {
		return true
	}
	return pending
}

func (s controlHTTPServer) requireControlToken(w http.ResponseWriter, r *http.Request) bool {
	expected := []byte(s.controlToken)
	provided := []byte(r.Header.Get(controlTokenHeader))
	if len(expected) == 0 || len(provided) != len(expected) || subtle.ConstantTimeCompare(provided, expected) != 1 {
		http.Error(w, "control token required", http.StatusForbidden)
		return false
	}
	return true
}

type cliCreateRequest struct {
	Input       contract.CreateInput `json:"input"`
	OperationID string               `json:"operation_id,omitempty"`
	Generation  uint64               `json:"generation,omitempty"`
}

type cliUpdateRequest struct {
	Input       contract.UpdateInput `json:"input"`
	OperationID string               `json:"operation_id,omitempty"`
	Generation  uint64               `json:"generation,omitempty"`
}

type cliReadRequest struct {
	ID              string `json:"id"`
	IncludeOriginal bool   `json:"include_original,omitempty"`
}

type cliReadResponse struct {
	domain.Information
	Basis          string                     `json:"basis"`
	Clarifications []contract.Clarification   `json:"clarifications"`
	Original       *contract.OriginalEvidence `json:"original,omitempty"`
}

type cliNavigateRequest struct {
	IDs       []string `json:"ids"`
	Relations []string `json:"relations,omitempty"`
	Depth     int      `json:"depth"`
	Limit     int      `json:"limit"`
}

type cliForgetInspectRequest struct {
	ID      string                  `json:"id"`
	Targets []contract.AssetVersion `json:"targets,omitempty"`
}

type cliForgetInspectResponse struct {
	Receipt     contract.ForgetReceipt `json:"receipt"`
	ConfirmCode string                 `json:"confirm_code,omitempty"`
}

type cliForgetDecideRequest struct {
	ID          string                  `json:"id"`
	Approve     bool                    `json:"approve"`
	ConfirmCode string                  `json:"confirm_code,omitempty"`
	Targets     []contract.AssetVersion `json:"targets,omitempty"`
}

func (s controlHTTPServer) attachOperation(ctx context.Context, kind, opID string, rawPayload any) context.Context {
	opID = strings.TrimSpace(opID)
	if opID == "" {
		return ctx
	}
	var gen uint64
	if s.generation != nil {
		gen = s.generation()
	} else if k, ok := s.kernel.(interface{ OperationGeneration() uint64 }); ok {
		gen = k.OperationGeneration()
	}
	encoded, _ := json.Marshal(rawPayload)
	return contract.WithOperation(ctx, contract.OperationIdentity{
		ID:         opID,
		Generation: gen,
		Kind:       kind,
		Digest:     mutationDigest(kind, encoded),
	})
}

func (s controlHTTPServer) HTTPHandler() http.Handler {
	if server, ok := s.server.(interface{ MCP() *mcp.Server }); ok {
		server.MCP().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if call, ok := req.(*mcp.CallToolRequest); ok && isAssetMutation(call.Params.Name) {
					metaID, _ := call.Params.Meta["ownward/operation"].(string)
					metaID = strings.TrimSpace(metaID)
					var metaGen uint64
					if metaID != "" {
						metaGen, _ = strconv.ParseUint(fmt.Sprint(call.Params.Meta["ownward/generation"]), 10, 64)
					}
					hdrID := ""
					var hdrGen uint64
					if extra := req.GetExtra(); extra != nil {
						hdrID = strings.TrimSpace(extra.Header.Get("X-Ownward-Operation"))
						if hdrID != "" {
							hdrGen, _ = strconv.ParseUint(extra.Header.Get("X-Ownward-Generation"), 10, 64)
						}
					}
					if metaID != "" && hdrID != "" && metaID != hdrID {
						return &mcp.CallToolResult{
							IsError: true,
							Content: []mcp.Content{&mcp.TextContent{Text: "client_operation_id 与传输操作身份不一致"}},
						}, nil
					}
					chosenID := metaID
					chosenGen := metaGen
					if chosenID == "" {
						chosenID = hdrID
						chosenGen = hdrGen
					}
					if chosenID != "" {
						ctx = contract.WithOperation(ctx, contract.OperationIdentity{
							ID:         chosenID,
							Generation: chosenGen,
							Kind:       call.Params.Name,
							Digest:     mutationDigest(call.Params.Name, call.Params.Arguments),
						})
					}
				}
				return next(ctx, method, req)
			}
		})
	}
	next := s.server.HTTPHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "origin not supported", http.StatusForbidden)
			return
		}
		if !strings.HasPrefix(r.URL.Path, controlPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		sub := strings.TrimPrefix(r.URL.Path, controlPrefix)
		if strings.HasPrefix(sub, "product/") {
			s.handleProductDelegation(w, r, ctx, strings.TrimPrefix(sub, "product/"))
			return
		}
		switch sub {
		case "identity":
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			sysID := ""
			if s.control != nil {
				sysID = s.control.SystemID()
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"system_id": sysID})
			return

		case "generation":
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			var gen uint64
			if s.generation != nil {
				gen = s.generation()
			} else if k, ok := s.kernel.(interface{ OperationGeneration() uint64 }); ok {
				gen = k.OperationGeneration()
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]uint64{"generation": gen})
			return

		case "inspect":
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			st := s.store()
			if st == nil {
				http.Error(w, "store unavailable", http.StatusServiceUnavailable)
				return
			}
			ins, err := st.InspectLiveStore(ctx, s.dataDir)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ins)
			return

		case "verify-delivery":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			st := s.streaming()
			if st == nil || s.control == nil {
				http.Error(w, "streaming runtime unavailable", http.StatusServiceUnavailable)
				return
			}
			var in struct {
				Token string `json:"token"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil || strings.TrimSpace(in.Token) == "" {
				http.Error(w, "invalid delivery verification request", http.StatusBadRequest)
				return
			}
			boundCtx, finish, bErr := s.control.Begin(ctx, contract.ReadPermission)
			if bErr != nil {
				http.Error(w, bErr.Error(), http.StatusForbidden)
				return
			}
			vErr := st.AuthorizeDeliveryToken(boundCtx, in.Token)
			fErr := finish()
			if vErr != nil || fErr != nil {
				errMsg := ""
				if vErr != nil {
					errMsg = vErr.Error()
				} else {
					errMsg = fErr.Error()
				}
				http.Error(w, errMsg, http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			return

		case "forget/inspect":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if !s.requireControlToken(w, r) {
				return
			}
			st := s.streaming()
			if st == nil {
				http.Error(w, "streaming runtime unavailable", http.StatusServiceUnavailable)
				return
			}
			var in cliForgetInspectRequest
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			detail, err := st.InspectForgetProposal(ctx, in.ID, in.Targets)
			if err != nil {
				code := http.StatusBadRequest
				if errors.Is(err, contract.ErrForgetConflict) {
					code = http.StatusConflict
				}
				http.Error(w, err.Error(), code)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cliForgetInspectResponse{
				Receipt:     detail.Receipt,
				ConfirmCode: detail.ConfirmCode,
			})
			return

		case "forget/decide":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if !s.requireControlToken(w, r) {
				return
			}
			if s.product == nil {
				http.Error(w, "product unavailable", http.StatusServiceUnavailable)
				return
			}
			var in cliForgetDecideRequest
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			rec, err := s.product.DecideForgetTargets(ctx, in.ID, in.Approve, in.ConfirmCode, in.Targets)
			if err != nil {
				code := http.StatusBadRequest
				if errors.Is(err, contract.ErrForgetConflict) {
					code = http.StatusConflict
				}
				http.Error(w, err.Error(), code)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(rec)
			return

		case "backup":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if !s.requireControlToken(w, r) {
				return
			}
			if s.runtime == nil {
				http.Error(w, "runtime unavailable", http.StatusServiceUnavailable)
				return
			}
			var in struct {
				Output string `json:"output"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil || strings.TrimSpace(in.Output) == "" {
				http.Error(w, "invalid backup request", http.StatusBadRequest)
				return
			}
			if err := s.runtime.Backup(in.Output); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"backup": in.Output})
			return

		case "maintain":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if !s.requireControlToken(w, r) {
				return
			}
			if s.runtime == nil || s.runtime.Kernel() == nil {
				http.Error(w, "kernel unavailable", http.StatusServiceUnavailable)
				return
			}
			counts, err := s.runtime.Kernel().Maintain(ctx, false)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(counts)
			return

		case "rebuild":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if !s.requireControlToken(w, r) {
				return
			}
			if s.runtime == nil || s.runtime.Streaming() == nil {
				http.Error(w, "streaming runtime unavailable", http.StatusServiceUnavailable)
				return
			}
			var in struct {
				Action string `json:"action"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil && !errors.Is(err, io.EOF) {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch strings.TrimSpace(in.Action) {
			case "status":
				st, err := s.runtime.Streaming().RebuildStatus(ctx)
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"active": st != nil, "state": st})
			case "cancel":
				cancelled, err := s.runtime.Streaming().CancelRebuild(ctx)
				if err != nil {
					http.Error(w, err.Error(), http.StatusConflict)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"cancelled": cancelled})
			case "", "run":
				counts, err := s.runtime.Kernel().Maintain(ctx, true)
				if err != nil {
					code := http.StatusInternalServerError
					if errors.Is(err, boundedstore.ErrRebuildBusyRetryable) {
						code = http.StatusServiceUnavailable
					} else if errors.Is(err, boundedstore.ErrInsufficientDiskSpace) {
						code = http.StatusInsufficientStorage
					}
					http.Error(w, err.Error(), code)
					return
				}
				_ = json.NewEncoder(w).Encode(counts)
			default:
				http.Error(w, "unknown rebuild action", http.StatusBadRequest)
			}
			return

		default:
			http.NotFound(w, r)
			return
		}
	})
}

func (s controlHTTPServer) handleProductDelegation(w http.ResponseWriter, r *http.Request, ctx context.Context, action string) {
	if s.product == nil {
		http.Error(w, "product unavailable", http.StatusServiceUnavailable)
		return
	}
	if action == "rules" && (r.Method == http.MethodGet || r.Method == http.MethodPost) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"rules": s.product.Rules(ctx)})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var value any
	var err error
	switch action {
	case "create":
		var in cliCreateRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid create request", http.StatusBadRequest)
			return
		}
		if opID := strings.TrimSpace(in.OperationID); opID != "" {
			if in.Generation == 0 {
				http.Error(w, "缺少有效操作代次", http.StatusBadRequest)
				return
			}
			if existing := strings.TrimSpace(in.Input.ClientOperationID); existing != "" && existing != opID {
				http.Error(w, "client_operation_id 与 operation_id 不一致", http.StatusBadRequest)
				return
			}
			in.Input.ClientOperationID = opID
			ctx = contract.WithOperation(ctx, contract.OperationIdentity{ID: opID, Generation: in.Generation})
		}
		value, err = s.product.Create(ctx, in.Input)

	case "update":
		var in cliUpdateRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid update request", http.StatusBadRequest)
			return
		}
		if opID := strings.TrimSpace(in.OperationID); opID != "" {
			if in.Generation == 0 {
				http.Error(w, "缺少有效操作代次", http.StatusBadRequest)
				return
			}
			if existing := strings.TrimSpace(in.Input.ClientOperationID); existing != "" && existing != opID {
				http.Error(w, "client_operation_id 与 operation_id 不一致", http.StatusBadRequest)
				return
			}
			in.Input.ClientOperationID = opID
			ctx = contract.WithOperation(ctx, contract.OperationIdentity{ID: opID, Generation: in.Generation})
		}
		value, err = s.product.Update(ctx, in.Input)

	case "read":
		var in cliReadRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid read request", http.StatusBadRequest)
			return
		}
		var out contract.InformationRead
		out, err = s.product.ReadInformation(ctx, in.ID, contract.ReadOptions{IncludeOriginal: in.IncludeOriginal})
		if err == nil {
			value = cliReadResponse{
				Information:    out.Information,
				Basis:          out.Basis,
				Clarifications: out.Clarifications,
				Original:       out.Original,
			}
		}

	case "evidence-read":
		var in struct {
			ID string `json:"id"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid evidence-read request", http.StatusBadRequest)
			return
		}
		value, err = s.product.ReadEvidenceWithBasis(ctx, in.ID)

	case "check":
		var in struct {
			Bases []string `json:"bases"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid check request", http.StatusBadRequest)
			return
		}
		var results []contract.InformationCheck
		results, err = s.product.CheckInformation(ctx, in.Bases)
		if err == nil {
			value = map[string]any{"results": results}
		}

	case "search":
		var in contract.SearchInput
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid search request", http.StatusBadRequest)
			return
		}
		value, err = s.product.Search(ctx, in)

	case "search-page":
		var in contract.SearchInput
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid search-page request", http.StatusBadRequest)
			return
		}
		value, err = s.product.SearchPage(ctx, in)

	case "navigate":
		var in cliNavigateRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid navigate request", http.StatusBadRequest)
			return
		}
		value, err = s.product.Navigate(ctx, in.IDs, in.Relations, in.Depth, in.Limit)

	case "status":
		var in struct {
			ID string `json:"id"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil && !errors.Is(dErr, io.EOF) {
			http.Error(w, "invalid status request", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(in.ID) != "" {
			value, err = s.product.OrganizationFor(ctx, strings.TrimSpace(in.ID))
		} else if st := s.store(); st != nil {
			var live boundedstore.DeploymentInspection
			live, err = st.InspectLiveStore(ctx, s.dataDir)
			if err == nil {
				value = map[string]any{
					"action":   assembly.ActionDirectOpen,
					"live":     true,
					"store_id": st.StoreID(),
					"system":   s.control.SystemID(),
					"semantic": s.product.SemanticStatus(),
					"inspect":  live,
				}
			}
		} else {
			value = map[string]any{
				"live":     true,
				"system":   s.control.SystemID(),
				"semantic": s.product.SemanticStatus(),
			}
		}

	case "forget-propose":
		var in contract.ForgetRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid forget-propose request", http.StatusBadRequest)
			return
		}
		value, err = s.product.ProposeForget(ctx, in)

	case "forget-status":
		var in struct {
			ID string `json:"id"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if dErr := dec.Decode(&in); dErr != nil {
			http.Error(w, "invalid forget-status request", http.StatusBadRequest)
			return
		}
		value, err = s.product.ForgetStatus(ctx, in.ID)

	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, contract.ErrForgetConflict) {
			code = http.StatusConflict
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
