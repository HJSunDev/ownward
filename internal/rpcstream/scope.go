package rpcstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/HJSunDev/ownward/internal/contract"

	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/HJSunDev/ownward/internal/streamjson"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const EnvelopeBytes = 64 * 1024
const inputField = "_ownward_local_input"
const outputField = "_ownward_local_output"

// RPC身份沿用SDK的逻辑值；字符串转义和数值编码不构成不同调用。
func rpcIdentity(raw json.RawMessage) (jsonrpc.ID, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return jsonrpc.ID{}, err
	}
	id, err := jsonrpc.MakeID(value)
	if err != nil || !id.IsValid() {
		return jsonrpc.ID{}, errors.New("无效RPC调用身份")
	}
	return id, nil
}

func sameRPCIdentity(a, b json.RawMessage) bool {
	x, err := rpcIdentity(a)
	if err != nil {
		return false
	}
	y, err := rpcIdentity(b)
	return err == nil && x == y
}

// Scope 只属于一个已认证连接。引用不包含文件路径，不能跨连接解析。
type Scope struct {
	pageWrite        sync.Mutex
	Dir              string
	Budget           *resourcebudget.Budget
	DiskBytes        int64
	Disk             *resourcebudget.Disk
	Delivery         func(context.Context, contract.DeliveryLeaseRequest) (contract.DeliveryLeaseResponse, error)
	PinDelivery      MaterialPin
	RetryCall        func(ctx context.Context, call *Call) error
	BeforeExpandHook func(tool string)
	mu               sync.Mutex
	drained          func()
	calls            map[string]*Call
	closed           bool
}

type outputGate struct {
	sync.Mutex
	pinned bool
}

const accessStampHeader = "X-Ownward-Access-Stamp"

type Call struct {
	accessStamp   string
	forwarded     bool
	jobs          *contract.DeliveryJobs
	pageDelivered bool
	pageReceipt   string
	confirmPage   func(context.Context) error
	ctx           context.Context
	cancel        context.CancelFunc
	Scope         *Scope
	Tool          string
	ID            json.RawMessage
	Arguments     streamjson.Node
	input, output *streamjson.Document
	outputNode    streamjson.Node
	token         string
	acquire       contract.AcquireDelivery
	hold          *deliveryHold
	outputGate    *outputGate
	lostOutput    bool
	workDeadline  time.Time
	check         func() error
	serverRetry   func(context.Context) error
	inputClose    func() error
	retryingClose bool
	mu            sync.Mutex
	closed        bool
	releaseOutput func() error
}

// FinishResult 只在原件成功释放后移交输出和确认权。
func (c *Call) FinishResult(r *contract.StreamResult, buildErr error) error {
	resourcebudget.CloseInto(&buildErr, r.Close)
	c.mu.Lock()
	defer c.mu.Unlock()
	if buildErr != nil {
		if e := c.discardOutputLocked(); e != nil {
			c.scheduleCleanupLocked()
			return errors.Join(buildErr, e)
		}
		return buildErr
	}
	c.pageDelivered = false
	c.pageReceipt, c.confirmPage = r.PageReceipt, r.ConfirmPage
	c.acquire, c.accessStamp = r.AcquireDelivery, r.AccessStamp
	return nil
}
func (c *Call) semanticPageReceipt() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.pageDelivered {
		return ""
	}
	return c.pageReceipt
}
func (c *Call) confirmDelivered(ctx context.Context) error {
	c.mu.Lock()
	fn := c.confirmPage
	c.confirmPage = nil
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

// OwnedArguments 借用已解析并由调用方负责持有、登记和关闭的参数。
type OwnedArguments struct{ streamjson.RawSource }

func (c *Call) Execute(ctx context.Context, service contract.StreamingProduct) (*contract.StreamResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("调用已经关闭")
	}
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	return service.ExecuteStream(work, contract.StreamRequest{Operation: c.Tool, Arguments: OwnedArguments{streamjson.RawSource{Node: c.Arguments}}})
}

func (c *Call) InputReference() map[string]string {
	return map[string]string{inputField: c.token}
}

func (c *Call) SetServerRetry(fn func(context.Context) error) {
	c.mu.Lock()
	c.serverRetry = fn
	c.mu.Unlock()
}

func RepeatableReadTool(name string) bool {
	switch name {
	case "ownward_rules", "ownward_check", "ownward_read", "ownward_search", "ownward_navigate", "ownward_evidence_search", "ownward_evidence_read":
		return true
	}
	return false
}

func New(dir string, budget *resourcebudget.Budget, diskBytes int64) *Scope {
	return newScope(dir, budget, resourcebudget.NewDisk(diskBytes))
}

func newScope(dir string, budget *resourcebudget.Budget, disk *resourcebudget.Disk) *Scope {
	return &Scope{Dir: dir, Budget: budget, DiskBytes: disk.Limit(), Disk: disk, calls: map[string]*Call{}}
}

func (s *Scope) Close() error {
	s.mu.Lock()
	s.closed = true
	calls := make([]*Call, 0, len(s.calls))
	for _, c := range s.calls {
		calls = append(calls, c)
	}
	s.mu.Unlock()
	var err error
	for _, c := range calls {
		err = errors.Join(err, c.Close())
	}
	s.releaseDrained()
	return err
}

func (s *Scope) releaseDrained() {
	s.mu.Lock()
	var done func()
	if s.closed && len(s.calls) == 0 {
		done, s.drained = s.drained, nil
	}
	s.mu.Unlock()
	if done != nil {
		done()
	}
}

func (c *Call) closeInputLocked() error {
	if c.inputClose != nil {
		if err := c.inputClose(); err != nil {
			return err
		}
		c.inputClose = nil
		return nil
	}
	if c.input != nil {
		return c.input.Close()
	}
	return nil
}

func (c *Call) Close() error {
	c.cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	err := c.disposeLocked()
	if err != nil {
		c.scheduleCleanupLocked()
	}
	return err
}
func (c *Call) scheduleCleanupLocked() {
	if c.retryingClose {
		return
	}
	c.retryingClose = true
	go resourcebudget.RetryClose(func() error {
		c.mu.Lock()
		defer c.mu.Unlock()
		err := c.disposeLocked()
		if err == nil {
			c.retryingClose = false
		}
		return err
	})
}

func (c *Call) disposeLocked() error {
	if err := errors.Join(c.closeInputLocked(), c.discardOutputLocked()); err != nil {
		return err
	}
	if !c.closed {
		return nil
	}
	c.Scope.mu.Lock()
	if c.Scope.calls[c.token] == c {
		delete(c.Scope.calls, c.token)
	}
	c.Scope.mu.Unlock()
	c.Scope.releaseDrained()
	return nil
}

func (c *Call) retainPurgeInput() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("调用已经关闭")
	}
	var err error
	c.inputClose, err = OwnInput(c.ctx, c.Tool, c.input, c.Arguments, c.Scope.Delivery, c.Scope.PinDelivery, func() { _ = c.Close() })
	return err
}

type limitBuffer struct{ bytes.Buffer }

func (b *limitBuffer) Write(p []byte) (int, error) {
	if len(p) > EnvelopeBytes-b.Len() {
		return 0, errors.New("RPC信封超过64KiB")
	}
	return b.Buffer.Write(p)
}
func literal(v any) func(io.Writer) error {
	return func(w io.Writer) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		return err
	}
}

// Project 在外部字节进入 SDK 前执行。外部同名字段始终作为原参数保存，不能取得内部引用。
func (s *Scope) Project(ctx context.Context, r io.Reader) ([]byte, *Call, error) {
	arrival := time.Now()
	release, ok := s.Budget.TryAcquire(streamjson.FrameScratchBytes)
	if !ok {
		return nil, nil, errInputBusy
	}
	defer release()
	return s.project(ctx, r, arrival)
}

func (s *Scope) project(ctx context.Context, r io.Reader, arrival time.Time) ([]byte, *Call, error) {
	d, err := streamjson.ParseFrame(resourcebudget.WithDisk(ctx, s.Disk), s.Dir, r, s.Budget, s.DiskBytes)
	if err != nil {
		return nil, nil, err
	}
	return s.projectDocument(ctx, d, arrival, nil)
}

// The ticket is already reserved. Classify the complete frame once, then wait
// with this tool's clock before constructing its SDK envelope.
type rejectedCall struct {
	id    json.RawMessage
	cause error
}

func (e *rejectedCall) Error() string { return e.cause.Error() }
func (e *rejectedCall) Unwrap() error { return e.cause }

func (s *Scope) projectDocument(parent context.Context, d *streamjson.Document, arrival time.Time, ticket *callTicket) (body []byte, projected *Call, failure error) {
	ctx, cancel := context.WithCancel(resourcebudget.WithDisk(parent, s.Disk))
	kept := false
	defer func() {
		if !kept {
			cancel()
		}
	}()
	fail := func(e error) ([]byte, *Call, error) { return nil, nil, errors.Join(e, CloseInput(d.Close)) }
	root := d.RootContext(ctx)
	method, ok, err := root.Field("method")
	if err != nil {
		return fail(err)
	}
	var name string
	if ok {
		name, err = method.String(128)
		if err != nil {
			return fail(err)
		}
	}
	if name != "tools/call" {
		if err := ticket.wait(ctx); err != nil {
			return fail(err)
		}
		var b limitBuffer
		if err = root.Copy(&b); err != nil {
			return fail(err)
		}
		d.Close()
		return b.Bytes(), nil, nil
	}
	id, ok, err := root.Field("id")
	if err != nil || !ok {
		return fail(errors.New("工具调用缺少RPC身份"))
	}
	var rpcID json.RawMessage
	if err = id.DecodeSmall(&rpcID, 1024); err != nil {
		return fail(err)
	}
	if _, err = rpcIdentity(rpcID); err != nil {
		return fail(err)
	}

	// 已取得完整帧和合法身份，后续拒绝只作用于这一笔调用。
	defer func() {
		if failure != nil {
			failure = &rejectedCall{id: rpcID, cause: failure}
		}
	}()
	params, ok, err := root.Field("params")
	if err != nil || !ok {
		return fail(errors.New("缺少工具参数"))
	}
	tool, ok, err := params.Field("name")
	if err != nil || !ok {
		return fail(errors.New("缺少工具名"))
	}
	name, err = tool.String(256)
	if err != nil {
		return fail(err)
	}
	if !StorageTool(name) {
		if err := ticket.wait(ctx); err != nil {
			return fail(err)
		}
		var b limitBuffer
		if err = root.Copy(&b); err != nil {
			return fail(err)
		}
		d.Close()
		return b.Bytes(), nil, nil
	}
	args, ok, err := params.Field("arguments")
	if err != nil || !ok || args.Kind != '{' {
		return fail(errors.New("工具参数必须为对象"))
	}
	var random [32]byte
	if _, err = rand.Read(random[:]); err != nil {
		return fail(err)
	}
	c := &Call{ctx: ctx, cancel: cancel, Scope: s, Tool: name, ID: rpcID, Arguments: args, input: d, token: hex.EncodeToString(random[:])}
	if name == "ownward_evidence_search" {
		c.workDeadline = arrival.Add(contract.EvidenceSearchTimeout)
	}
	s.mu.Lock()
	if s.closed || len(s.calls) >= 32 {
		s.mu.Unlock()
		return fail(errors.New("连接已关闭或在途调用超过工作区容量"))
	}
	for _, active := range s.calls {
		if sameRPCIdentity(active.ID, c.ID) {
			s.mu.Unlock()
			return fail(errors.New("RPC调用身份重复"))
		}
	}
	s.calls[c.token] = c
	s.mu.Unlock()
	kept = true
	registeredFailure := func(e error) ([]byte, *Call, error) { return nil, nil, errors.Join(e, c.Close()) }
	if err := c.retainPurgeInput(); err != nil {
		return registeredFailure(err)
	}
	wait, end := c.WorkContext(ctx)
	defer end()
	if err := ticket.wait(wait); err != nil {
		return registeredFailure(err)
	}
	var b limitBuffer
	err = root.Object(&b, map[string]func(io.Writer) error{"params": func(w io.Writer) error {
		return params.Object(w, map[string]func(io.Writer) error{"arguments": literal(map[string]string{inputField: c.token})})
	}})
	if err != nil {
		return registeredFailure(err)
	}
	return b.Bytes(), c, nil
}

func StorageTool(name string) bool {
	switch name {
	case "ownward_rules", "ownward_check", "ownward_create", "ownward_create_batch", "ownward_read", "ownward_update", "ownward_curate", "ownward_purge", "ownward_search", "ownward_navigate", "ownward_evidence_search", "ownward_evidence_read", "ownward_semantic_jobs", "ownward_semantic_work", "ownward_semantic_submit", "ownward_semantic_submit_batch":
		return true
	}
	return false
}

func (c *Call) Context() context.Context { return c.ctx }

// WorkContext bounds automatic work across all attempts of this RPC. The
// admitted output and its lease keep their transport lifetime.
func (c *Call) WorkContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.workDeadline.IsZero() {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, c.workDeadline)
}

func (s *Scope) Resolve(tool string, args json.RawMessage) (*Call, error) {
	var ref map[string]string
	if len(args) > 512 || json.Unmarshal(args, &ref) != nil || len(ref) != 1 {
		return nil, errors.New("缺少本连接的参数引用")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.calls[ref[inputField]]
	if c == nil || c.Tool != tool {
		return nil, errors.New("参数引用已失效或不属于本调用")
	}
	return c, nil
}

func CanonicalCallDigest(ctx context.Context, tool string, args streamjson.Node) (string, error) {
	h := sha256.New()
	io.WriteString(h, tool+":")
	switch tool {
	case "ownward_create", "ownward_update", "ownward_curate", "ownward_purge":
		if err := writeCanonicalFilteredObject(ctx, h, args, map[string]bool{"client_operation_id": true}, nil); err != nil {
			return "", err
		}
	case "ownward_create_batch":
		if err := writeCanonicalFilteredObject(ctx, h, args, map[string]bool{"client_operation_id": true}, map[string]map[string]bool{
			"items": {"client_operation_id": true},
		}); err != nil {
			return "", err
		}
	default:
		if err := args.Canonical(ctx, h); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeCanonicalFilteredObject(ctx context.Context, w io.Writer, n streamjson.Node, drop map[string]bool, arrayItemDrops map[string]map[string]bool) error {
	if n.Kind != '{' {
		return n.Canonical(ctx, w)
	}
	type kv struct {
		key  string
		node streamjson.Node
	}
	var fields []kv
	it := n.Children()
	for {
		child, err := it.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		key, err := child.Key()
		if err != nil {
			return err
		}
		if drop[key] {
			continue
		}
		fields = append(fields, kv{key: key, node: child})
	}
	// Preserve Canonical's sorted-key deterministic encoding.
	for i := 0; i < len(fields); i++ {
		for j := i + 1; j < len(fields); j++ {
			if fields[j].key < fields[i].key {
				fields[i], fields[j] = fields[j], fields[i]
			}
		}
	}
	if _, err := io.WriteString(w, "{"); err != nil {
		return err
	}
	outIdx := 0
	for i := range fields {
		if i > 0 && fields[i].key == fields[i-1].key {
			continue
		}
		// Pick last occurrence if duplicate keys existed.
		node := fields[i].node
		for i+1 < len(fields) && fields[i+1].key == fields[i].key {
			i++
			node = fields[i].node
		}
		if outIdx > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		outIdx++
		kb, _ := json.Marshal(fields[i].key)
		if _, err := w.Write(kb); err != nil {
			return err
		}
		if _, err := io.WriteString(w, ":"); err != nil {
			return err
		}
		if itemDrop, ok := arrayItemDrops[fields[i].key]; ok && node.Kind == '[' {
			if _, err := io.WriteString(w, "["); err != nil {
				return err
			}
			arrIt := node.Children()
			firstElem := true
			for {
				elem, err := arrIt.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					return err
				}
				if !firstElem {
					if _, err := io.WriteString(w, ","); err != nil {
						return err
					}
				}
				firstElem = false
				if err := writeCanonicalFilteredObject(ctx, w, elem, itemDrop, nil); err != nil {
					return err
				}
			}
			if _, err := io.WriteString(w, "]"); err != nil {
				return err
			}
			continue
		}
		if err := node.Canonical(ctx, w); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "}")
	return err
}

// Result 的 write 必须在返回前关闭数据库快照。check 在真实网络交付前再次核对权限与来源。
func (c *Call) Result(ctx context.Context, write func(io.Writer) error, check func() error, retain ...func(func() error) (func() error, error)) (res *mcp.CallToolResult, failure error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("调用已经关闭")
	}
	if e := c.discardOutputLocked(); e != nil {
		return nil, e
	}
	// Register before any copied bytes exist. Invalidation cancels construction
	// and waits for its cleanup, so forgetting cannot complete between Build
	// and the later publication of c.output.
	var materialMu sync.Mutex
	var frame outputGate
	var releasing atomic.Bool
	var d *streamjson.Document
	var release func() error
	started, invalid := false, false
	finished := make(chan struct{})
	cleanup := func() error {
		materialMu.Lock()
		invalid = true
		cancel()
		wait := started
		materialMu.Unlock()
		if wait {
			<-finished
		}
		frame.Lock()
		defer frame.Unlock()
		// 已准入的帧由持有租约的调用负责关，后台回收无需等待网络。
		if frame.pinned {
			return nil
		}
		var err error
		if d != nil {
			err = d.Close()
		}
		if !releasing.Load() {
			return errors.Join(err, c.input.Close())
		}
		return err
	}
	if len(retain) > 0 && retain[0] != nil {
		var err error
		release, err = retain[0](cleanup)
		if err != nil {
			return nil, err
		}
	}
	kept := false
	defer func() {
		if !kept && release != nil {
			resourcebudget.CloseInto(&failure, release)
		}
	}()
	materialMu.Lock()
	if invalid {
		materialMu.Unlock()
		return nil, errors.New("交付材料已失效")
	}
	started = true
	materialMu.Unlock()
	var err error
	d, err = streamjson.Build(resourcebudget.WithDisk(ctx, c.Scope.Disk), c.Scope.Dir, c.Scope.Budget, c.Scope.DiskBytes, write)
	close(finished)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		resourcebudget.CloseInto(&err, d.Close)
		return nil, err
	}
	if release != nil {
		c.releaseOutput = func() error {
			releasing.Store(true)
			defer releasing.Store(false)
			return release()
		}
	}
	c.outputGate = &frame
	c.output = d
	c.outputNode = d.RootContext(c.ctx)
	c.check = check
	kept = true
	return &mcp.CallToolResult{StructuredContent: map[string]string{outputField: c.token}, Content: []mcp.Content{&mcp.TextContent{Text: c.token}}}, nil
}

func (c *Call) discardOutputLocked() error {
	c.pageReceipt, c.confirmPage = "", nil
	var err error
	if c.releaseOutput != nil {
		err = c.releaseOutput()
	}
	if err == nil && c.output != nil {
		err = c.output.Close()
	}
	if err != nil {
		return err
	}
	c.output, c.releaseOutput, c.check, c.outputGate = nil, nil, nil, nil
	c.outputNode = streamjson.Node{}
	c.acquire = nil
	c.jobs = nil
	c.accessStamp, c.forwarded = "", false
	if c.hold != nil {
		c.hold.finish()
		c.hold = nil
	}
	return nil
}
func (c *Call) expireOutput(h *deliveryHold) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hold == h {
		c.lostOutput = true
		c.cancel()
		if err := c.disposeLocked(); err != nil {
			c.scheduleCleanupLocked()
		}
	}
}

func (c *Call) admitOutputLocked(ctx context.Context) (func(), error) {
	unlock := func() {}
	if c.outputGate != nil {
		c.outputGate.Lock()
		unlock = c.outputGate.Unlock
	}
	var err error
	if err = ctx.Err(); err == nil && c.check != nil {
		err = c.check()
	}
	if err == nil && c.hold != nil {
		err = c.hold.verify(ctx, c.jobs)
	} else if err == nil && c.forwarded && (c.jobs != nil || c.accessStamp != "") {
		var checked contract.DeliveryLeaseResponse
		checked, err = c.Scope.Delivery(ctx, contract.DeliveryLeaseRequest{Action: contract.DeliveryLeaseReverify, Jobs: c.jobs, AccessStamp: c.accessStamp})
		if err == nil && !checked.OK {
			err = errors.New("当前交付资格已失效")
		}
	} else if err == nil && c.acquire != nil {
		if c.Scope.Delivery == nil {
			err = errors.New("缺少交付授权")
		} else {
			var grant contract.DeliveryLeaseResponse
			grant, err = c.acquire(ctx)
			if err == nil {
				if !grant.OK || grant.LeaseID == "" {
					err = errors.New("未取得交付登记")
				} else {
					c.hold, err = keepDelivery(ctx, c.Scope.Delivery, grant, c.expireOutput, c.Scope.PinDelivery)
					if err != nil {
						// 这是本次新授予，须在本地输出排空之后归还。接收对端转交失败不走此路径。
						release := c.releaseOutput
						c.releaseOutput = func() error {
							if release != nil {
								if e := release(); e != nil {
									return e
								}
							}
							if e := c.output.Close(); e != nil {
								return e
							}
							return releaseGrant(ctx, c.Scope.Delivery, grant.LeaseID)
						}
					}
				}
			}
		}
	}
	if err != nil {
		unlock()
		return nil, err
	}
	if c.outputGate != nil && c.hold != nil && c.hold.pin != nil {
		c.outputGate.pinned = true
		unlock()
		return func() {}, nil
	}
	return unlock, nil
}
func staleFrame(w io.Writer, id json.RawMessage) error {
	return failedFrame(w, id, "资料在交付前已变化，请重新取得依据")
}
func failedFrame(w io.Writer, id json.RawMessage, message string) error {
	data, e := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": message}}}})
	if e != nil {
		return e
	}
	_, e = w.Write(data)
	return e
}

// Expand 仅展开本调用产生的结果；文本与结构化结果分别编码，不复制完整正文。
func (c *Call) Expand(ctx context.Context, w io.Writer, envelope []byte) error {
	if c.Scope != nil && c.Scope.BeforeExpandHook != nil {
		c.Scope.BeforeExpandHook(c.Tool)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("调用已经关闭")
	}
	// A confirmed purge receipt no longer needs its request, including on
	// replay. Dispose of the local selectors before exposing the receipt.
	if c.Tool == "ownward_purge" {
		if err := c.closeInputLocked(); err != nil {
			return err
		}
	}
	if len(envelope) > EnvelopeBytes {
		return errors.New("SDK返回信封超过64KiB")
	}
	var rpc map[string]json.RawMessage
	if err := json.Unmarshal(envelope, &rpc); err != nil {
		return err
	}
	if !sameRPCIdentity(rpc["id"], c.ID) {
		return errors.New("结果RPC身份不匹配")
	}
	if c.output == nil {
		if c.lostOutput {
			return staleFrame(w, c.ID)
		}
		_, err := w.Write(envelope)
		return err
	}
	var result struct {
		StructuredContent map[string]string `json:"structuredContent"`
		Content           []json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(rpc["result"], &result); err != nil {
		return err
	}
	if len(result.StructuredContent) != 1 || result.StructuredContent[outputField] != c.token {
		return errors.New("结果引用不属于本调用")
	}
	if len(result.Content) == 0 {
		return errors.New("缺少正文投影")
	}
	var first struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(result.Content[0], &first) != nil || first.Text != c.token {
		return errors.New("正文投影顺序不匹配")
	}
	work, cancel := c.WorkContext(ctx)
	defer cancel()
	var unlock func()
	for attempt := 0; ; attempt++ {
		var err error
		unlock, err = c.admitOutputLocked(work)
		if err == nil {
			break
		}
		// 原资格已失效的控制响应不能在同一调用内换用新资格。
		if c.accessStamp != "" || attempt >= 2 || work.Err() != nil || !RepeatableReadTool(c.Tool) || (c.serverRetry == nil && c.Scope.RetryCall == nil) {
			if e := errors.Join(c.closeInputLocked(), c.discardOutputLocked()); e != nil {
				c.scheduleCleanupLocked()
			}
			return staleFrame(w, c.ID)
		}
		serverRetry := c.serverRetry
		c.mu.Unlock()
		if serverRetry != nil {
			err = serverRetry(work)
		} else {
			err = c.Scope.RetryCall(work, c)
		}
		if err == nil && c.Scope.BeforeExpandHook != nil {
			c.Scope.BeforeExpandHook(c.Tool)
		}
		c.mu.Lock()
		if c.closed {
			return errors.New("调用已经关闭")
		}
		if err != nil || c.output == nil {
			if e := errors.Join(c.closeInputLocked(), c.discardOutputLocked()); e != nil {
				c.scheduleCleanupLocked()
			}
			return staleFrame(w, c.ID)
		}
	}
	defer unlock()
	if out, ok := w.(*deliveryWriter); ok && out.relay && c.accessStamp != "" {
		out.Header().Set(accessStampHeader, c.accessStamp)
	}
	if c.hold != nil {
		h := c.hold
		stop := context.AfterFunc(h.lost, func() {
			if out, ok := w.(*deliveryWriter); ok {
				_ = http.NewResponseController(out.ResponseWriter).SetWriteDeadline(time.Now())
			} else if closer, ok := w.(io.Closer); ok {
				_ = closer.Close()
			}
		})
		defer stop()
		if out, ok := w.(*deliveryWriter); ok && out.relay {
			out.Header().Set(DeliveryLeaseHeader, h.id)
			defer func() { h.transferred = out.started }()
		}
	}
	if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":`); err != nil {
		return err
	}
	if _, err := w.Write(c.ID); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"result":{"structuredContent":`); err != nil {
		return err
	}
	if err := c.outputNode.Copy(w); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `,"content":[{"type":"text","text":`); err != nil {
		return err
	}
	if err := streamjson.WriteString(ctx, w, c.outputNode.Raw()); err != nil {
		return err
	}
	if _, err := io.WriteString(w, `}`); err != nil {
		return err
	}
	// 宿主追加的管理回执和结果元数据继续交付，不能因正文投影而丢失。
	for i, content := range result.Content {
		if i == 0 {
			var first struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(content, &first) != nil || first.Text != c.token {
				return errors.New("正文投影顺序不匹配")
			}
			continue
		}
		if _, err := io.WriteString(w, ","); err != nil {
			return err
		}
		if _, err := w.Write(content); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(w, "]"); err != nil {
		return err
	}
	var extra map[string]json.RawMessage
	if err := json.Unmarshal(rpc["result"], &extra); err != nil {
		return err
	}
	for key, value := range extra {
		if key == "structuredContent" || key == "content" {
			continue
		}
		if _, err := io.WriteString(w, ","); err != nil {
			return err
		}
		encoded, _ := json.Marshal(key)
		if _, err := w.Write(encoded); err != nil {
			return err
		}
		if _, err := io.WriteString(w, ":"); err != nil {
			return err
		}
		if _, err := w.Write(value); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "}}")
	c.pageDelivered = err == nil
	return err
}
