package server

// GW-002: a client-canceled or write-failed stream loses observed usage —
// the handler returns before recordAndCharge, so partial generation never
// reaches the cost ledger (key/team quota, prepaid wallets, task budgets).
// Regression: a canceled stream with an observed usage frame must meter the
// observed prompt/completion tokens.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/adapter"
	"github.com/fusion-gateway/fusion-gateway/internal/cost"
	"github.com/fusion-gateway/fusion-gateway/internal/router"
	"github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

func TestGW002CanceledStreamMetersObservedUsage(t *testing.T) {
	provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: make(chan adapter.StreamChunk, 1)}
	provider.streamCh <- adapter.StreamChunk{
		ID:      "chunk-gw002",
		Object:  "chat.completion.chunk",
		Model:   "qwen2.5-7b",
		Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{"content": "partial"}}},
		Usage:   &adapter.UsageResponse{PromptTokens: 25, CompletionTokens: 7, TotalTokens: 32},
	}
	// Keep the channel open: the upstream keeps streaming (blocked), the
	// client cancels first.
	s := newTestServerWithProvider("fusion-mlx", provider)
	s.router.SetLocalReady(true)
	s.costTracker = cost.NewTracker(100)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleStreamChat(ctx, httptest.NewRecorder(), provider, &adapter.ChatRequest{Model: "qwen2.5-7b", Stream: true}, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 25}, time.Now())
	}()
	time.Sleep(80 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled stream handler did not return")
	}

	sum := s.costTracker.SummaryByKey("anonymous")
	if sum.TotalRequests != 1 {
		t.Fatalf("canceled stream not metered: requests=%d (GW-002: recordAndCharge skipped on cancel path)", sum.TotalRequests)
	}
	if sum.TotalTokens != 32 {
		t.Fatalf("canceled stream metered wrong usage: tokens=%d, want 32 (observed 25+7)", sum.TotalTokens)
	}
}

func TestGW002WriteFailedStreamMetersObservedUsage(t *testing.T) {
	provider := &mockProvider{name: "fusion-mlx", healthy: true, streamCh: make(chan adapter.StreamChunk, 1)}
	provider.streamCh <- adapter.StreamChunk{
		ID:      "chunk-gw002-wf",
		Object:  "chat.completion.chunk",
		Model:   "qwen2.5-7b",
		Choices: []adapter.ChoiceDelta{{Index: 0, Delta: map[string]string{"content": "partial"}}},
		Usage:   &adapter.UsageResponse{PromptTokens: 25, CompletionTokens: 9, TotalTokens: 34},
	}
	close(provider.streamCh)
	s := newTestServerWithProvider("fusion-mlx", provider)
	s.router.SetLocalReady(true)
	s.costTracker = cost.NewTracker(100)

	s.handleStreamChat(context.Background(), &failingResponseWriterGW002{header: httptest.NewRecorder().Header()}, provider, &adapter.ChatRequest{Model: "qwen2.5-7b", Stream: true}, &router.RouteDecision{Backend: router.LocalBackend}, tokenizer.TokenBudget{InputTokens: 25}, time.Now())

	sum := s.costTracker.SummaryByKey("anonymous")
	if sum.TotalRequests != 1 {
		t.Fatalf("write-failed stream not metered: requests=%d (GW-002: recordAndCharge skipped on write_failed path)", sum.TotalRequests)
	}
	if sum.TotalTokens != 34 {
		t.Fatalf("write-failed stream metered wrong usage: tokens=%d, want 34", sum.TotalTokens)
	}
}

type failingResponseWriterGW002 struct {
	header http.Header
}

func (w *failingResponseWriterGW002) Header() http.Header {
	return w.header
}

func (w *failingResponseWriterGW002) Write(p []byte) (int, error) {
	return 0, errors.New("simulated downstream write failure")
}

func (w *failingResponseWriterGW002) WriteHeader(statusCode int) {}
