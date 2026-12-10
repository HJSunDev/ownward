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

func (s controlHTTPServer) DeliveryEndpointReady() {
	if st := s.store(); st != nil {
		st.DeliveryEndpointReady()
	}
}

func (s controlHTTPServer) HasPendingPurge(ctx context.Context) bool {
	st := s.store()
	if st == nil {
		return false
	}
	pending, err := st.HasPendingPurge(ctx)
	if err != nil {
		return true
	}
	return pending
}

func (s controlHTTPServer) TryBeginShutdown(ctx context.Context) (bool, error) {
	st := s.store()
	stopStore := func() (bool, error) {
		if st == nil {
			return true, nil
		}
		return st.TryBeginShutdown(ctx)
	}
	if s.control != nil {
		return s.control.TryBeginStop(stopStore)
	}
	return stopStore()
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

func (s controlHTTPServer) HTTPHandler() http.Handler {
	if server, ok := s.server.(interface{ MCP() *mcp.Server }); ok {
		server.MCP().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if call, ok := req.(*mcp.CallToolRequest); ok && isMutatingToolCall(ctx, call) {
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
			var in contract.DeliveryLeaseRequest
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&in); err != nil {
				http.Error(w, "invalid delivery verification request", http.StatusBadRequest)
				return
			}
			act := strings.TrimSpace(in.Action)
			switch act {
			case "":
				if strings.TrimSpace(in.Token) == "" {
					http.Error(w, "invalid delivery verification request", http.StatusBadRequest)
					return
				}
			case contract.DeliveryLeaseAcquire:
				if strings.TrimSpace(in.Token) == "" || in.LeaseID != "" {
					http.Error(w, "invalid delivery acquire request", http.StatusBadRequest)
					return
				}
			case contract.DeliveryLeaseRenew, contract.DeliveryLeaseReverify, contract.DeliveryLeaseRelease:
				if strings.TrimSpace(in.LeaseID) == "" {
					http.Error(w, "invalid delivery lease request", http.StatusBadRequest)
					return
				}
			default:
				http.Error(w, "unknown delivery lease action", http.StatusBadRequest)
				return
			}
			boundCtx, finish, bErr := s.control.Begin(ctx, contract.ReadPermission)
			if bErr != nil {
				http.Error(w, bErr.Error(), http.StatusForbidden)
				return
			}
			resp, vErr := st.VerifyDeliveryLease(boundCtx, in)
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
			_ = json.NewEncoder(w).Encode(resp)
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
				code := http.StatusInternalServerError
				if errors.Is(err, contract.ErrPurgeCleanupDeferred) {
					code = http.StatusConflict
				}
				http.Error(w, err.Error(), code)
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
