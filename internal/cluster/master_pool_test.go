package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/adapter"
	"github.com/fusion-gateway/fusion-gateway/internal/config"
)

// fakeMaster is a test double for *MasterClient behavior used by masterPool.
// It records in-flight ticks via the pool's own instrumentation where needed,
// and can be configured to fail N times then succeed, or fail always.
type fakeMaster struct {
	addr      string
	mu        sync.Mutex
	failN     int // fail the first N calls, then succeed
	failErr   error
	callCount atomic.Int64
	delay     time.Duration
}

func (f *fakeMaster) call() error {
	f.callCount.Add(1)
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	if f.failN > 0 {
		f.failN--
		f.mu.Unlock()
		if f.failErr != nil {
			return f.failErr
		}
		return errors.New("fake master failure")
	}
	f.mu.Unlock()
	return nil
}

// buildFakePool constructs a masterPool whose entries wrap fake clients via a
// shim. We inject fakes by building real masterEntry structs but swapping the
// client's behavior through a parallel fake list that run() consults. To keep
// the pool's real MasterClient out of the loop (no network), we use a tiny
// shim: a masterAPIShim implementing MasterAPI whose methods delegate to a
// fakeMaster.
type masterAPIShim struct {
	fake *fakeMaster
}

func (s *masterAPIShim) ListNodes(ctx context.Context) (*MasterNodesResponse, error) {
	if err := s.fake.call(); err != nil {
		return nil, err
	}
	return &MasterNodesResponse{Total: 1, Online: 1}, nil
}
func (s *masterAPIShim) GetNode(ctx context.Context, id string) (*MasterNodeInfo, error) {
	if err := s.fake.call(); err != nil {
		return nil, err
	}
	return &MasterNodeInfo{NodeID: id}, nil
}
func (s *masterAPIShim) SubmitTask(ctx context.Context, req *TaskSubmitRequest) (*TaskSubmitResponse, error) {
	if err := s.fake.call(); err != nil {
		return nil, err
	}
	return &TaskSubmitResponse{TaskID: "t"}, nil
}
func (s *masterAPIShim) RoutingSummary(ctx context.Context) (*MasterRoutingSummary, error) {
    if err := s.fake.call(); err != nil {
        return nil, err
    }
    return &MasterRoutingSummary{Strategy: "least_conn", NodeCount: 1}, nil
}
func (s *masterAPIShim) HealthCheck(ctx context.Context) error {
	return s.fake.call()
}

// newFakePool builds a masterPool backed by shims (no network), one per fake.
func newFakePool(fakes ...*fakeMaster) *masterPool {
	p := &masterPool{entries: make([]*masterEntry, 0, len(fakes))}
	for _, f := range fakes {
		shim := &masterAPIShim{fake: f}
		e := &masterEntry{address: f.addr, client: shim}
		p.entries = append(p.entries, e)
	}
	return p
}

// TestMasterPool_Failover verifies a failing master is failed over to a
// healthy peer, the failed master is cooled, and the call ultimately succeeds.
func TestMasterPool_Failover(t *testing.T) {
	bad := &fakeMaster{addr: ":11452", failN: 100}
	good := &fakeMaster{addr: ":11453"}
	pool := newFakePool(bad, good)

	ctx := context.Background()
	resp, err := pool.ListNodes(ctx)
	if err != nil {
		t.Fatalf("expected success via failover, got: %v", err)
	}
	if resp.Total != 1 {
		t.Fatalf("expected Total=1, got %d", resp.Total)
	}
	if bad.callCount.Load() < 1 {
		t.Fatal("bad master should have been attempted")
	}
	if good.callCount.Load() < 1 {
		t.Fatal("good master should have been called (failover target)")
	}
	// Bad master must be cooled now (coolUntil > 0).
	if badEntry := pool.entries[0]; badEntry.coolUntil.Load() <= 0 {
		t.Fatal("expected bad master to be cooled after failure")
	}
}

// TestMasterPool_LeastConn selects the master with fewer in-flight requests.
func TestMasterPool_LeastConn(t *testing.T) {
	a := &fakeMaster{addr: ":11452", delay: 20 * time.Millisecond}
	b := &fakeMaster{addr: ":11453", delay: 20 * time.Millisecond}
	pool := newFakePool(a, b)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = pool.ListNodes(context.Background())
		}()
	}
	wg.Wait()
	// With least-conn + round-robin tie-break, both masters should receive
	// calls (not all 4 piled on one).
	if a.callCount.Load() == 0 || b.callCount.Load() == 0 {
		t.Fatalf("expected both masters used: a=%d b=%d", a.callCount.Load(), b.callCount.Load())
	}
}

// TestMasterPool_AllFail returns the last error when every master fails.
func TestMasterPool_AllFail(t *testing.T) {
	a := &fakeMaster{addr: ":11452", failN: 100, failErr: errors.New("a-down")}
	b := &fakeMaster{addr: ":11453", failN: 100, failErr: errors.New("b-down")}
	pool := newFakePool(a, b)

	_, err := pool.RoutingSummary(context.Background())
	if err == nil {
		t.Fatal("expected error when all masters fail")
	}
}

// TestMasterPool_CooldownRecover: after cooldown elapses a recovered master is
// eligible again.
func TestMasterPool_CooldownRecover(t *testing.T) {
	flaky := &fakeMaster{addr: ":11452", failN: 1} // fail once, then succeed
	good := &fakeMaster{addr: ":11453"}
	pool := newFakePool(flaky, good)

	// First call: flaky fails once, failover to good succeeds. Flaky is cooled.
	_, err := pool.ListNodes(context.Background())
	if err != nil {
		t.Fatalf("first call should succeed via failover: %v", err)
	}
	// Force the cooldown to the past so flaky becomes eligible again.
	flakyEntry := pool.entries[0]
	flakyEntry.coolUntil.Store(0)
	// flaky now succeeds (failN exhausted). It should be selectable.
	_, err = pool.ListNodes(context.Background())
	if err != nil {
		t.Fatalf("second call should succeed: %v", err)
	}
}

// TestResolveMasterAddresses: Addresses wins; falls back to singular Address.
func TestResolveMasterAddresses(t *testing.T) {
	got := resolveMasterAddresses(config.ClusterMasterConfig{Addresses: []string{"a", "b"}})
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("Addresses should win: %v", got)
	}
	got = resolveMasterAddresses(config.ClusterMasterConfig{Address: "single"})
	if len(got) != 1 || got[0] != "single" {
		t.Fatalf("singular Address fallback: %v", got)
	}
	got = resolveMasterAddresses(config.ClusterMasterConfig{})
	if got != nil {
		t.Fatalf("empty config -> nil, got %v", got)
	}
}

// TestNewMasterPool_NilWhenNoAddress: no address configured -> nil pool.
func TestNewMasterPool_NilWhenNoAddress(t *testing.T) {
	if p := NewMasterPool(config.ClusterMasterConfig{}); p != nil {
		t.Fatal("expected nil pool when no master address configured")
	}
}

// TestNewMasterPool_SingleBackwardCompat: singular Address -> 1-entry pool.
func TestNewMasterPool_SingleBackwardCompat(t *testing.T) {
	p := NewMasterPool(config.ClusterMasterConfig{Address: "http://localhost:11452"})
	if p == nil || len(p.entries) != 1 {
		t.Fatalf("expected 1-entry pool, got %v", p)
	}
}

// TestNewMasterPool_Multi: Addresses -> multi-entry pool.
func TestMasterPoolSingleAttemptGenerationErrors(t *testing.T) {
	for _, tt := range []struct {
		name   string
		stream bool
		serve  func(http.ResponseWriter, *http.Request)
	}{
		{
			name: "connection",
			serve: func(w http.ResponseWriter, r *http.Request) {
				hijacker, ok := w.(http.Hijacker)
				if !ok {
					t.Error("response writer cannot hijack connection")
					return
				}
				conn, _, err := hijacker.Hijack()
				if err == nil {
					conn.Close()
				}
			},
		},
		{name: "http 429", serve: func(w http.ResponseWriter, r *http.Request) { http.Error(w, "busy", http.StatusTooManyRequests) }},
		{name: "http 502", serve: func(w http.ResponseWriter, r *http.Request) { http.Error(w, "bad node", http.StatusBadGateway) }},
		{name: "decode", serve: func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"id":`) }},
		{
			name:   "stream establishment",
			stream: true,
			serve:  func(w http.ResponseWriter, r *http.Request) { http.Error(w, "busy", http.StatusTooManyRequests) },
		},
		{
			name:   "mid stream",
			stream: true,
			serve: func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "data: {\"id\":\"partial\",\"choices\":[]}\n\n")
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var selectedCalls atomic.Int64
			selected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				selectedCalls.Add(1)
				tt.serve(w, r)
			}))
			defer selected.Close()
			var peerCalls atomic.Int64
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				peerCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"must-not-run","choices":[]}`)
			}))
			defer peer.Close()
			pool := NewMasterPool(config.ClusterMasterConfig{
				Addresses:   []string{selected.URL, peer.URL},
				SharedToken: "shared-token",
			})
			provider, release, err := pool.ChatProvider()
			if err != nil {
				t.Fatalf("ChatProvider failed: %v", err)
			}
			defer release()
			req := &adapter.ChatRequest{Model: "qwen3", Stream: tt.stream}
			if tt.stream {
				chunks, err := provider.StreamChat(context.Background(), req)
				if err == nil {
					for range chunks {
					}
				}
			} else if _, err := provider.Chat(context.Background(), req); err == nil {
				t.Fatal("expected generation error")
			}
			if got := selectedCalls.Load(); got != 1 {
				t.Fatalf("selected Master received %d requests, want 1", got)
			}
			if got := peerCalls.Load(); got != 0 {
				t.Fatalf("generation replayed to peer Master %d times", got)
			}
		})
	}
}

func TestMasterPoolStreamLeaseHeldUntilCompletion(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"first\",\"choices\":[]}\n\n")
		flusher.Flush()
		close(started)
		<-finish
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()
	pool := NewMasterPool(config.ClusterMasterConfig{Address: srv.URL})
	provider, release, err := pool.ChatProvider()
	if err != nil {
		t.Fatalf("ChatProvider failed: %v", err)
	}
	defer release()
	chunks, err := provider.StreamChat(context.Background(), &adapter.ChatRequest{Model: "qwen3", Stream: true})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	<-started
	close(finish)
	for range chunks {
	}
	release()
	release()
	if got := pool.inFlightTotal(); got != 0 {
		t.Fatalf("completed stream did not release lease: %d", got)
	}
	if got := pool.entries[0].inFlight.Load(); got < 0 {
		t.Fatalf("double release made in-flight negative: %d", got)
	}
}

func TestMasterPoolChatReleaseDuringDispatchPreventsRequest(t *testing.T) {
    for _, streaming := range []bool{false, true} {
        t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
            var requests atomic.Int64
            srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
                requests.Add(1)
                _, _ = io.WriteString(w, `{"id":"chat","choices":[]}`)
            }))
            defer srv.Close()
            pool := NewMasterPool(config.ClusterMasterConfig{Address: srv.URL})
            provider, release, err := pool.ChatProvider()
            if err != nil {
                t.Fatalf("ChatProvider failed: %v", err)
            }
            leased := provider.(*masterLeasedProvider)
            blocked := make(chan struct{})
            unblock := make(chan struct{})
            leased.beforeRoundTrip = func() {
                close(blocked)
                <-unblock
            }
            type result struct {
                err error
            }
            finished := make(chan result, 1)
            go func() {
                var callErr error
                if streaming {
                    _, callErr = leased.StreamChat(context.Background(), &adapter.ChatRequest{Model: "qwen3", Stream: true})
                } else {
                    _, callErr = leased.Chat(context.Background(), &adapter.ChatRequest{Model: "qwen3"})
                }
                finished <- result{err: callErr}
            }()
            <-blocked
            release()
            close(unblock)
            select {
            case got := <-finished:
                if !errors.Is(got.err, errMasterChatLeaseReleased) {
                    t.Fatalf("released dispatch error = %v, want lease-released error", got.err)
                }
            case <-time.After(3 * time.Second):
                t.Fatal("released dispatch did not finish")
            }
            if got := requests.Load(); got != 0 {
                t.Fatalf("released dispatch sent %d requests, want 0", got)
            }
            if got := pool.inFlightTotal(); got != 0 {
                t.Fatalf("released dispatch changed in-flight count: %d", got)
            }
        })
    }
}

func TestMasterPoolStreamReleaseDuringRegistrationClosesBody(t *testing.T) {
	started := make(chan struct{})
	bodyClosed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"first\",\"choices\":[]}\n\n")
		flusher.Flush()
		close(started)
		<-r.Context().Done()
		close(bodyClosed)
	}))
	defer srv.Close()
	pool := NewMasterPool(config.ClusterMasterConfig{Address: srv.URL})
	provider, release, err := pool.ChatProvider()
	if err != nil {
		t.Fatalf("ChatProvider failed: %v", err)
	}
	leased := provider.(*masterLeasedProvider)
	leased.beforeStreamRegistration = func() {
		<-started
		release()
	}
	chunks, err := provider.StreamChat(context.Background(), &adapter.ChatRequest{Model: "qwen3", Stream: true})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	select {
	case <-bodyClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("release racing stream registration left the body open")
	}
	for range chunks {
	}
	if got := pool.inFlightTotal(); got != 0 {
		t.Fatalf("racing release changed in-flight count: %d", got)
	}
	if len(leased.cancels) != 0 {
		t.Fatal("released stream left a registered cancellation")
	}
}

func TestMasterPoolStreamLeaseReleasedOnCancel(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"first\",\"choices\":[]}\n\n")
		flusher.Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	pool := NewMasterPool(config.ClusterMasterConfig{Address: srv.URL})
	provider, release, err := pool.ChatProvider()
	if err != nil {
		t.Fatalf("ChatProvider failed: %v", err)
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	chunks, err := provider.StreamChat(ctx, &adapter.ChatRequest{Model: "qwen3", Stream: true})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	<-started
	cancel()
	drained := make(chan struct{})
	go func() {
		for range chunks {
		}
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled stream did not close consumer channel")
	}
	if got := pool.inFlightTotal(); got != 0 {
		t.Fatalf("canceled stream did not release lease: %d", got)
	}
	release()
	if got := pool.entries[0].inFlight.Load(); got != 0 {
		t.Fatalf("double release changed in-flight count: %d", got)
	}
}

func TestMasterPoolStreamLeaseAbortClosesBody(t *testing.T) {
	started := make(chan struct{})
	bodyClosed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"first\",\"choices\":[]}\n\n")
		flusher.Flush()
		close(started)
		<-r.Context().Done()
		close(bodyClosed)
	}))
	defer srv.Close()
	pool := NewMasterPool(config.ClusterMasterConfig{Address: srv.URL})
	provider, release, err := pool.ChatProvider()
	if err != nil {
		t.Fatalf("ChatProvider failed: %v", err)
	}
	chunks, err := provider.StreamChat(context.Background(), &adapter.ChatRequest{Model: "qwen3", Stream: true})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	<-started
	release()
	select {
	case <-bodyClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("release did not close abandoned stream body")
	}
	for range chunks {
	}
	release()
	if got := pool.inFlightTotal(); got != 0 {
		t.Fatalf("aborted stream lease not released: %d", got)
	}
}

func TestMasterPoolChatLeaseReleaseIsIdempotent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":"chat","choices":[]}`)
	}))
	defer srv.Close()
	pool := NewMasterPool(config.ClusterMasterConfig{Address: srv.URL})
	provider, release, err := pool.ChatProvider()
	if err != nil {
		t.Fatalf("ChatProvider failed: %v", err)
	}
	if _, err := provider.Chat(context.Background(), &adapter.ChatRequest{Model: "qwen3"}); err != nil {
		t.Fatalf("Chat failed: %v", err)
	}
	release()
	release()
	if got := pool.inFlightTotal(); got != 0 {
		t.Fatalf("double release made lease invalid: %d", got)
	}
}

func TestMasterPoolStreamHealthReflectsTerminalOutcome(t *testing.T) {
	for _, tt := range []struct {
		name          string
		payload       string
		wantFailCount int64
	}{
		{
			name:          "clean done recovers master",
			payload:       "data: {\"id\":\"partial\",\"choices\":[]}\n\ndata: [DONE]\n\n",
			wantFailCount: 0,
		},
		{
			name:          "abrupt close records failure",
			payload:       "data: {\"id\":\"partial\",\"choices\":[]}\n\n",
			wantFailCount: 2,
		},
		{
			name:          "malformed data records failure despite done",
			payload:       "data: {bad json}\n\ndata: {\"id\":\"after\",\"choices\":[]}\n\ndata: [DONE]\n\n",
			wantFailCount: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tt.payload)
			}))
			defer srv.Close()
			pool := NewMasterPool(config.ClusterMasterConfig{Address: srv.URL})
			entry := pool.entries[0]
			entry.failCount.Store(1)
			entry.coolUntil.Store(time.Now().Add(time.Hour).UnixNano())
			provider, release, err := pool.ChatProvider()
			if err != nil {
				t.Fatalf("ChatProvider failed: %v", err)
			}
			defer release()
			chunks, err := provider.StreamChat(context.Background(), &adapter.ChatRequest{Model: "qwen3", Stream: true})
			if err != nil {
				t.Fatalf("StreamChat failed: %v", err)
			}
			for range chunks {
			}
			if got := entry.failCount.Load(); got != tt.wantFailCount {
				t.Fatalf("terminal stream outcome produced fail count %d, want %d", got, tt.wantFailCount)
			}
			if tt.wantFailCount == 0 && entry.coolUntil.Load() != 0 {
				t.Fatal("clean stream did not clear cooldown")
			}
			if tt.wantFailCount > 0 && entry.coolUntil.Load() <= time.Now().UnixNano() {
				t.Fatal("failed stream did not retain or apply cooldown")
			}
			if got := pool.inFlightTotal(); got != 0 {
				t.Fatalf("terminal stream did not release lease: %d", got)
			}
		})
	}
}

func TestMasterPoolStreamClientCancelPreservesHealthEvidence(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"first\",\"choices\":[]}\n\n")
		flusher.Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()
	pool := NewMasterPool(config.ClusterMasterConfig{Address: srv.URL})
	entry := pool.entries[0]
	entry.failCount.Store(1)
	coolUntil := time.Now().Add(time.Hour).UnixNano()
	entry.coolUntil.Store(coolUntil)
	provider, release, err := pool.ChatProvider()
	if err != nil {
		t.Fatalf("ChatProvider failed: %v", err)
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	chunks, err := provider.StreamChat(ctx, &adapter.ChatRequest{Model: "qwen3", Stream: true})
	if err != nil {
		t.Fatalf("StreamChat failed: %v", err)
	}
	<-started
	cancel()
	drained := make(chan struct{})
	go func() {
		for range chunks {
		}
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(3 * time.Second):
		t.Fatal("canceled stream did not close consumer channel")
	}
	if got := entry.failCount.Load(); got != 1 {
		t.Fatalf("client cancellation changed fail count to %d", got)
	}
	if got := entry.coolUntil.Load(); got != coolUntil {
		t.Fatalf("client cancellation changed cooldown from %d to %d", coolUntil, got)
	}
	if got := pool.inFlightTotal(); got != 0 {
		t.Fatalf("canceled stream did not release lease: %d", got)
	}
}

func TestMasterPoolChatProviderRejectsGenerationAfterRelease(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, `{"id":"chat","choices":[]}`)
	}))
	defer srv.Close()
	pool := NewMasterPool(config.ClusterMasterConfig{Address: srv.URL})
	provider, release, err := pool.ChatProvider()
	if err != nil {
		t.Fatalf("ChatProvider failed: %v", err)
	}
	release()
	if _, err := provider.Chat(context.Background(), &adapter.ChatRequest{Model: "qwen3"}); err == nil {
		t.Fatal("released lease dispatched another generation")
	}
	release()
	if got := requests.Load(); got != 0 {
		t.Fatalf("released lease dispatched %d requests, want 0", got)
	}
	if got := pool.inFlightTotal(); got != 0 {
		t.Fatalf("released lease changed in-flight count: %d", got)
	}
}

func TestMasterPoolChatProviderNoMaster(t *testing.T) {
	pool := &masterPool{}
	if _, _, err := pool.ChatProvider(); err == nil {
		t.Fatal("expected no-master error")
	}
}

func TestMasterPoolSingleAttemptConnectionFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := fmt.Sprintf("http://%s", listener.Addr().String())
	listener.Close()
	peerCalls := atomic.Int64{}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerCalls.Add(1)
		_, _ = io.WriteString(w, `{"id":"must-not-run","choices":[]}`)
	}))
	defer peer.Close()
	pool := NewMasterPool(config.ClusterMasterConfig{Addresses: []string{address, peer.URL}})
	provider, release, err := pool.ChatProvider()
	if err != nil {
		t.Fatalf("ChatProvider failed: %v", err)
	}
	defer release()
	if _, err := provider.Chat(context.Background(), &adapter.ChatRequest{Model: "qwen3"}); err == nil {
		t.Fatal("expected connection error")
	}
	if peerCalls.Load() != 0 {
		t.Fatal("connection error replayed generation to peer Master")
	}
}
