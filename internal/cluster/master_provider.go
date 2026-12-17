package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/adapter"
	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/httpx"
	"github.com/fusion-gateway/fusion-gateway/internal/safego"
)

var ErrMasterUnsupportedCapability = errors.New("master chat capability unsupported")

type MasterChatProvider struct {
	name             string
	baseURL          string
	sharedToken      string
	httpClient       *http.Client
	streamHTTPClient *http.Client
}

type masterChatRequest struct {
	Model       string                `json:"model"`
	Messages    []adapter.ChatMessage `json:"messages"`
	Temperature *float64              `json:"temperature,omitempty"`
	MaxTokens   *int                  `json:"max_tokens,omitempty"`
	Stream      bool                  `json:"stream"`
	Extra       *masterSamplingExtra  `json:"extra,omitempty"`
}

type masterSamplingExtra struct {
	TopP *float64 `json:"top_p,omitempty"`
}

func NewMasterChatProvider(name, address, sharedToken string, timeout time.Duration) *MasterChatProvider {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	baseTransport := httpx.TransportForBackend(config.BackendConfig{BaseURL: address})
	streamTransport, ok := baseTransport.(*http.Transport)
	if !ok {
		slog.Warn("master transport does not support response-header timeout", "address", address)
		streamTransport = &http.Transport{Proxy: http.ProxyFromEnvironment}
	} else {
		streamTransport = streamTransport.Clone()
	}
	streamTransport.ResponseHeaderTimeout = timeout
	return &MasterChatProvider{
		name:             name,
		baseURL:          strings.TrimRight(address, "/"),
		sharedToken:      sharedToken,
		httpClient:       &http.Client{Timeout: timeout, Transport: baseTransport},
		streamHTTPClient: &http.Client{Transport: streamTransport},
	}
}

func (p *MasterChatProvider) Name() string {
	return p.name
}

func validateMasterChatRequest(req *adapter.ChatRequest) error {
	if req == nil {
		return fmt.Errorf("%w: request is nil", ErrMasterUnsupportedCapability)
	}
	unsupported := []struct {
		name      string
		populated bool
	}{
		{name: "tools", populated: masterOptionalPopulated(req.Tools)},
		{name: "tool_choice", populated: masterOptionalPopulated(req.ToolChoice)},
		{name: "stop", populated: len(req.Stop) > 0},
		{name: "response_format", populated: masterOptionalPopulated(req.ResponseFormat)},
		{name: "grammar", populated: req.Grammar != ""},
		{name: "grammar_backend", populated: req.GrammarBackend != ""},
		{name: "adapters", populated: masterOptionalPopulated(req.Adapters)},
		{name: "stream_options.include_usage", populated: req.StreamOptions != nil && req.StreamOptions.IncludeUsage},
	}
	for _, field := range unsupported {
		if field.populated {
			return fmt.Errorf("%w: %s", ErrMasterUnsupportedCapability, field.name)
		}
	}
	return nil
}

func masterOptionalPopulated(value interface{}) bool {
	if value == nil {
		return false
	}
	v := reflect.ValueOf(value)
	for v.Kind() == reflect.Interface || v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Map, reflect.Slice:
		return v.Len() > 0
	case reflect.String:
		return v.Len() > 0
	default:
		return true
	}
}

func newMasterChatRequest(req *adapter.ChatRequest) (*masterChatRequest, error) {
	if err := validateMasterChatRequest(req); err != nil {
		return nil, err
	}
	mapped := &masterChatRequest{
		Model:       req.Model,
		Messages:    req.Messages,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		Stream:      req.Stream,
	}
	if req.TopP != nil {
		mapped.Extra = &masterSamplingExtra{TopP: req.TopP}
	}
	return mapped, nil
}

func (p *MasterChatProvider) newHTTPRequest(ctx context.Context, mapped *masterChatRequest) (*http.Request, error) {
	body, err := json.Marshal(mapped)
	if err != nil {
		return nil, fmt.Errorf("marshal master chat request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create master chat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.sharedToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.sharedToken)
	}
	adapter.InjectFusionHeaders(ctx, httpReq)
	return httpReq, nil
}

func (p *MasterChatProvider) Chat(ctx context.Context, req *adapter.ChatRequest) (*adapter.ChatResponse, error) {
	mapped, err := newMasterChatRequest(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := p.newHTTPRequest(ctx, mapped)
	if err != nil {
		return nil, err
	}
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("master chat request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body := httpx.ReadErrorBody(resp)
		return nil, fmt.Errorf("master chat returned status %d: %s", resp.StatusCode, httpx.TruncateForError(body))
	}
	var chatResp adapter.ChatResponse
	if err := json.NewDecoder(httpx.LimitResponseReader(resp.Body)).Decode(&chatResp); err != nil {
		return nil, fmt.Errorf("decode master chat response: %w", err)
	}
	return &chatResp, nil
}

func (p *MasterChatProvider) StreamChat(ctx context.Context, req *adapter.ChatRequest) (<-chan adapter.StreamChunk, error) {
	mapped, err := newMasterChatRequest(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := p.newHTTPRequest(ctx, mapped)
	if err != nil {
		return nil, err
	}
	resp, err := p.streamHTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("master stream chat request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		body := httpx.ReadErrorBody(resp)
		resp.Body.Close()
		return nil, fmt.Errorf("master stream chat returned status %d: %s", resp.StatusCode, httpx.TruncateForError(body))
	}
	ch := make(chan adapter.StreamChunk, 64)
	safego.Go("master_chat_stream", func() {
		defer close(ch)
		defer resp.Body.Close()
		stopBodyWatch := make(chan struct{})
		defer close(stopBodyWatch)
		safego.Go("master_chat_stream_cancel_watch", func() {
			select {
			case <-ctx.Done():
				slog.Debug("master chat stream canceled, closing body", "error", ctx.Err())
				resp.Body.Close()
			case <-stopBodyWatch:
			}
		})
		adapter.ParseSSEStream(ctx, resp.Body, ch)
	})
	return ch, nil
}

func (p *MasterChatProvider) HealthCheck(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/api/nodes", nil)
	if err != nil {
		return fmt.Errorf("create master health check request: %w", err)
	}
	if p.sharedToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.sharedToken)
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("master health check failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("master health check returned status %d", resp.StatusCode)
	}
	return nil
}

func (p *MasterChatProvider) Embedding(ctx context.Context, req *adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
	return nil, fmt.Errorf("%w: embeddings", ErrMasterUnsupportedCapability)
}

func (p *MasterChatProvider) Rerank(ctx context.Context, req *adapter.RerankRequest) (*adapter.RerankResponse, error) {
	return nil, fmt.Errorf("%w: rerank", ErrMasterUnsupportedCapability)
}

func (p *MasterChatProvider) ListModels(ctx context.Context) ([]adapter.ModelInfo, error) {
	return nil, fmt.Errorf("%w: model inventory", ErrMasterUnsupportedCapability)
}
