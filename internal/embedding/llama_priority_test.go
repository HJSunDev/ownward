package embedding

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHelperSleepSubprocess(t *testing.T) {
	if os.Getenv("OWNWARD_TEST_SLEEP_HELPER") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
}

func startDummyManagedWithServer(t *testing.T, handler http.HandlerFunc) (*Managed, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	port := srv.Listener.Addr().(*net.TCPAddr).Port

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSleepSubprocess$")
	cmd.Env = append(os.Environ(), "OWNWARD_TEST_SLEEP_HELPER=1")
	if err := cmd.Start(); err != nil {
		srv.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	m := &Managed{
		bundle: Bundle{
			verified: true,
			Manifest: Manifest{
				Capability: "local-test-embedding",
				Space: SpaceDefinition{
					ID:               "emb_test_space",
					Dimensions:       4,
					SourceDimensions: 4,
					QueryPrefix:      "query: ",
					DocumentPrefix:   "doc: ",
				},
			},
		},
		client:           &http.Client{Transport: &http.Transport{Proxy: nil}},
		warmQueryTimeout: WarmQueryTimeout,
		command:          cmd,
		done:             done,
		port:             port,
	}
	m.warm.Store(true)

	cleanup := func() {
		_ = m.Close()
		srv.Close()
	}
	return m, cleanup
}

func TestLlamaPriorityPreemptionAndWarmQueryTimeout(t *testing.T) {
	var mu sync.Mutex
	var executionOrder []string
	bg1Entered := make(chan struct{})
	releaseBg1 := make(chan struct{})
	var slowMode bool

	m, cleanup := startDummyManagedWithServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		label := ""
		if len(req.Input) > 0 {
			label = req.Input[0]
		}
		if label == "doc: bg-1" {
			close(bg1Entered)
			<-releaseBg1
		}
		mu.Lock()
		slow := slowMode
		executionOrder = append(executionOrder, label)
		mu.Unlock()
		if slow {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(900 * time.Millisecond):
			}
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i := range req.Input {
			data[i] = item{Index: i, Embedding: []float32{1, 0, 0, 0}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Start in-flight background micro-batch bg-1, queue bg-2 & bg-3, then enqueue foreground EmbedQueryReader.
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		_, err := m.EmbedDocumentsBackground(ctx, []string{"bg-1", "bg-1b"})
		if err != nil {
			t.Errorf("bg-1 failed: %v", err)
		}
	}()
	<-bg1Entered

	for _, name := range []string{"bg-2", "bg-3"} {
		n := name
		go func() {
			defer wg.Done()
			_, err := m.EmbedDocumentsBackground(ctx, []string{n})
			if err != nil {
				t.Errorf("%s failed: %v", n, err)
			}
		}()
		time.Sleep(15 * time.Millisecond)
	}

	fgDone := make(chan error, 1)
	go func() {
		defer wg.Done()
		_, err := m.EmbedQueryReader(ctx, strings.NewReader("fg-urgent"))
		fgDone <- err
	}()
	time.Sleep(25 * time.Millisecond)
	close(releaseBg1)

	if err := <-fgDone; err != nil {
		t.Fatalf("foreground EmbedQueryReader failed: %v", err)
	}
	wg.Wait()

	mu.Lock()
	order := append([]string(nil), executionOrder...)
	mu.Unlock()
	if len(order) != 4 || order[0] != "doc: bg-1" || order[1] != "query: fg-urgent" {
		t.Fatalf("expected foreground query to preempt queued background batches right after bg-1, got order=%v", order)
	}

	// 2. Warm 450ms sub-timeout measured from queue entry.
	mu.Lock()
	slowMode = true
	mu.Unlock()
	start := time.Now()
	_, err := m.EmbedQueryReader(ctx, strings.NewReader("fg-timeout"))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected warm query timeout error when inference exceeds 450ms")
	}
	if elapsed < 400*time.Millisecond || elapsed > 850*time.Millisecond {
		t.Fatalf("expected ~450ms warm sub-timeout, took %v (err=%v)", elapsed, err)
	}

	// 3. Process exit resets IsWarm() to false immediately.
	_ = m.command.Process.Kill()
	time.Sleep(60 * time.Millisecond)
	if m.IsWarm() {
		t.Fatal("expected IsWarm() == false after subprocess exit")
	}
}
