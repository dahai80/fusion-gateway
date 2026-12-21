package adapter

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/safego"
)

// BedrockProvider forwards Anthropic Messages requests to AWS Bedrock,
// signing each request with AWS SigV4 (issue #40). Credentials are read from
// the gateway-side environment only — AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY
// / AWS_REGION / AWS_SESSION_TOKEN — never echoed to fusion-code.
//
// Bedrock exposes two per-model endpoints:
//   POST https://bedrock-runtime.{region}.amazonaws.com/model/{modelId}/invoke
//   POST .../model/{modelId}/invoke-with-response-stream   (stream=true)
//
// The request body is the Anthropic Messages payload verbatim; the response is
// the Anthropic response verbatim, so SSE events + request-id pass through
// untouched for fusion-code's error bridge.
type BedrockProvider struct {
	name             string
	region           string
	baseURL          string // overrideable for tests; defaults to bedrock-runtime endpoint
	httpClient       *http.Client
	streamHTTPClient *http.Client
	accessKey        string
	secretKey        string
	sessionTok       string
	// E6 (audit): AWS SigV4 signing key is scope-stable — deriveSigningKey
	// for the same (dateStamp, region, service) yields an identical key, so
	// re-deriving per request burns 4 hmacSHA256 calls of CPU for nothing.
	// The audit found deriveSigningKey recomputed on every request, competing
	// with local MLX inference for performance cores. Cache the derived key
	// by dateStamp (scope = dateStamp/region/bedrock/aws4_request); a day has
	// one scope, so ~one derivation per credential per day, not per request.
	signKeyCache   map[string][]byte
	signKeyCacheMu sync.Mutex
}

func NewBedrockProvider(name string, backendCfg config.BackendConfig) *BedrockProvider {
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = os.Getenv("AWS_DEFAULT_REGION")
	}
	if region == "" {
		region = "us-east-1"
	}
	baseURL := backendCfg.BaseURL
	if baseURL == "" {
		baseURL = "https://bedrock-runtime." + region + ".amazonaws.com"
	}
	timeout := backendCfg.Timeout
	if timeout == 0 {
		timeout = 120 * time.Second
	}
	// R3 (audit): dual-client — streamHTTPClient unbounded so long generation
	// >120s is not truncated; keeps capped transport ResponseHeaderTimeout so
	// a dead upstream fails fast at TTFB. Non-stream Messages stays bounded.
	// Mirrors openai_compatible.go.
	baseTransport := TransportForBackend(backendCfg)
	streamTransport := cloneStreamTransportForBackend(baseTransport, backendCfg, backendCfg.BaseURL)
	return &BedrockProvider{
		name:           name,
		region:         region,
		baseURL:        baseURL,
		httpClient:     &http.Client{Timeout: timeout, Transport: baseTransport},
		streamHTTPClient: &http.Client{Timeout: 0, Transport: streamTransport},
		accessKey:      os.Getenv("AWS_ACCESS_KEY_ID"),
		secretKey:      os.Getenv("AWS_SECRET_ACCESS_KEY"),
		sessionTok:     os.Getenv("AWS_SESSION_TOKEN"),
		signKeyCache:   make(map[string][]byte),
	}
}

func (p *BedrockProvider) Name() string { return p.name }

func (p *BedrockProvider) HealthCheck(ctx context.Context) error {
	if p.accessKey == "" || p.secretKey == "" {
		return fmt.Errorf("bedrock: missing AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY env")
	}
	return nil
}

// bedrockModelPath returns the Bedrock model-id path segment. Bedrock model
// ids may contain ":" (e.g. anthropic.claude-3-5-sonnet-20240620-v1:0) which
// must be URL-encoded as %3A on the path.
func bedrockModelPath(model string) string {
	// url.PathEscape leaves ":" unescaped (legal pchar per RFC 3986), but the
	// Bedrock path API rejects the raw colon — it must be %3A.
	return strings.ReplaceAll(url.PathEscape(model), ":", "%3A")
}

func (p *BedrockProvider) messagesURL(model string, stream bool) string {
	suffix := "invoke"
	if stream {
		suffix = "invoke-with-response-stream"
	}
	return p.baseURL + "/model/" + bedrockModelPath(model) + "/" + suffix
}

func (p *BedrockProvider) Messages(ctx context.Context, req *AnthropicRequest) (*AnthropicResponse, error) {
	req.Stream = false
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal bedrock messages request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.messagesURL(req.Model, false), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create bedrock messages request: %w", err)
	}
	if err := p.signSigV4(httpReq, body); err != nil {
		return nil, err
	}
	InjectFusionHeaders(ctx, httpReq)
	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("bedrock messages request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, extractUpstreamError(resp)
	}
	var antResp AnthropicResponse
	if err := json.NewDecoder(LimitResponseReader(resp.Body)).Decode(&antResp); err != nil {
		return nil, fmt.Errorf("decode bedrock messages response: %w", err)
	}
	return &antResp, nil
}

func (p *BedrockProvider) StreamMessages(ctx context.Context, req *AnthropicRequest) (<-chan AnthropicStreamEvent, error) {
	req.Stream = true
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal bedrock stream messages request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.messagesURL(req.Model, true), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create bedrock stream messages request: %w", err)
	}
	if err := p.signSigV4(httpReq, body); err != nil {
		return nil, err
	}
	InjectFusionHeaders(ctx, httpReq)
	// R3: stream path uses the unbounded-timeout client.
	resp, err := p.streamHTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("bedrock stream messages failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		errUp := extractUpstreamError(resp)
		resp.Body.Close()
		return nil, errUp
	}
	ch := make(chan AnthropicStreamEvent, 64)
	safego.Go("bedrock_stream", func() {
		defer close(ch)
		defer resp.Body.Close()
		// RR8: ctx-watcher closes resp.Body on client cancel, unblocking the
		// body.Read inside parseBedrockEventStream (which takes no ctx). A
		// stalled upstream keeps Read blocked indefinitely, hanging the
		// goroutine + connection. Closing the body forces an immediate read
		// error and a clean exit. Mirrors node_adapter.go.
		stopBodyWatch := make(chan struct{})
		defer close(stopBodyWatch)
		safego.Go("bedrock_stream_cancel_watch", func() {
			select {
			case <-ctx.Done():
				slog.Debug("bedrock stream canceled by client, closing body", "error", ctx.Err())
				resp.Body.Close()
			case <-stopBodyWatch:
			}
		})
		p.parseBedrockEventStream(resp.Body, ch)
	})
	return ch, nil
}

// parseBedrockEventStream parses the Bedrock response-stream format. Bedrock
// wraps each Anthropic event in an AWS event-stream frame of the shape:
//   {"payload": <anthropic-event-json>}
// emitted as SSE "data:" lines. We extract the inner Anthropic event so the
// downstream handler sees native Anthropic events unchanged. A plain Anthropic
// SSE "data:" line is also accepted so unit tests can reuse the simple format.
func (p *BedrockProvider) parseBedrockEventStream(body io.Reader, ch chan<- AnthropicStreamEvent) {
	buf := make([]byte, 4096)
	var lineBuf []byte
	const maxLineSize = 1 << 20
	for {
		n, err := body.Read(buf)
		if n > 0 {
			lineBuf = append(lineBuf, buf[:n]...)
			if len(lineBuf) > maxLineSize {
				// B6/RR12: returning (not lineBuf=nil) closes the channel — the
				// client observes truncation rather than the parser silently
				// discarding buffered bytes and resyncing mid-JSON. The old
				// lineBuf=nil kept reading from an arbitrary byte offset,
				// producing half-JSON "data:" lines forever with no resync
				// marker (SSE has no length framing) — the stream never
				// terminated, the client just spun with no valid content.
				slog.Error("bedrock stream line exceeded max size, closing stream", "size", len(lineBuf), "max", maxLineSize)
				return
			}
		}
		for {
			idx := bytes.IndexByte(lineBuf, byte('\n'))
			if idx < 0 {
				break
			}
			line := string(bytes.TrimSpace(lineBuf[:idx]))
			lineBuf = lineBuf[idx+1:]
			if line == "" || strings.HasPrefix(line, ":") {
				continue
			}
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			data := strings.TrimPrefix(line, "data: ")
			if data == "[DONE]" {
				return
			}
			event := p.decodeBedrockPayload(data)
			if event == nil {
				continue
			}
			select {
			case ch <- *event:
			default:
				slog.Warn("bedrock stream backpressure")
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				slog.Error("bedrock stream read error", "error", err)
			}
			break
		}
	}
}

// decodeBedrockPayload accepts either a raw Anthropic event JSON or a Bedrock
// wrapper {"payload": {...}} / {"bytes": "<base64>"} and returns the inner
// Anthropic event. Returns nil on unmarshal failure (logged by caller loop).
func (p *BedrockProvider) decodeBedrockPayload(data string) *AnthropicStreamEvent {
	var wrapper struct {
		Payload json.RawMessage `json:"payload"`
		Bytes   string          `json:"bytes"`
	}
	if err := json.Unmarshal([]byte(data), &wrapper); err == nil {
		if len(wrapper.Payload) > 0 {
			var ev AnthropicStreamEvent
			if err := json.Unmarshal(wrapper.Payload, &ev); err == nil {
				return &ev
			}
		}
		if wrapper.Bytes != "" {
			decoded, err := b64Decode(wrapper.Bytes)
			if err == nil {
				var ev AnthropicStreamEvent
				if err := json.Unmarshal(decoded, &ev); err == nil {
					return &ev
				}
			}
		}
	}
	var ev AnthropicStreamEvent
	if err := json.Unmarshal([]byte(data), &ev); err == nil {
		return &ev
	}
	slog.Warn("bedrock stream event unmarshal error", "data", data)
	return nil
}

// Embedding/Rerank/Chat/StreamChat are served by the OpenAI-conversion path in
// the server handler (AnthropicToOpenAIChatRequest); Bedrock is reached
// natively only through /v1/messages. ListModels returns the common Anthropic
// model ids so /v1/models and the allowlist work without a Bedrock ListModels
// API call.
func (p *BedrockProvider) Chat(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	antReq := OpenAIToAnthropic(req)
	antReq.Stream = false
	resp, err := p.Messages(ctx, antReq)
	if err != nil {
		return nil, err
	}
	return AnthropicToOpenAI(resp), nil
}

func (p *BedrockProvider) StreamChat(ctx context.Context, req *ChatRequest) (<-chan StreamChunk, error) {
	antReq := OpenAIToAnthropic(req)
	antReq.Stream = true
	evCh, err := p.StreamMessages(ctx, antReq)
	if err != nil {
		return nil, err
	}
	ch := make(chan StreamChunk, 64)
	safego.Go("bedrock_stream_relay", func() {
		defer close(ch)
		anthropicEventsToChunks(ctx, evCh, ch, req.Model)
	})
	return ch, nil
}

func (p *BedrockProvider) Embedding(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error) {
	return nil, fmt.Errorf("bedrock: embeddings not supported")
}

func (p *BedrockProvider) Rerank(ctx context.Context, req *RerankRequest) (*RerankResponse, error) {
	return nil, fmt.Errorf("bedrock: rerank not supported")
}

func (p *BedrockProvider) ListModels(ctx context.Context) ([]ModelInfo, error) {
	return []ModelInfo{
		{ID: "anthropic.claude-3-5-sonnet-20240620-v1:0", Object: "model", OwnedBy: "bedrock"},
		{ID: "anthropic.claude-3-5-haiku-20241022-v1:0", Object: "model", OwnedBy: "bedrock"},
		{ID: "anthropic.claude-sonnet-4-20250514-v1:0", Object: "model", OwnedBy: "bedrock"},
	}, nil
}

// signSigV4 attaches an AWS SigV4 Authorization header to req. Payload hash is
// computed from body. Service is "bedrock"; region from provider config/env.
func (p *BedrockProvider) signSigV4(req *http.Request, body []byte) error {
	if p.accessKey == "" || p.secretKey == "" {
		return fmt.Errorf("bedrock: missing AWS credentials (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY)")
	}
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := sha256Hex(body)

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if p.sessionTok != "" {
		req.Header.Set("X-Amz-Security-Token", p.sessionTok)
	}

	host := req.URL.Host
	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}

	signedHeaders, canonicalHeaders := buildCanonicalHeaders(req, host)
	credentialScope := dateStamp + "/" + p.region + "/bedrock/aws4_request"
	canonicalRequest := req.Method + "\n" +
		canonicalURI + "\n" +
		req.URL.RawQuery + "\n" +
		canonicalHeaders + "\n" +
		signedHeaders + "\n" +
		payloadHash

	stringToSign := "AWS4-HMAC-SHA256\n" +
		amzDate + "\n" +
		credentialScope + "\n" +
		sha256Hex([]byte(canonicalRequest))

	signingKey := p.deriveSigningKey(dateStamp)
	signature := hex.EncodeToString(hmacSHA256(signingKey, []byte(stringToSign)))

	authz := "AWS4-HMAC-SHA256 Credential=" + p.accessKey + "/" + credentialScope +
		", SignedHeaders=" + signedHeaders +
		", Signature=" + signature
	req.Header.Set("Authorization", authz)
	return nil
}

func (p *BedrockProvider) deriveSigningKey(dateStamp string) []byte {
	// E6 (audit): SigV4 signing key is scope-stable — same (dateStamp, region,
	// service) yields an identical key. Cache by dateStamp so the 4 hmacSHA256
	// derivations run ~once per day per credential, not per request. Per the
	// audit, per-request derivation burned CPU competing with local MLX
	// inference for performance cores under cloud burst traffic.
	p.signKeyCacheMu.Lock()
	if key, ok := p.signKeyCache[dateStamp]; ok {
		p.signKeyCacheMu.Unlock()
		return key
	}
	p.signKeyCacheMu.Unlock()
	kDate := hmacSHA256([]byte("AWS4"+p.secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(p.region))
	kService := hmacSHA256(kRegion, []byte("bedrock"))
	key := hmacSHA256(kService, []byte("aws4_request"))
	p.signKeyCacheMu.Lock()
	p.signKeyCache[dateStamp] = key
	// #171: drop stale date scopes (previous days, rotated credentials) so the
	// cache stays ~1 entry per live date — only today's and tomorrow-adjacent
	// UTC scopes are ever valid for signing.
	for cached := range p.signKeyCache {
		if cached != dateStamp && isStaleDateScope(cached, dateStamp) {
			delete(p.signKeyCache, cached)
		}
	}
	p.signKeyCacheMu.Unlock()
	slog.Debug("bedrock derived new signing key for date scope", "date_stamp", dateStamp)
	return key
}

// isStaleDateScope reports whether a cached SigV4 date scope (YYYYMMDD) is no
// longer usable relative to the current scope (#171): signing keys are only
// valid for their own date, so any scope other than the current one can be
// evicted. Malformed entries are treated as stale.
func isStaleDateScope(cached, current string) bool {
	t, err := time.Parse("20060102", cached)
	if err != nil {
		return true
	}
	cur, err := time.Parse("20060102", current)
	if err != nil {
		return false
	}
	return t.Before(cur)
}

func buildCanonicalHeaders(req *http.Request, host string) (signed, canonical string) {
	headers := map[string]string{
		"host":                 host,
		"x-amz-content-sha256": req.Header.Get("X-Amz-Content-Sha256"),
		"x-amz-date":           req.Header.Get("X-Amz-Date"),
	}
	if tok := req.Header.Get("X-Amz-Security-Token"); tok != "" {
		headers["x-amz-security-token"] = tok
	}
	keys := make([]string, 0, len(headers))
	for k := range headers {
		keys = append(keys, k)
	}
	// E6 (audit): replace O(n²) bubble sort with sort.Strings. The header set
	// is tiny (≤4), so this is a clarity fix, not a perf one — but the manual
	// bubble was a copy-paste hazard flagged alongside the signing-key cache.
	sort.Strings(keys)
	var sb strings.Builder
	var sh strings.Builder
	for i, k := range keys {
		sb.WriteString(k + ":" + strings.TrimSpace(headers[k]) + "\n")
		sh.WriteString(k)
		if i < len(keys)-1 {
			sh.WriteString(";")
		}
	}
	return sh.String(), sb.String()
}

func hmacSHA256(key, data []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write(data)
	return h.Sum(nil)
}

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}
