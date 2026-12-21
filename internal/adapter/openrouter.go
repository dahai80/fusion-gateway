package adapter

import (
    "bytes"
    "context"
    "encoding/json"
    "fmt"
    "log/slog"
    "net/http"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/safego"
)

type OpenRouterProvider struct {
    name             string
    baseURL           string
    apiKey            string
    httpClient        *http.Client
    streamHTTPClient  *http.Client
}

func NewOpenRouterProvider(name string, backendCfg config.BackendConfig) *OpenRouterProvider {
    timeout := backendCfg.Timeout
    if timeout == 0 { timeout = 120 * time.Second }
    // R3 (audit): dual-client — streamHTTPClient unbounded so long generation
    // >120s is not truncated; keeps capped transport ResponseHeaderTimeout so
    // a dead upstream fails fast at TTFB. Non-stream stays bounded. Mirrors
    // openai_compatible.go.
    baseTransport := TransportForBackend(backendCfg)
    streamTransport := cloneStreamTransportForBackend(baseTransport, backendCfg, backendCfg.BaseURL)
    return &OpenRouterProvider{name: name, baseURL: normalizeVersionedBaseURL(backendCfg.BaseURL, "/v1"), apiKey: backendCfg.APIKey,
        httpClient: &http.Client{Timeout: timeout, Transport: baseTransport},
        streamHTTPClient: &http.Client{Timeout: 0, Transport: streamTransport}}
}

func (p *OpenRouterProvider) Name() string { return p.name }

func (p *OpenRouterProvider) HealthCheck(ctx context.Context) error {
    // C13 (audit): the ignored NewRequestWithContext error left req nil on a
    // malformed baseURL — setHeaders then panicked. Surface it.
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
    if err != nil {
        return fmt.Errorf("openrouter health check request: %w", err)
    }
    p.setHeaders(req)
    resp, err := p.httpClient.Do(req)
    if err != nil { return fmt.Errorf("openrouter health check failed: %w", err) }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK { return fmt.Errorf("openrouter health check status %d", resp.StatusCode) }
    return nil
}

func (p *OpenRouterProvider) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
    // C13 (audit): stop swallowing marshal/request-build errors (nil request
    // panicked in setHeaders on a malformed baseURL).
    body, err := json.Marshal(req)
    if err != nil {
        return nil, fmt.Errorf("marshal openrouter chat request: %w", err)
    }
    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("openrouter chat request: %w", err)
    }
    httpReq.Header.Set("Content-Type", "application/json")
    p.setHeaders(httpReq)
    InjectFusionHeaders(ctx, httpReq)
    resp, err := p.httpClient.Do(httpReq)
    if err != nil { return nil, fmt.Errorf("openrouter chat failed: %w", err) }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        b := ReadErrorBody(resp)
        return nil, fmt.Errorf("openrouter chat status %d: %s", resp.StatusCode, string(b))
    }
    var chatResp ChatResponse
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&chatResp); err != nil { return nil, fmt.Errorf("decode openrouter response: %w", err) }
    return &chatResp, nil
}

func (p *OpenRouterProvider) StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error) {
    // C13 (audit): stop swallowing marshal/request-build errors (see Chat).
    body, err := json.Marshal(req)
    if err != nil {
        return nil, fmt.Errorf("marshal openrouter stream request: %w", err)
    }
    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("openrouter stream request: %w", err)
    }
    httpReq.Header.Set("Content-Type", "application/json")
    p.setHeaders(httpReq)
    InjectFusionHeaders(ctx, httpReq)
    // R3: stream path uses the unbounded-timeout client.
    resp, err := p.streamHTTPClient.Do(httpReq)
    if err != nil { return nil, fmt.Errorf("openrouter stream failed: %w", err) }
    if resp.StatusCode != http.StatusOK {
        b := ReadErrorBody(resp)
        resp.Body.Close()
        return nil, fmt.Errorf("openrouter stream status %d: %s", resp.StatusCode, string(b))
    }
    ch := make(chan StreamChunk, 64)
    safego.Go("openrouter_stream", func() {
        defer close(ch)
        defer resp.Body.Close()
        // RR8: ctx-watcher closes resp.Body on client cancel, unblocking the
        // body.Read inside parseSSEStream. A stalled upstream keeps Read
        // blocked — ctx.Done() is only checked on the send arm, so a stall
        // that never delivers a byte hangs the goroutine + connection. Closing
        // the body forces an immediate read error and a clean exit. Mirrors
        // node_adapter.go.
        stopBodyWatch := make(chan struct{})
        defer close(stopBodyWatch)
        safego.Go("openrouter_stream_cancel_watch", func() {
            select {
            case <-ctx.Done():
                slog.Debug("openrouter stream canceled by client, closing body", "error", ctx.Err())
                resp.Body.Close()
            case <-stopBodyWatch:
            }
        })
        parseSSEStream(ctx, resp.Body, ch)
    })
    return ch, nil
}

func (p *OpenRouterProvider) Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
    // C13 (audit): stop swallowing marshal/request-build errors (see Chat).
    body, err := json.Marshal(req)
    if err != nil {
        return nil, fmt.Errorf("marshal openrouter embedding request: %w", err)
    }
    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/embeddings", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("openrouter embedding request: %w", err)
    }
    httpReq.Header.Set("Content-Type", "application/json")
    p.setHeaders(httpReq)
    InjectFusionHeaders(ctx, httpReq)
    resp, err := p.httpClient.Do(httpReq)
    if err != nil { return nil, fmt.Errorf("openrouter embedding failed: %w", err) }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        b := ReadErrorBody(resp)
        return nil, fmt.Errorf("openrouter embedding status %d: %s", resp.StatusCode, string(b))
    }
    var embResp EmbeddingResponse
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&embResp); err != nil { return nil, fmt.Errorf("decode openrouter embedding: %w", err) }
    return &embResp, nil
}

func (p *OpenRouterProvider) Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error) {
    return nil, fmt.Errorf("openrouter: rerank not supported")
}

func (p *OpenRouterProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
    // C13 (audit): stop swallowing the request-build error (see HealthCheck).
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
    if err != nil {
        return nil, fmt.Errorf("openrouter list models request: %w", err)
    }
    p.setHeaders(req)
    resp, err := p.httpClient.Do(req)
    if err != nil { return nil, fmt.Errorf("openrouter list models failed: %w", err) }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK { return nil, fmt.Errorf("openrouter list models status %d", resp.StatusCode) }
    var lr struct { Data []ModelInfo `json:"data"` }
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&lr); err != nil { return nil, fmt.Errorf("decode openrouter models: %w", err) }
    return lr.Data, nil
}

func (p *OpenRouterProvider) setHeaders(req *http.Request) {
    if p.apiKey != "" { req.Header.Set("Authorization", "Bearer "+p.apiKey) }
    req.Header.Set("HTTP-Referer", "https://fusion-gateway.dev")
    req.Header.Set("X-Title", "Fusion-Gateway")
}
