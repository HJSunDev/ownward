package embedding

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const WarmQueryTimeout = 450 * time.Millisecond

type embedTicket struct {
	ready     chan struct{}
	cancelled bool
}

type Managed struct {
	bundle Bundle
	client *http.Client

	mu               sync.Mutex
	schedMu          sync.Mutex
	busy             bool
	fgWaiters        []*embedTicket
	bgWaiters        []*embedTicket
	warm             atomic.Bool
	warmQueryTimeout time.Duration
	command          *exec.Cmd
	done             chan error
	lifetime         io.Closer
	warmupCancel     context.CancelFunc
	warmupDone       chan struct{}
	port             int
	closed           bool
	logs             bytes.Buffer
}

var testBeforeVerifyModel func()

func OpenManaged(root string) (*Managed, error) {
	bundle, err := LoadBundle(root)
	if err != nil {
		return nil, err
	}
	return OpenManagedBundle(bundle)
}

func newManagedInstance(bundle Bundle) *Managed {
	return &Managed{
		bundle: bundle,
		client: &http.Client{
			Transport: &http.Transport{
				Proxy: nil,
				DialContext: (&net.Dialer{
					Timeout: 100 * time.Millisecond,
				}).DialContext,
			},
		},
		warmQueryTimeout: WarmQueryTimeout,
	}
}

// OpenManagedBundle 复用 LoadBundle 已经完整校验的能力包。
// 未导出的校验标记既阻止调用方绕过完整性验证，也避免对同一制品重复计算摘要。
func OpenManagedBundle(bundle Bundle) (*Managed, error) {
	if !bundle.verified {
		return nil, errors.New("本地向量能力包尚未完成完整性校验")
	}
	return newManagedInstance(bundle), nil
}

// OpenVerifiedManaged 先同步校验全部可执行与动态库制品摘要（确保未校验代码绝不执行），
// 在 startWarm 为真时投机拉起本地 llama-server 预热并同步校验模型权重摘要：
// 若模型摘要校验失败，立即同步终止并回收子进程且合并关闭错误返回，绝不对外暴露句柄或触碰业务库。
func OpenVerifiedManaged(bundle Bundle, startWarm bool) (*Managed, error) {
	if err := VerifyRuntimeFiles(bundle); err != nil {
		return nil, err
	}
	if !startWarm {
		if err := VerifyModelFile(bundle); err != nil {
			return nil, err
		}
		bundle.verified = true
		return newManagedInstance(bundle), nil
	}
	m := newManagedInstance(bundle)
	warmCtx, warmCancel := context.WithCancel(context.Background())
	warmupDone := make(chan struct{})
	m.warmupCancel = warmCancel
	m.warmupDone = warmupDone
	go func() {
		defer close(warmupDone)
		_ = m.ensureRunning(warmCtx)
	}()
	if testBeforeVerifyModel != nil {
		testBeforeVerifyModel()
	}
	if err := VerifyModelFile(bundle); err != nil {
		closeErr := m.Close()
		return nil, errors.Join(err, closeErr)
	}
	// 权重已核验。启动协程只读路径，首次推理在 ensureRunning 等待就绪，
	// 此处无需持启动锁阻塞开库和查询准备。
	m.bundle.verified = true
	return m, nil
}

func (m *Managed) Name() string { return m.bundle.Manifest.Capability }
func (m *Managed) Space() Space {
	return Space{ID: m.bundle.Manifest.Space.ID, Dimensions: m.bundle.Manifest.Space.Dimensions}
}

func (m *Managed) IsWarm() bool {
	if !m.warm.Load() {
		return false
	}
	m.mu.Lock()
	if m.closed || m.command == nil {
		m.warm.Store(false)
		m.mu.Unlock()
		return false
	}
	select {
	case exitErr := <-m.done:
		m.warm.Store(false)
		m.closeLifetimeLocked()
		m.command = nil
		m.done = nil
		if exitErr != nil {
			m.logs.WriteString("; previous exit: " + exitErr.Error())
		}
		m.mu.Unlock()
		return false
	default:
	}
	m.mu.Unlock()
	return m.warm.Load()
}

func (m *Managed) withQueryTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if !m.IsWarm() {
		return ctx, func() {}
	}
	timeout := m.warmQueryTimeout
	if timeout <= 0 {
		timeout = WarmQueryTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

func (m *Managed) acquireSlot(ctx context.Context, background bool) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.schedMu.Lock()
	if !m.busy && (!background || len(m.fgWaiters) == 0) {
		m.busy = true
		m.schedMu.Unlock()
		return m.releaseSlotFunc(), nil
	}
	ticket := &embedTicket{ready: make(chan struct{})}
	if background {
		m.bgWaiters = append(m.bgWaiters, ticket)
	} else {
		m.fgWaiters = append(m.fgWaiters, ticket)
	}
	m.schedMu.Unlock()

	select {
	case <-ticket.ready:
		if err := ctx.Err(); err != nil {
			m.releaseSlot()
			return nil, err
		}
		return m.releaseSlotFunc(), nil
	case <-ctx.Done():
		m.schedMu.Lock()
		if !ticket.cancelled {
			select {
			case <-ticket.ready:
				m.schedMu.Unlock()
				m.releaseSlot()
				return nil, ctx.Err()
			default:
				ticket.cancelled = true
			}
		}
		m.schedMu.Unlock()
		return nil, ctx.Err()
	}
}

func (m *Managed) releaseSlotFunc() func() {
	var once sync.Once
	return func() { once.Do(m.releaseSlot) }
}

func (m *Managed) releaseSlot() {
	m.schedMu.Lock()
	defer m.schedMu.Unlock()
	for len(m.fgWaiters) > 0 {
		next := m.fgWaiters[0]
		m.fgWaiters[0] = nil
		m.fgWaiters = m.fgWaiters[1:]
		if !next.cancelled {
			close(next.ready)
			return
		}
	}
	for len(m.bgWaiters) > 0 {
		next := m.bgWaiters[0]
		m.bgWaiters[0] = nil
		m.bgWaiters = m.bgWaiters[1:]
		if !next.cancelled {
			close(next.ready)
			return
		}
	}
	m.busy = false
}

func (m *Managed) Warmup(ctx context.Context) error {
	release, err := m.acquireSlot(ctx, true)
	if err != nil {
		return err
	}
	defer release()
	return m.ensureRunning(ctx)
}

func (m *Managed) EmbedDocuments(ctx context.Context, values []string) ([][]float32, error) {
	return m.embedDocuments(ctx, values, false)
}

func (m *Managed) EmbedDocumentsBackground(ctx context.Context, values []string) ([][]float32, error) {
	return m.embedDocuments(ctx, values, true)
}

func (m *Managed) embedDocuments(ctx context.Context, values []string, background bool) ([][]float32, error) {
	inputs := make([]string, len(values))
	for index, value := range values {
		inputs[index] = m.bundle.Manifest.Space.DocumentPrefix + value
	}
	return m.embed(ctx, inputs, background)
}

// EmbedQueries schedules a bounded clause batch within the evidence request's
// shared deadline. Ordinary single-query search retains its warm latency bound.
func (m *Managed) EmbedQueries(ctx context.Context, values []string) ([][]float32, error) {
	if len(values) > 4 {
		return nil, errors.New("一次取证至多计算四个查询窗")
	}
	inputs := make([]string, len(values))
	for i, v := range values {
		inputs[i] = m.bundle.Manifest.Space.QueryPrefix + v
	}
	return m.embed(ctx, inputs, false)
}

func (m *Managed) EmbedQuery(ctx context.Context, value string) ([]float32, error) {
	queryCtx, cancel := m.withQueryTimeout(ctx)
	defer cancel()
	vectors, err := m.embed(queryCtx, []string{m.bundle.Manifest.Space.QueryPrefix + value}, false)
	if err != nil {
		return nil, err
	}
	if len(vectors) != 1 {
		return nil, errors.New("本地向量运行时返回数量无效")
	}
	return vectors[0], nil
}

func (m *Managed) embed(ctx context.Context, inputs []string, background bool) ([][]float32, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	if len(inputs) > 32 {
		return nil, errors.New("单次向量请求超过三十二条")
	}
	release, err := m.acquireSlot(ctx, background)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := m.ensureRunning(ctx); err != nil {
		return nil, err
	}
	body := map[string]any{"input": inputs, "model": "embeddinggemma"}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return m.embedRequest(ctx, bytes.NewReader(encoded), len(inputs))
}

func (m *Managed) embedRequest(ctx context.Context, body io.Reader, count int) ([][]float32, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+strconv.Itoa(m.port)+"/v1/embeddings", body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := m.client.Do(request)
	if err != nil {
		if ctx.Err() == nil {
			m.warm.Store(false)
		}
		return nil, fmt.Errorf("调用本地向量运行时: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		message, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return nil, fmt.Errorf("本地向量运行时返回 %s: %s", response.Status, bytes.TrimSpace(message))
	}
	var payload struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64*1024*1024)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("解析本地向量结果: %w", err)
	}
	if len(payload.Data) != count {
		return nil, errors.New("本地向量运行时返回数量不匹配")
	}
	sort.Slice(payload.Data, func(left, right int) bool { return payload.Data[left].Index < payload.Data[right].Index })
	result := make([][]float32, count)
	for position, item := range payload.Data {
		if item.Index != position || len(item.Embedding) < m.bundle.Manifest.Space.SourceDimensions {
			return nil, errors.New("本地向量运行时返回维度或顺序无效")
		}
		vector := append([]float32(nil), item.Embedding[:m.bundle.Manifest.Space.Dimensions]...)
		for _, component := range vector {
			if math.IsNaN(float64(component)) || math.IsInf(float64(component), 0) {
				return nil, errors.New("本地向量运行时返回非有限数值")
			}
		}
		normalize(vector)
		if vectorNorm(vector) == 0 {
			return nil, errors.New("本地向量运行时返回零向量")
		}
		result[position] = vector
	}
	return result, nil
}

func (m *Managed) ensureRunning(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("本地向量能力已关闭")
	}
	if m.command != nil {
		select {
		case exitErr := <-m.done:
			m.warm.Store(false)
			m.closeLifetimeLocked()
			m.command = nil
			m.done = nil
			if exitErr != nil {
				m.logs.WriteString("; previous exit: " + exitErr.Error())
			}
		default:
			m.warm.Store(true)
			return nil
		}
	}
	m.warm.Store(false)
	port, err := availablePort()
	if err != nil {
		return err
	}
	// Bound inference to the host's CPU allocation; additional workers have
	// diminishing throughput and compete with concurrent imports.
	procs := max(1, runtime.GOMAXPROCS(0))
	threads := strconv.Itoa(min(procs, 4))
	arguments := []string{
		"-m", m.bundle.ModelPath,
		"--embeddings", "--pooling", "mean", "--embd-normalize", "2",
		"--host", "127.0.0.1", "--port", strconv.Itoa(port),
		"--threads", threads, "--threads-batch", threads, "--parallel", "1",
		"--ctx-size", "512", "--batch-size", "512", "--ubatch-size", "512",
		"--no-warmup", "--no-webui", "--log-disable",
	}
	command := exec.Command(m.bundle.RuntimePath, arguments...)
	command.Dir = filepath.Dir(m.bundle.RuntimePath)
	hideProcessWindow(command)
	m.logs.Reset()
	command.Stdout = &m.logs
	command.Stderr = &m.logs
	if err := command.Start(); err != nil {
		return fmt.Errorf("启动本地向量运行时: %w", err)
	}
	lifetime, err := attachProcessLifetime(command)
	if err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		return fmt.Errorf("绑定本地向量运行时生命周期: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	m.command = command
	m.done = done
	m.lifetime = lifetime
	m.port = port
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			m.stopLocked()
			return ctx.Err()
		case exitErr := <-done:
			m.closeLifetimeLocked()
			m.command = nil
			m.done = nil
			return fmt.Errorf("本地向量运行时提前退出: %v: %s", exitErr, m.logs.String())
		default:
		}
		probeCtx, probeCancel := context.WithTimeout(ctx, 500*time.Millisecond)
		request, _ := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+"/health", nil)
		response, requestErr := m.client.Do(request)
		if requestErr == nil {
			var health struct {
				Status string `json:"status"`
			}
			decodeErr := json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&health)
			_ = response.Body.Close()
			probeCancel()
			if response.StatusCode == http.StatusOK && decodeErr == nil && health.Status == "ok" {
				m.warm.Store(true)
				return nil
			}
		} else {
			probeCancel()
		}
		time.Sleep(15 * time.Millisecond)
	}
	m.stopLocked()
	return fmt.Errorf("本地向量运行时启动超时: %s", m.logs.String())
}

func (m *Managed) Close() error {
	if m.warmupCancel != nil {
		m.warmupCancel()
	}
	if m.warmupDone != nil {
		<-m.warmupDone
	}
	release, err := m.acquireSlot(context.Background(), false)
	if err == nil {
		defer release()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	m.warm.Store(false)
	return m.stopLocked()
}

func (m *Managed) stopLocked() error {
	m.warm.Store(false)
	if m.command == nil {
		return nil
	}
	command := m.command
	done := m.done
	lifetime := m.lifetime
	m.command = nil
	m.done = nil
	m.lifetime = nil
	if lifetime != nil {
		_ = lifetime.Close()
	}
	if command.Process != nil {
		_ = command.Process.Kill()
	}
	if done != nil {
		select {
		case err := <-done:
			if err != nil && command.ProcessState == nil {
				return err
			}
		case <-time.After(10 * time.Second):
			return errors.New("本地向量运行时未能及时退出")
		}
	}
	return nil
}

func (m *Managed) closeLifetimeLocked() {
	if m.lifetime != nil {
		_ = m.lifetime.Close()
		m.lifetime = nil
	}
}

func availablePort() (int, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("分配本地向量端口: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

func vectorNorm(vector []float32) float64 {
	value := float64(0)
	for _, component := range vector {
		value += float64(component * component)
	}
	return math.Sqrt(value)
}
