package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/adapter/localowner"
	"github.com/HJSunDev/ownward/internal/adapter/ownerwindow"
	"github.com/HJSunDev/ownward/internal/assembly"
	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/domain"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const principalHeader = "X-Ownward-Principal"
const controlPrefix = "/__ownward/control/"
const upgradeSessionHeader = "X-Ownward-Upgrade-Session"
const upgradeFenceHeader = "X-Ownward-Upgrade-Fence"

func (s controlHTTPServer) previewAsset(ctx context.Context, v contract.AssetVersion) (domain.Information, error) {
	if bounded, ok := s.kernel.(interface {
		PreviewInformation(context.Context, string, uint64) (domain.Information, error)
	}); ok {
		return bounded.PreviewInformation(ctx, v.ID, v.Revision)
	}
	return s.kernel.Read(ctx, v.ID)
}

// 只定位本机受保护恢复通道；不是体系或主体身份。
func ownerRecoveryScope(dataDir string) string {
	scope, _ := localowner.DataScope(dataDir)
	return scope
}

type controlHTTPServer struct {
	server          httpMCPServer
	control         *informationcontrol.Control
	product         *informationcontrol.Product
	kernel          contract.ProductCapability
	runtime         *assembly.Runtime
	vault           localowner.Vault
	recovery        string
	generation      func() uint64
	window          *ownerwindow.Server
	dataDir         string
	admitting       *atomic.Bool
	serviceIdentity string
	publishAdmitted func() error
}

func (s controlHTTPServer) isAdmitting() bool {
	return s.admitting == nil || s.admitting.Load()
}

func (s controlHTTPServer) store() *boundedstore.Store {
	if s.runtime == nil {
		return nil
	}
	st := s.runtime.Streaming()
	if st == nil {
		return nil
	}
	return st.Store
}

func (s controlHTTPServer) StoreID() string {
	if st := s.store(); st != nil {
		return st.StoreID()
	}
	return ""
}

func (s *controlHTTPServer) SetPublishAdmitted(fn func() error) {
	s.publishAdmitted = fn
}

func (s controlHTTPServer) IsAdmitting() bool {
	return s.isAdmitting()
}

func isProbeAllowedPath(method, path string) bool {
	switch path {
	case sharedMCPStatusPath, controlPrefix + "identity", controlPrefix + "inspect":
		return method == http.MethodGet
	case controlPrefix + "admit", controlPrefix + "upgrade/sync-activation", sharedMCPShutdownPath:
		return method == http.MethodPost
	default:
		return false
	}
}

// 独立恢复通道只在当前 OS 用户受保护的凭据区交付；服务启动令牌没有恢复权。
func (s *controlHTTPServer) prepareRecovery(scope string) error {
	vault, err := localowner.Default()
	if err != nil {
		return err
	}
	vault.Scope = scope
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return err
	}
	s.vault, s.recovery = vault, hex.EncodeToString(token[:])
	return vault.Save(scope, "owner-recovery", s.recovery)
}

func (s controlHTTPServer) HTTPHandler() http.Handler {
	// MCP 会话上下文来自初始化；身份必须取当前 HTTP 请求，不能缓存首个请求的授权。
	if server, ok := s.server.(interface{ MCP() *mcp.Server }); ok {
		server.MCP().AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				credential := ""
				if call, ok := req.(*mcp.CallToolRequest); ok && isAssetMutation(call.Params.Name) {
					if id, ok := call.Params.Meta["ownward/operation"].(string); ok {
						generation, _ := strconv.ParseUint(fmt.Sprint(call.Params.Meta["ownward/generation"]), 10, 64)
						ctx = contract.WithOperation(ctx, contract.OperationIdentity{ID: id, Generation: generation, Kind: call.Params.Name, Digest: mutationDigest(call.Params.Name, call.Params.Arguments)})
					}
				}
				if extra := req.GetExtra(); extra != nil {
					credential = extra.Header.Get(principalHeader)
					if call, ok := req.(*mcp.CallToolRequest); ok && isAssetMutation(call.Params.Name) && extra.Header.Get("X-Ownward-Operation") != "" {
						generation, _ := strconv.ParseUint(extra.Header.Get("X-Ownward-Generation"), 10, 64)
						ctx = contract.WithOperation(ctx, contract.OperationIdentity{ID: extra.Header.Get("X-Ownward-Operation"), Generation: generation, Kind: call.Params.Name, Digest: mutationDigest(call.Params.Name, call.Params.Arguments)})
					}
				}
				return next(informationcontrol.Authenticate(ctx, credential), method, req)
			}
		})
	}
	next := s.server.HTTPHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			http.Error(w, "origin not supported", 403)
			return
		}
		if !s.isAdmitting() && !isProbeAllowedPath(r.Method, r.URL.Path) {
			http.Error(w, "service probing, not yet admitting", http.StatusServiceUnavailable)
			return
		}
		ctx := informationcontrol.Authenticate(r.Context(), r.Header.Get(principalHeader))
		r = r.WithContext(ctx)
		if !strings.HasPrefix(r.URL.Path, controlPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		if handled := s.handleLocalLifecycleControl(w, r, ctx); handled {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == controlPrefix+"draft-work" {
			if r.Method != http.MethodPost || s.window == nil {
				http.NotFound(w, r)
				return
			}
			var in contract.AgentDraftRequest
			d := json.NewDecoder(http.MaxBytesReader(w, r.Body, contract.OwnerRequestBytes))
			d.DisallowUnknownFields()
			if e := d.Decode(&in); e != nil {
				http.Error(w, "invalid draft request", 400)
				return
			}
			out, e := s.window.View.DraftWork(ctx, in)
			if e == nil {
				e = s.window.View.CheckDraftWork(ctx, in, out.Handle)
			}
			if e != nil {
				http.Error(w, e.Error(), 403)
				return
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		var input struct {
			Name     string `json:"name"`
			ID       string `json:"id"`
			Accept   bool   `json:"accept"`
			Decision string `json:"decision"`
		}
		if r.Method == http.MethodPost {
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&input); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
		} else if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var value any
		var err error
		switch strings.TrimPrefix(r.URL.Path, controlPrefix) {
		case "owner-window":
			if r.Method != http.MethodPost || s.window == nil {
				http.NotFound(w, r)
				return
			}
			var entry string
			entry, err = s.window.Bootstrap(r.Context(), r.Header.Get(principalHeader))
			value = map[string]string{"entry": entry}
		case "identity":
			value = map[string]string{"system_id": s.control.SystemID()}
		case "generation":
			if _, err = s.control.Self(ctx); err == nil {
				if s.generation != nil {
					value = map[string]uint64{"generation": s.generation()}
				} else if k, ok := s.kernel.(interface{ OperationGeneration() uint64 }); ok {
					value = map[string]uint64{"generation": k.OperationGeneration()}
				}
			}
		case "recover":
			provided := r.Header.Get(principalHeader)
			if r.Method != http.MethodPost || s.recovery == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(s.recovery)) != 1 {
				http.Error(w, "recovery requires protected owner channel", http.StatusForbidden)
				return
			}
			var token string
			if s.control.SystemID() == "" {
				token, err = s.control.InitializeOwner("所有者")
			} else {
				token, err = s.control.RecoverOwner()
			}
			if err == nil {
				err = s.vault.Save(s.control.SystemID(), "owner", token)
			}
			value = map[string]string{"system_id": s.control.SystemID()}
		case "enroll":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", 405)
				return
			}
			var p contract.Principal
			var token string
			p, token, err = s.control.Enroll(ctx, input.Name)
			// 仅私密连接器端点接收凭据，永不作为模型工具输出。
			value = struct {
				Principal  contract.Principal `json:"principal"`
				Credential string             `json:"credential"`
			}{p, token}
		case "self":
			value, err = s.control.Self(ctx)
		case "reissue":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", 405)
				return
			}
			var token string
			token, err = s.control.Reissue(ctx, input.ID)
			value = map[string]string{"credential": token}
		case "decide":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", 405)
				return
			}
			value, err = s.product.DecideVersion(ctx, input.ID, input.Decision, input.Accept)
		case "receipt":
			value, err = s.product.Receipt(ctx, input.ID)
		case "preview":
			if _, _, err = s.control.Begin(ctx, contract.ManagePermission); err == nil {
				var op contract.ManagementReceipt
				op, err = s.product.Receipt(ctx, input.ID)
				if err == nil {
					value, err = s.preview(ctx, op)
				}
			}
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(value)
	})
}

func (s controlHTTPServer) preview(ctx context.Context, op contract.ManagementReceipt) (map[string]string, error) {
	bound, finish, err := s.control.Begin(ctx, contract.ManagePermission)
	if err != nil {
		return nil, err
	}
	ctx = bound
	var text string
	if op.Request.Operation == "permissions" {
		p, err := s.control.Principal(ctx, op.Request.SubjectID)
		if err != nil {
			return nil, err
		}
		name := p.Name
		if name == "" {
			return nil, errors.New("接入者已不存在")
		}
		text = "将“" + name + "”的权限调整为："
		for _, p := range op.Request.Permissions {
			switch p {
			case contract.ReadPermission:
				text += "查看全部资料；"
			case contract.MaintainPermission:
				text += "维护资料；"
			case contract.ManagePermission:
				text += "管理连接与遗忘资料；"
			}
		}
		if len(op.Request.Permissions) == 0 {
			text = "收回“" + name + "”的全部访问权限。"
		} else {
			text += "权限持续到你收回。"
		}
	} else {
		text = "忘掉以下完整资料，并清理本体系中的相关副本：\n"
		for _, target := range op.Request.Targets {
			asset, err := s.previewAsset(ctx, target)
			if err != nil || asset.Revision != target.Revision {
				return nil, errors.New("资料已变化，请重新核对删除范围")
			}
			runes := []rune(asset.Content)
			if len(runes) > 240 {
				runes = append(runes[:240], []rune("…（整项删除）")...)
			}
			text += fmt.Sprintf("- %s\n  来源：%s %s；保存于 %s\n", string(runes), asset.Source.Actor, asset.Source.Ref, asset.CreatedAt.Format("2006-01-02 15:04"))
		}
		text += "已交付给其他系统或独立旧备份中的副本不会被远程删除。"
	}
	if err := finish(); err != nil {
		return nil, err
	}
	return map[string]string{"message": text, "decision": op.Decision}, nil
}

// handleLocalLifecycleControl serves strictly local-only (Bearer-protected, never
// remotely routed) inspection, admission, online rebuild, and Regime B upgrade
// coordination endpoints.
func (s controlHTTPServer) handleLocalLifecycleControl(w http.ResponseWriter, r *http.Request, ctx context.Context) bool {
	sub := strings.TrimPrefix(r.URL.Path, controlPrefix)
	switch sub {
	case "inspect":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		ins, err := st.InspectLiveStore(ctx, s.dataDir)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ins)
		return true

	case "admit":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		var in struct {
			OpID            string `json:"op_id"`
			TargetStoreID   string `json:"target_store_id"`
			ServiceIdentity string `json:"service_identity"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.TrimSpace(in.OpID) == "" {
			if err := st.AdmitDirectHandover(ctx, in.TargetStoreID, in.ServiceIdentity, s.serviceIdentity, func() error {
				if s.publishAdmitted != nil {
					if err := s.publishAdmitted(); err != nil {
						return err
					}
				}
				if s.admitting != nil {
					s.admitting.Store(true)
				}
				return nil
			}); err != nil {
				status := http.StatusInternalServerError
				if strings.Contains(err.Error(), "mismatch") {
					status = http.StatusConflict
				}
				http.Error(w, err.Error(), status)
				return true
			}
			_ = json.NewEncoder(w).Encode(boundedstore.AdmitResult{
				Admitted:  true,
				Finalized: true,
				Phase:     "direct",
			})
			return true
		}
		res, err := st.AdmitUpgrade(ctx, in.OpID, in.TargetStoreID, in.ServiceIdentity, s.isAdmitting, func() error {
			if s.publishAdmitted != nil {
				if err := s.publishAdmitted(); err != nil {
					return err
				}
			}
			if s.admitting != nil {
				s.admitting.Store(true)
			}
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return true
		}
		_ = json.NewEncoder(w).Encode(res)
		return true

	case "rebuild":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		if s.runtime == nil || s.runtime.Streaming() == nil {
			http.Error(w, "streaming runtime unavailable", http.StatusServiceUnavailable)
			return true
		}
		if s.control != nil && s.control.SystemID() != "" {
			bound, finish, err := s.control.Begin(ctx, contract.ManagePermission)
			if err != nil {
				http.Error(w, err.Error(), http.StatusForbidden)
				return true
			}
			ctx = bound
			if err := finish(); err != nil {
				http.Error(w, err.Error(), http.StatusForbidden)
				return true
			}
		}
		var in struct {
			Action string `json:"action"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimSpace(in.Action) {
		case "status":
			st, err := s.runtime.Streaming().RebuildStatus(ctx)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"active": st != nil, "state": st})
		case "cancel":
			cancelled, err := s.runtime.Streaming().CancelRebuild(ctx)
			if err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return true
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
				return true
			}
			_ = json.NewEncoder(w).Encode(counts)
		default:
			http.Error(w, "unknown rebuild action", http.StatusBadRequest)
		}
		return true

	case "upgrade/session":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		var req boundedstore.UpgradeJournal
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		if err := dec.Decode(&req); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return true
		}
		info, err := st.StartUpgradeSession(ctx, req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(info)
		return true

	case "upgrade/session/watch":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		sid := strings.TrimSpace(r.URL.Query().Get("id"))
		if sid == "" {
			http.Error(w, "missing session id", http.StatusBadRequest)
			return true
		}
		wait := 20 * time.Second
		if raw := r.URL.Query().Get("timeout_ms"); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms > 0 && ms <= 25000 {
				wait = time.Duration(ms) * time.Millisecond
			}
		}
		watchCtx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		revoked, err := st.WatchUpgradeSession(watchCtx, sid)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			if ctx.Err() != nil {
				return true
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"revoked": revoked, "timeout": !revoked && errors.Is(err, context.DeadlineExceeded)})
		return true

	case "upgrade/progress":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		var in struct {
			SessionID  string `json:"session_id"`
			FenceToken string `json:"fence_token"`
			NextPhase  string `json:"next_phase"`
			CopyState  string `json:"copy_state"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return true
		}
		if err := st.AdvanceUpgradeProgress(ctx, in.SessionID, in.FenceToken, in.NextPhase, in.CopyState); err != nil {
			if errors.Is(err, boundedstore.ErrSessionRevoked) {
				http.Error(w, err.Error(), http.StatusConflict)
				return true
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		return true

	case "upgrade/manifest-page":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		if err := st.VerifyUpgradeSessionActive(ctx, r.Header.Get(upgradeSessionHeader), r.Header.Get(upgradeFenceHeader)); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return true
		}
		var in struct {
			Cursor string `json:"cursor"`
			Limit  int    `json:"limit"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return true
		}
		items, nextCursor, writeSeq, err := st.ManifestDiffPage(ctx, in.Cursor, in.Limit)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items":     items,
			"next":      nextCursor,
			"write_seq": writeSeq,
		})
		return true

	case "upgrade/embedding-input":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		if err := st.VerifyUpgradeSessionActive(ctx, r.Header.Get(upgradeSessionHeader), r.Header.Get(upgradeFenceHeader)); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return true
		}
		var in struct {
			ID       string `json:"id"`
			Revision uint64 `json:"revision"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil || in.ID == "" || in.Revision == 0 {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return true
		}
		inp, err := st.ReadEmbeddingInput(ctx, in.ID, in.Revision, core.MaxRawEmbeddingBytes)
		if err != nil {
			code := http.StatusNotFound
			if !errors.Is(err, boundedstore.ErrNotFound) {
				code = http.StatusConflict
			}
			http.Error(w, err.Error(), code)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(inp)
		return true

	case "upgrade/commit":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		res, err := st.CommitUpgradeJournal(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
		return true

	case "upgrade/mark-entry-updated":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		var in struct {
			OpID string `json:"op_id"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return true
		}
		res, err := st.MarkUpgradeEntryUpdated(ctx, in.OpID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
		return true

	case "upgrade/sync-activation":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return true
		}
		st := s.store()
		if st == nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return true
		}
		var in struct {
			OpID       string                         `json:"op_id"`
			Activation boundedstore.UpgradeActivation `json:"activation"`
			EntryState string                         `json:"entry_state"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return true
		}
		res, err := st.SyncUpgradeActivation(ctx, in.OpID, in.Activation, in.EntryState)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
		return true
	}
	return false
}
