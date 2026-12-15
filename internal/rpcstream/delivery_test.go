package rpcstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestQueuedRelayHoldsLeaseThroughFinalVerification(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	scope := testScope(t)
	var mu sync.Mutex
	var actions []string
	var revoked bool
	pulse := make(chan struct{}, 4)
	verify := func(ctx context.Context, in contract.DeliveryLeaseRequest) (contract.DeliveryLeaseResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		actions = append(actions, in.Action)
		if in.Action == "acquire" {
			if in.PurgeInputTargets != nil || in.LeaseID != "" {
				t.Error("wrong grant scope")
			}
		} else if in.PurgeInputTargets != nil || in.LeaseID != "opaque-id" {
			t.Error("relay sent a basis instead of the grant id")
		}
		if in.Action == "renew" {
			select {
			case pulse <- struct{}{}:
			default:
			}
		}
		if in.Action == "reverify" && revoked {
			return contract.DeliveryLeaseResponse{}, errors.New("source changed")
		}
		return contract.DeliveryLeaseResponse{OK: true, LeaseID: "opaque-id", ExpiresAtUnixMs: time.Now().Add(15 * time.Second).UnixMilli()}, nil
	}
	scope.Delivery = verify
	server := mcp.NewServer(&mcp.Implementation{Name: "relay-test", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "ownward_read", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		c, e := FromContext(ctx).Resolve(req.Params.Name, req.Params.Arguments)
		if e != nil {
			return nil, e
		}
		res, e := c.Result(ctx, func(w io.Writer) error { _, e := io.WriteString(w, `{"content":"synthetic retained text"}`); return e }, nil)
		if e == nil {
			c.acquire = func(ctx context.Context) (contract.DeliveryLeaseResponse, error) {
				return verify(ctx, contract.DeliveryLeaseRequest{Action: contract.DeliveryLeaseAcquire})
			}
		}
		return res, e
	})
	h := HTTP(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{JSONResponse: true}), t.TempDir(), scope.Budget, scope.Disk, 64)
	defer h.Close()
	h.Delivery = verify
	server.AddReceivingMiddleware(h.Middleware)
	host := httptest.NewServer(h)
	defer host.Close()
	client, e := mcp.NewClient(&mcp.Implementation{Name: "connector", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: host.URL + ProductRelayPath, HTTPClient: &http.Client{Transport: &RoundTripper{Scope: scope, Next: host.Client().Transport}}, DisableStandaloneSSE: true}, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer client.Close()
	_, c, e := scope.Project(ctx, strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"ownward_read","arguments":{"id":"source"}}}`))
	if e != nil {
		t.Fatal(e)
	}
	result, e := client.CallTool(ctx, &mcp.CallToolParams{Name: c.Tool, Arguments: c.InputReference()})
	if e != nil || result.IsError {
		t.Fatal(e, result)
	}
	for n := 0; n < 2; n++ {
		select {
		case <-pulse:
		case <-ctx.Done():
			t.Fatal("queued result lost heartbeat")
		}
	}
	mu.Lock()
	for _, a := range actions {
		if a == "release" {
			t.Fatal("released before queued material closed")
		}
	}
	revoked = true
	mu.Unlock()
	raw, e := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "result": result})
	if e != nil {
		t.Fatal(e)
	}
	var out bytes.Buffer
	if e = c.Expand(ctx, &out, raw); e != nil {
		t.Fatal(e)
	}
	if !json.Valid(out.Bytes()) || strings.Contains(out.String(), "synthetic retained text") || !strings.Contains(out.String(), `"isError":true`) {
		t.Fatalf("invalid stale frame %s", &out)
	}
	c.Close()
	mu.Lock()
	defer mu.Unlock()
	if actions[0] != "acquire" || actions[len(actions)-2] != "reverify" || actions[len(actions)-1] != "release" {
		t.Fatal(actions)
	}
}

func TestBoundedFIFOReleasesCancelledWaiter(t *testing.T) {
	q := callQueue{backlog: 2}
	var active []*callTicket
	for i := 0; i < httpCallSlots; i++ {
		active = append(active, q.enter())
	}
	first, next := q.enter(), q.enter()
	if first == nil || next == nil || q.enter() != nil {
		t.Fatal("wrong queue bound")
	}
	q.leave(first)
	last := q.enter()
	if last == nil {
		t.Fatal("cancelled waiter retained capacity")
	}
	q.leave(active[0])
	select {
	case <-next.ready:
	default:
		t.Fatal("earliest live waiter not admitted")
	}
	select {
	case <-last.ready:
		t.Fatal("later waiter bypassed")
	default:
	}
	q.leave(next)
	<-last.ready
	q.leave(last)
	for _, a := range active[1:] {
		q.leave(a)
	}
	if q.active != 0 || len(q.wait) != 0 {
		t.Fatal("queue did not drain")
	}
}

type pausedFrame struct {
	bytes.Buffer
	started chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (w *pausedFrame) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started); <-w.resume })
	return w.Buffer.Write(p)
}

func (w *pausedFrame) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func TestRetainedFrameFinishesBeforeMaterialCleanup(t *testing.T) {
	scope := testScope(t)
	defer scope.Close()
	ctx := context.Background()
	_, call, err := scope.Project(ctx, strings.NewReader(`{"jsonrpc":"2.0","method":"tools/call","id":7,"params":{"name":"ownward_read","arguments":{"id":"source"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	var cleanup func() error
	retain := func(f func() error) (func() error, error) { cleanup = f; return f, nil }
	build := func(dst io.Writer) error { _, e := io.WriteString(dst, `{"text":"retained"}`); return e }
	if _, err := call.Result(ctx, build, nil, retain); err != nil {
		t.Fatal(err)
	}
	out, err := call.Result(ctx, build, nil, retain)
	if err != nil {
		t.Fatal(err)
	}
	var arguments bytes.Buffer
	if err := call.Arguments.Copy(&arguments); err != nil || !strings.Contains(arguments.String(), "source") {
		t.Fatalf("replacing an output lost its input: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "result": out})
	if err != nil {
		t.Fatal(err)
	}
	frame := &pausedFrame{started: make(chan struct{}), resume: make(chan struct{})}
	finished := make(chan error, 1)
	go func() { finished <- call.Expand(ctx, frame, raw) }()
	select {
	case <-frame.started:
	case err := <-finished:
		t.Fatalf("frame failed before delivery: %v", err)
	case <-time.After(time.Second):
		t.Fatal("frame did not start")
	}
	cleared := make(chan error, 1)
	go func() { cleared <- cleanup() }()
	select {
	case <-cleared:
		close(frame.resume)
		<-finished
		t.Fatal("cleanup finished in the middle of an admitted frame")
	case <-time.After(40 * time.Millisecond):
	}
	close(frame.resume)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if err := <-cleared; err != nil {
		t.Fatal(err)
	}
	if !json.Valid(frame.Bytes()) || !strings.Contains(frame.String(), "retained") {
		t.Fatal("partial result")
	}
}

type observedBody struct {
	io.Reader
	read chan struct{}
	once sync.Once
}

func (b *observedBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.read) })
	return b.Reader.Read(p)
}
func (b *observedBody) Close() error { return nil }

type interruptedBody struct{ cancel context.CancelFunc }

func (b interruptedBody) Read([]byte) (int, error) {
	if b.cancel != nil {
		b.cancel()
	}
	return 0, io.ErrUnexpectedEOF
}

func TestHTTPInterruptedInput(t *testing.T) {
	scope := testScope(t)
	defer scope.Close()
	bridge := HTTP(http.NotFoundHandler(), scope.Dir, scope.Budget, scope.Disk, 1)
	defer bridge.Close()

	check := func(ctx context.Context, body interruptedBody, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		bridge.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, ProductPath, body))
		if w.Code != want {
			t.Fatalf("interrupted input: got %d, want %d", w.Code, want)
		}
	}
	check(t.Context(), interruptedBody{}, http.StatusBadRequest)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	check(ctx, interruptedBody{cancel}, http.StatusServiceUnavailable)
}

func TestQueuedProductClassifiedButNotExecuted(t *testing.T) {
	scope := testScope(t)
	defer scope.Close()
	arrived := make(chan struct{}, httpCallSlots)
	release := make(chan struct{})
	bridge := HTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- struct{}{}
		<-release
		w.WriteHeader(http.StatusNoContent)
	}), scope.Dir, scope.Budget, scope.Disk, 1)
	defer bridge.Close()
	const frame = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	var serving sync.WaitGroup
	defer func() { close(release); serving.Wait() }()
	for i := 0; i < httpCallSlots; i++ {
		serving.Add(1)
		go func() {
			defer serving.Done()
			bridge.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, ProductPath, strings.NewReader(frame)))
		}()
	}
	for i := 0; i < httpCallSlots; i++ {
		select {
		case <-arrived:
		case <-time.After(time.Second):
			t.Fatal("running request did not enter")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := &observedBody{Reader: strings.NewReader(frame), read: make(chan struct{})}
	req := httptest.NewRequest(http.MethodPost, ProductPath, b).WithContext(ctx)
	done := make(chan int, 1)
	go func() { w := httptest.NewRecorder(); bridge.ServeHTTP(w, req); done <- w.Code }()
	select {
	case <-b.read:
	case <-time.After(time.Second):
		t.Fatal("queued product did not read its frame")
	}
	select {
	case <-arrived:
		t.Fatal("queued request executed before admission")
	default:
	}
	full := httptest.NewRecorder()
	waiting := &observedBody{Reader: strings.NewReader(frame), read: make(chan struct{})}
	bridge.ServeHTTP(full, httptest.NewRequest(http.MethodPost, ProductPath, waiting))
	if full.Code != http.StatusServiceUnavailable {
		t.Fatal(full.Code)
	}
	select {
	case <-waiting.read:
		t.Fatal("saturated queue consumed rejected frame")
	default:
	}
	cancel()
	select {
	case code := <-done:
		if code != http.StatusServiceUnavailable {
			t.Fatal(code)
		}
	case <-time.After(time.Second):
		t.Fatal("queued cancellation hung")
	}
}

func TestRegistrationFailureDoesNotEndStdio(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s := testScope(t)
	s.Delivery = func(context.Context, contract.DeliveryLeaseRequest) (contract.DeliveryLeaseResponse, error) {
		return contract.DeliveryLeaseResponse{}, errors.New("hold unavailable")
	}
	i, w := io.Pipe()
	r, o := io.Pipe()
	defer w.Close()
	defer r.Close()
	c, e := (&IO{Scope: s, Reader: i, Writer: o}).Connect(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	go func() {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ownward_purge","arguments":{"action":"execute","scope":"span_redact","targets":[{"id":"A","expected_revision":1,"spans":[{"selector":{"exact":"record"}}]}]}}}
{"jsonrpc":"2.0","id":2,"method":"ping"}
`)
	}()
	var reply struct {
		ID     int
		Result struct{ IsError bool }
	}
	line, err := bufio.NewReader(r).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	if e := json.Unmarshal(line, &reply); e != nil || reply.ID != 1 || !reply.Result.IsError {
		t.Fatal(reply, e)
	}
	if msg, err := c.Read(ctx); err != nil || msg == nil {
		t.Fatal("lost subsequent call", err)
	}
}
