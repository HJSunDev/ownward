package rpcstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ProductPath         = "/mcp"
	ProductRelayPath    = "/mcp/stream"
	SemanticPath        = "/mcp/semantic"
	SemanticRelayPath   = "/mcp/semantic/stream"
	DeliveryLeaseHeader = "X-Ownward-Delivery-Lease"
	pageRelayHeader     = "X-Ownward-Forward-Semantic-Page"
	pageReceiptTrailer  = "X-Ownward-Delivered-Page"
	pageAckMediaType    = "application/vnd.ownward.semantic-page-receipt"
)

type scopeKey struct{}

func FromContext(ctx context.Context) *Scope { s, _ := ctx.Value(scopeKey{}).(*Scope); return s }
func WithScope(ctx context.Context, s *Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, s)
}

// HTTP 在现有认证中间件之后、SDK之前装配。非POST会话操作仍由SDK处理。
func HTTP(next http.Handler, dir string, budget *resourcebudget.Budget, disk *resourcebudget.Disk, backlog int, semanticPanel ...bool) *HTTPBridge {
	semantic := len(semanticPanel) != 0 && semanticPanel[0]
	reserve := int64(httpCallSlots * streamjson.HTTPFrameScratch)
	if !semantic {
		reserve += int64(backlog) * streamjson.WaitingFrameScratch
	}
	bridge := &HTTPBridge{active: map[string]context.Context{}, budget: budget, inputBytes: reserve}
	bridge.prepareInput()
	queue := callQueue{backlog: backlog}
	bridge.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrival := time.Now()
		// The stdio relay acknowledges a completed page on this already
		// authenticated transport. No model-facing tool or control route is added.
		if r.Header.Get("Content-Type") == pageAckMediaType {
			if r.Method != http.MethodPost || len(r.Header.Values("Origin")) > 0 || bridge.ConfirmSemanticPage == nil {
				http.Error(w, "unsupported receipt", http.StatusForbidden)
				return
			}
			receipt, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
			r.Body.Close()
			if e != nil || len(receipt) == 0 {
				http.Error(w, "invalid receipt", http.StatusBadRequest)
				return
			}
			if e = bridge.ConfirmSemanticPage(r.Context(), string(receipt)); e != nil {
				http.Error(w, "stale page receipt", http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		admission := queue.enter()
		if admission == nil {
			http.Error(w, "在途请求已满", http.StatusServiceUnavailable)
			return
		}
		s := newScope(dir, budget, disk)
		s.Delivery = bridge.Delivery
		s.PinDelivery = bridge.PinDelivery

		s.drained = func() { queue.leave(admission) }
		defer s.Close()
		if semantic {
			if err := admission.wait(r.Context()); err != nil {
				http.Error(w, "请求等待已结束", http.StatusServiceUnavailable)
				return
			}
		}
		doc, err := bridge.parse(s, r.Context(), r.Body, !semantic && admission.queued)
		r.Body.Close()
		var body []byte
		var call *Call
		if err == nil {
			body, call, err = s.projectDocument(r.Context(), doc, arrival, admission)
		}
		if err != nil {
			var refused *rejectedCall
			// A canceled request can surface as an interrupted body read or parse error.
			if r.Context().Err() != nil || errors.Is(err, errInputBusy) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				http.Error(w, "请求等待已结束或工作区暂不可用", http.StatusServiceUnavailable)
			} else if errors.As(err, &refused) {
				w.Header().Set("Content-Type", "application/json")
				_ = failedFrame(w, refused.id, "本次调用无法受理，请核对参数或稍后重试")
			} else {
				http.Error(w, "无效或无法暂存的RPC输入", http.StatusBadRequest)
			}
			return
		}
		work := r.Context()
		if call != nil {
			var cancel context.CancelFunc
			work, cancel = call.WorkContext(work)
			defer cancel()
		}
		if work.Err() != nil {
			http.Error(w, "请求等待已结束", http.StatusServiceUnavailable)
			return
		}
		projected := r.Clone(WithScope(resourcebudget.WithDisk(work, disk), s))
		var nonce [32]byte
		if _, err = rand.Read(nonce[:]); err != nil {
			http.Error(w, "无法绑定请求", 500)
			return
		}
		key := hex.EncodeToString(nonce[:])
		bridge.mu.Lock()
		bridge.active[key] = projected.Context()
		bridge.mu.Unlock()
		defer func() { bridge.mu.Lock(); delete(bridge.active, key); bridge.mu.Unlock() }()
		projected.Header.Set(scopeHeader, key)
		projected.Body = io.NopCloser(bytes.NewReader(body))
		projected.ContentLength = int64(len(body))
		projected.Header.Set("Content-Length", "")
		capture := &response{header: make(http.Header), status: 200}
		next.ServeHTTP(capture, projected)
		if capture.err != nil {
			http.Error(w, "RPC输出超过信封预算", http.StatusInternalServerError)
			return
		}
		for k, values := range capture.header {
			if k == "Content-Length" {
				continue
			}
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		if call == nil || capture.status != 200 {
			w.WriteHeader(capture.status)
			_, _ = w.Write(capture.body.Bytes())
			return
		}
		// 网络写失败由HTTP上下文收敛；操作回执仍保留，原操作可以接续。
		relay := call.Tool == "ownward_semantic_work" && r.Header.Get(pageRelayHeader) == "1"
		if relay {
			w.Header().Add("Trailer", pageReceiptTrailer)
		}
		out := &deliveryWriter{ResponseWriter: w, status: capture.status, relay: r.URL.Path == ProductRelayPath || r.URL.Path == SemanticRelayPath}
		if err := call.Expand(r.Context(), out, capture.body.Bytes()); err != nil {
			if !out.started {
				w.Header().Set("Content-Type", "application/json")
				_ = failedFrame(w, call.ID, "结果交付前已失效或清理受阻，请核对当前状态")
			} else {
				panic(http.ErrAbortHandler)
			}
			return
		}
		if ticket := call.semanticPageReceipt(); ticket != "" {
			if relay {
				w.Header().Set(pageReceiptTrailer, ticket)
			} else {
				if err := http.NewResponseController(w).Flush(); err == nil {
					settle, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
					_ = call.confirmDelivered(settle)
					cancel()
				}
			}
		}
	})
	return bridge
}

type deliveryWriter struct {
	relay bool
	http.ResponseWriter
	status  int
	started bool
}

func (w *deliveryWriter) Write(p []byte) (int, error) {
	if !w.started {
		w.started = true
		w.WriteHeader(w.status)
	}
	return w.ResponseWriter.Write(p)
}

const scopeHeader = "X-Ownward-Local-Stream"

const httpCallSlots = 4

type callTicket struct {
	ready   chan struct{}
	running bool
	queued  bool // immutable: this ticket arrived without an execution slot
}

func (t *callTicket) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil || t == nil {
		return err
	}
	select {
	case <-t.ready:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

type callQueue struct {
	mu              sync.Mutex
	active, backlog int
	wait            []*callTicket
}

func (q *callQueue) enter() *callTicket {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.wait) >= q.backlog && q.active == httpCallSlots {
		return nil
	}
	t := &callTicket{ready: make(chan struct{})}
	if q.active < httpCallSlots {
		q.active++
		t.running = true
		close(t.ready)
	} else {
		t.queued = true
		q.wait = append(q.wait, t)
	}
	return t
}
func (q *callQueue) leave(t *callTicket) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !t.running {
		for i, v := range q.wait {
			if v == t {
				q.wait = append(q.wait[:i], q.wait[i+1:]...)
				break
			}
		}
		return
	}
	if len(q.wait) == 0 {
		q.active--
		return
	}
	next := q.wait[0]
	q.wait[0] = nil
	q.wait = q.wait[1:]
	next.running = true
	close(next.ready)
}

var errInputBusy = errors.New("输入工作区暂不可用")

// Scratch is reserved independently of the kernel workspaces.
func (b *HTTPBridge) prepareInput() bool {
	b.inputMu.Lock()
	defer b.inputMu.Unlock()
	if b.inputRelease == nil && !b.closed {
		b.inputRelease, _ = b.budget.TryAcquire(b.inputBytes)
	}
	return b.inputRelease != nil
}

func (b *HTTPBridge) parse(s *Scope, ctx context.Context, r io.Reader, waiting bool) (*streamjson.Document, error) {
	b.inputMu.RLock()
	if b.inputRelease == nil {
		b.inputMu.RUnlock()
		if !b.prepareInput() {
			return nil, errInputBusy
		}
		b.inputMu.RLock()
	}
	defer b.inputMu.RUnlock()
	if b.closed {
		return nil, errors.New("服务已关闭")
	}
	return streamjson.ParseHTTPFrame(resourcebudget.WithDisk(ctx, s.Disk), s.Dir, r, s.Budget, s.DiskBytes, waiting)
}

func (b *HTTPBridge) Close() {
	b.inputMu.Lock()
	defer b.inputMu.Unlock()
	b.closed = true
	if b.inputRelease != nil {
		b.inputRelease()
		b.inputRelease = nil
	}
}

type HTTPBridge struct {
	PinDelivery MaterialPin
	Delivery    func(context.Context, contract.DeliveryLeaseRequest) (contract.DeliveryLeaseResponse, error)

	inputBytes          int64
	budget              *resourcebudget.Budget
	inputMu             sync.RWMutex
	inputRelease        func()
	closed              bool
	ConfirmSemanticPage func(context.Context, string) error
	handler             http.Handler
	mu                  sync.Mutex
	active              map[string]context.Context
}

func (b *HTTPBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) { b.handler.ServeHTTP(w, r) }

// SDK 会话上下文来自初始化；每次工具调用须恢复本次认证HTTP请求的上下文。
func (b *HTTPBridge) Middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
		extra := request.GetExtra()
		if extra == nil || extra.Header == nil {
			return next(ctx, method, request)
		}
		b.mu.Lock()
		current := b.active[extra.Header.Get(scopeHeader)]
		b.mu.Unlock()
		if current == nil {
			return nil, errors.New("流式HTTP请求已结束或未绑定")
		}
		combined, cancel := context.WithCancel(current)
		defer cancel()
		stop := context.AfterFunc(ctx, cancel)
		defer stop()
		return next(combined, method, request)
	}
}

type response struct {
	header  http.Header
	status  int
	body    limitBuffer
	err     error
	started bool
}

func (r *response) Header() http.Header { return r.header }
func (r *response) WriteHeader(status int) {
	if !r.started {
		r.status = status
		r.started = true
	}
}
func (r *response) Write(p []byte) (int, error) {
	r.started = true
	n, err := r.body.Write(p)
	if err != nil {
		r.err = err
	}
	return n, err
}
func (r *response) Flush() {}
