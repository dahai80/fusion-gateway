package adapter

// MasterChatProvider — #868 cluster master chat delegation.
//
// In cluster.mode=master (ignore_strategy=false) the fusion-multi-node master
// owns inference node selection for chat: its /v1/chat/completions proxy runs
// model-aware selection (#179) and per-tenant quota attribution (#180) before
// forwarding to the selected node agent. The gateway must NOT pre-select a
// node (double scheduling) and must NOT replay the generation — local
// generation is non-idempotent, so this provider performs exactly one HTTP
// attempt with no retry/failover (unlike the admin masterPool, which is
// correct for idempotent listing calls but unsafe for generation).
//
// Request body is shaped to the master's contract-v1 (extra="forbid"):
// top_p and other sampling params travel inside `extra`, contract passthrough
// fields (tools/tool_choice/stop/response_format/grammar/grammar_backend/
// adapters/stream_options) stay at the top level.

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

type MasterChatProvider struct {
    address string
    token   string
    // httpClient caps header time; streamHTTPClient has no overall timeout so
    // long generations are not truncated (R3 audit parity with
    // OpenAICompatibleProvider).
    httpClient       *http.Client
    streamHTTPClient *http.Client
}

func NewMasterChatProvider(masterAddress, sharedToken string) *MasterChatProvider {
    // H4 (audit P1) parity: both clients route through TransportForBackend so
    // the master delegation inherits the MaxConnsPerHost FD cap. The stream
    // client keeps ResponseHeaderTimeout (dead master fails fast at TTFB) but
    // no overall Timeout — long generations must not truncate (R3 parity).
    baseTransport := TransportForBackend(config.BackendConfig{BaseURL: masterAddress})
    streamTransport := baseTransport
    if t, ok := baseTransport.(*http.Transport); ok {
        clone := t.Clone()
        streamTransport = clone
    }
    return &MasterChatProvider{
        address:          masterAddress,
        token:            sharedToken,
        httpClient:       &http.Client{Timeout: 120 * time.Second, Transport: baseTransport},
        streamHTTPClient: &http.Client{Timeout: 0, Transport: streamTransport},
    }
}

func (p *MasterChatProvider) Name() string { return "cluster-master" }

// masterChatBody converts the gateway ChatRequest to the master contract-v1
// body. Sampling params the master only admits via `extra` are moved there;
// contract-v1 passthrough fields stay at the top level.
func masterChatBody(req *ChatRequest) map[string]any {
    body := map[string]any{
        "model":    req.Model,
        "messages": req.Messages,
        "stream":   req.Stream,
    }
    if req.Temperature != nil {
        body["temperature"] = *req.Temperature
    }
    if req.MaxTokens != nil {
        body["max_tokens"] = *req.MaxTokens
    }
    extra := map[string]any{}
    if req.TopP != nil {
        extra["top_p"] = *req.TopP
    }
    if req.Stop != nil && len(req.Stop) > 0 {
        body["stop"] = req.Stop
    }
    if req.Tools != nil {
        body["tools"] = req.Tools
    }
    if req.ToolChoice != nil {
        body["tool_choice"] = req.ToolChoice
    }
    if req.Adapters != nil {
        body["adapters"] = req.Adapters
    }
    if req.ResponseFormat != nil {
        body["response_format"] = req.ResponseFormat
    }
    if req.Grammar != "" {
        body["grammar"] = req.Grammar
    }
    if req.GrammarBackend != "" {
        body["grammar_backend"] = req.GrammarBackend
    }
    if req.StreamOptions != nil {
        body["stream_options"] = req.StreamOptions
    }
    if len(extra) > 0 {
        body["extra"] = extra
    }
    return body
}

func (p *MasterChatProvider) newRequest(ctx context.Context, client *http.Client, req *ChatRequest) (*http.Request, error) {
    body, err := json.Marshal(masterChatBody(req))
    if err != nil {
        return nil, fmt.Errorf("marshal master chat request: %w", err)
    }
    httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.address+"/v1/chat/completions", bytes.NewReader(body))
    if err != nil {
        return nil, fmt.Errorf("create master chat request: %w", err)
    }
    httpReq.Header.Set("Content-Type", "application/json")
    if p.token != "" {
        httpReq.Header.Set("Authorization", "Bearer "+p.token)
    }
    // #180: tenant quota attribution on the master — InjectFusionHeaders
    // stamps X-Fusion-Tenant from the authenticated request context.
    InjectFusionHeaders(ctx, httpReq)
    return httpReq, nil
}

func (p *MasterChatProvider) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
    httpReq, err := p.newRequest(ctx, p.httpClient, req)
    if err != nil {
        return nil, err
    }
    resp, err := p.httpClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("master chat request failed: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        // RR10 (audit P0): bounded error body via ReadErrorBody (1 MiB cap).
        respBody := ReadErrorBody(resp)
        return nil, fmt.Errorf("master chat status %d: %s", resp.StatusCode, string(respBody))
    }

    var chatResp ChatResponse
    // RR9 (audit P0): bound success-path read (10 MiB).
    if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&chatResp); err != nil {
        return nil, fmt.Errorf("decode master chat response: %w", err)
    }
    return &chatResp, nil
}

func (p *MasterChatProvider) StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error) {
    httpReq, err := p.newRequest(ctx, p.streamHTTPClient, req)
    if err != nil {
        return nil, err
    }
    resp, err := p.streamHTTPClient.Do(httpReq)
    if err != nil {
        return nil, fmt.Errorf("master stream chat request failed: %w", err)
    }
    if resp.StatusCode != http.StatusOK {
        respBody := ReadErrorBody(resp)
        resp.Body.Close()
        return nil, fmt.Errorf("master stream chat status %d: %s", resp.StatusCode, string(respBody))
    }

    ch := make(chan StreamChunk, 64)
    safego.Go("master_chat_stream", func() {
        defer close(ch)
        defer resp.Body.Close()

        // RR8: ctx-watcher closes resp.Body on client cancel so the SSE
        // reader unblocks immediately instead of hanging on a quiet upstream.
        stopBodyWatch := make(chan struct{})
        defer close(stopBodyWatch)
        safego.Go("master_chat_stream_cancel_watch", func() {
            select {
            case <-ctx.Done():
                slog.Debug("master chat stream canceled by client, closing body", "error", ctx.Err())
                resp.Body.Close()
            case <-stopBodyWatch:
            }
        })

        // The master relays the node agent's OpenAI SSE byte stream verbatim;
        // parseSSEStream preserves data-line semantics + Raw passthrough (E1).
        parseSSEStream(ctx, resp.Body, ch)
    })
    return ch, nil
}

func (p *MasterChatProvider) HealthCheck(ctx context.Context) error {
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.address+"/api/nodes", nil)
    if err != nil {
        return fmt.Errorf("create master health check request: %w", err)
    }
    if p.token != "" {
        req.Header.Set("Authorization", "Bearer "+p.token)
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

func (p *MasterChatProvider) Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
    return nil, fmt.Errorf("master chat delegation serves chat only; use the cluster node embedding path")
}

func (p *MasterChatProvider) Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error) {
    return nil, fmt.Errorf("master chat delegation serves chat only; use the cluster node rerank path")
}

func (p *MasterChatProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
    return nil, fmt.Errorf("master chat delegation serves chat only; model listing comes from discovery")
}
