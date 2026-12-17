package server

import (
    "context"
    "encoding/json"
    "errors"
    "log/slog"
    "net/http"
    "net/http/httptest"
    "reflect"
    "strings"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/modelpolicy"
    "github.com/fusion-gateway/fusion-gateway/internal/shell"
)

const structured858TestSchema = `{"type":"object","required":["operations"],"properties":{"operations":{"type":"array","minItems":1,"items":{"type":"object","required":["op","path"],"properties":{"op":{"enum":["replace","remove"]},"path":{"type":"string","pattern":"^/"},"value":{}},"additionalProperties":false}}},"additionalProperties":false}`

func TestValidateStructuredContentDraft202012Corpus(t *testing.T) {
    tests := []struct {
        name string
        schema string
        content string
        want bool
    }{
        {"required", `{"required":["a"]}`, `{}`, false},
        {"nested type", `{"type":"object","properties":{"a":{"type":"integer"}}}`, `{"a":1.5}`, false},
        {"array items", `{"type":"array","items":{"type":"string"}}`, `["ok", 3]`, false},
        {"additional properties", `{"type":"object","properties":{},"additionalProperties":false}`, `{"extra":1}`, false},
        {"enum", `{"enum":["a","b"]}`, `"c"`, false},
        {"const", `{"const":7}`, `8`, false},
        {"allOf", `{"allOf":[{"type":"number"},{"minimum":3}]}`, `2`, false},
        {"anyOf", `{"anyOf":[{"type":"string"},{"type":"number"}]}`, `true`, false},
        {"oneOf", `{"oneOf":[{"type":"number"},{"minimum":1}]}`, `2`, false},
        {"not", `{"not":{"type":"string"}}`, `"bad"`, false},
        {"numeric bounds", `{"type":"number","minimum":2,"exclusiveMaximum":5,"multipleOf":2}`, `6`, false},
        {"string bounds", `{"type":"string","minLength":2,"maxLength":4,"pattern":"^[a-z]+$"}`, `"A"`, false},
        {"valid nested object", structured858TestSchema, `{"operations":[{"op":"replace","path":"/title","value":"new"}]}`, true},
    }
    for _, tc := range tests {
        t.Run(tc.name, func(t *testing.T) {
            err := validateStructuredContent([]byte(tc.schema), tc.content)
            if (err == nil) != tc.want {
                t.Fatalf("schema=%s content=%s error=%v want valid=%v", tc.schema, tc.content, err, tc.want)
            }
        })
    }
}

func TestNormalizeStructuredRequestUsesOnlyDeclaredCapability(t *testing.T) {
    req, schema, err := normalizeStructuredRequest(map[string]any{
        "type": "json_schema",
        "json_schema": map[string]any{"name": "patch", "strict": true, "schema": json.RawMessage(structured858TestSchema)},
    }, config.ModelCapabilityConfig{SupportsJSONObject: true, StructuredOutputBackend: "prompt_only"}, nil)
    if err != nil {
        t.Fatalf("normalization failed: %v", err)
    }
    format := req.(map[string]any)
    if format["type"] != "json_object" {
        t.Fatalf("got response_format %#v, want json_object downgrade", format)
    }
    if !strings.Contains(schema, `"required"`) || strings.Contains(schema, `"strict"`) {
        t.Fatalf("schema prompt was not normalized: %s", schema)
    }

    _, _, err = normalizeStructuredRequest(map[string]any{"type": "json_schema", "json_schema": map[string]any{"schema": map[string]any{"type": "object"}}}, config.ModelCapabilityConfig{StructuredOutputBackend: "xgrammar"}, nil)
    if err == nil || !strings.Contains(err.Error(), "unproven") {
        t.Fatalf("generic XGrammar claim without json_schema proof must fail, got %v", err)
    }
}

func TestNormalizeStructuredNativeRequestPreservesWrapperFields(t *testing.T) {
    input := map[string]any{
        "type": "json_schema",
        "json_schema": map[string]any{
            "name": "patch", "strict": true, "description": "Patch envelope",
            "schema": map[string]any{"type": "object"},
        },
    }
    normalized, _, err := normalizeStructuredRequest(input, config.ModelCapabilityConfig{SupportsJSONSchema: true, SupportsJSONObject: true, StructuredOutputBackend: "openai"}, nil)
    if err != nil {
        t.Fatalf("native normalization failed: %v", err)
    }
    if !reflect.DeepEqual(normalized, input) {
        t.Fatalf("native json_schema request changed:\n got %#v\nwant %#v", normalized, input)
    }
}

func TestStructuredOutputAttemptsStopAfterTwoInvalidResponses(t *testing.T) {
    attempts := 0
    var temperatures []float64
    call := func(_ context.Context, req *adapter.ChatRequest) (*adapter.ChatResponse, error) {
        attempts++
        if req.Temperature != nil {
            temperatures = append(temperatures, *req.Temperature)
        }
        return &adapter.ChatResponse{Choices: []adapter.ChatChoice{{Message: map[string]any{"content": `{"operations":[]}`}}}}, nil
    }
    req := &adapter.ChatRequest{}
    _, err := executeStructuredChat(context.Background(), req, call, []byte(structured858TestSchema))
    var structuredErr *StructuredOutputError
    if !errors.As(err, &structuredErr) {
        t.Fatalf("expected StructuredOutputError, got %v", err)
    }
    if attempts != 2 {
        t.Fatalf("got %d attempts, want 2", attempts)
    }
    if structuredErr.Raw != `{"operations":[]}` {
        t.Fatalf("raw invalid output missing: %#v", structuredErr)
    }
    if len(temperatures) != 1 || temperatures[0] != 0 {
        t.Fatalf("retry must force temperature zero: %#v", temperatures)
    }
}

func TestStructuredStreamingRejectedBeforeUpstreamDispatch(t *testing.T) {
    s := newTestServerWithProvider("test-cloud", &mockProvider{name: "test-cloud", healthy: true, streamErr: errors.New("must not dispatch")})
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "test-cloud/gpt-4": {SupportsJSONObject: true, StructuredOutputBackend: "prompt_only"},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-cloud/gpt-4","stream":true,"messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "structured_stream_unsupported") {
        t.Fatalf("streaming structured response = %d %s", rec.Code, rec.Body.String())
    }
    if strings.Contains(rec.Body.String(), "data:") {
        t.Fatalf("success SSE bytes emitted before rejection: %s", rec.Body.String())
    }
}

func TestStructuredChatFinalFailureHasBothTypedContracts(t *testing.T) {
    provider := &sequenceChatProvider{mockProvider: mockProvider{name: "test-cloud", healthy: true}, contents: []string{`{"operations":[]}`, `{"operations":[]}`}}
    s := newTestServerWithProvider("test-cloud", &provider.mockProvider)
    s.pool.Register("test-cloud", provider, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "test-cloud/gpt-4": {SupportsJSONObject: true, StructuredOutputBackend: "prompt_only"},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-cloud/gpt-4","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusUnprocessableEntity {
        t.Fatalf("structured failure = %d %s", rec.Code, rec.Body.String())
    }
    var body struct {
        Error string `json:"error"`
        Type string `json:"type"`
        Code string `json:"code"`
        Raw string `json:"raw"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
        t.Fatal(err)
    }
    if body.Error != "schema_validation_failed" || body.Type != "structured_output_invalid" || body.Code != "schema_validation_failed" || body.Raw != `{"operations":[]}` {
        t.Fatalf("typed failure contract incomplete: %#v", body)
    }
    if provider.attempts != 2 {
        t.Fatalf("provider attempts = %d, want 2", provider.attempts)
    }
}

func TestStructuredRoleFailoverStaysWithinTwoAttempts(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "primary", healthy: true}, contents: []string{`{"operations":[]}`, `{"operations":[]}`}}
    fallback := &sequenceChatProvider{mockProvider: mockProvider{name: "fallback", healthy: true}, contents: []string{`{"operations":[]}`, `{"operations":[]}`}}
    s := newTestServer()
    s.pool.Register("primary", primary, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:patch": {Primary: "primary/first", Fallback: "fallback/second"}}
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "primary/first": {SupportsJSONObject: true},
        "fallback/second": {SupportsJSONObject: true},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:patch","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusUnprocessableEntity {
        t.Fatalf("structured role response = %d %s", rec.Code, rec.Body.String())
    }
    if total := primary.attempts + fallback.attempts; total != 2 {
        t.Fatalf("provider attempts = %d (primary=%d fallback=%d), want 2", total, primary.attempts, fallback.attempts)
    }
}

func TestStructuredRoleExhaustionDoesNotMaskValidationFailure(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "primary", healthy: true}, contents: []string{`{"operations":[]}`}, errs: []error{nil, errors.New("transport failed")}}
    fallback := &sequenceChatProvider{mockProvider: mockProvider{name: "fallback", healthy: false}}
    s := newTestServer()
    s.pool.Register("primary", primary, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:patch": {Primary: "primary/first", Fallback: "fallback/second"}}
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "primary/first": {SupportsJSONObject: true},
        "fallback/second": {SupportsJSONObject: true},
    }
    ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
    defer cancel()
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:patch","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    req = req.WithContext(ctx)
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusUnprocessableEntity || primary.attempts != 2 || fallback.attempts != 0 {
        t.Fatalf("joined role error masked validation = %d primary=%d fallback=%d body=%s", rec.Code, primary.attempts, fallback.attempts, rec.Body.String())
    }
    var body struct {
        Error string `json:"error"`
        Raw string `json:"raw"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
        t.Fatal(err)
    }
    if body.Error != "schema_validation_failed" || body.Raw != `{"operations":[]}` {
        t.Fatalf("typed role exhaustion validation failure = %#v", body)
    }
}

func TestStructuredRoleTransportFailureUsesFallbackWithinTwoAttempts(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "primary", healthy: true}, errs: []error{errors.New("transport failed")}}
    fallback := &sequenceChatProvider{mockProvider: mockProvider{name: "fallback", healthy: true}, contents: []string{`{"operations":[{"op":"replace","path":"/title"}]}`}}
    s := newTestServer()
    s.pool.Register("primary", primary, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:patch": {Primary: "primary/first", Fallback: "fallback/second"}}
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "primary/first": {SupportsJSONObject: true},
        "fallback/second": {SupportsJSONObject: true},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:patch","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("structured transport fallback = %d %s", rec.Code, rec.Body.String())
    }
    if primary.attempts != 1 || fallback.attempts != 1 {
        t.Fatalf("attempts primary=%d fallback=%d, want one each", primary.attempts, fallback.attempts)
    }
    if fallback.requests[0].Model != "second" {
        t.Fatalf("fallback model = %q, want second", fallback.requests[0].Model)
    }
    if rec.Header().Get("X-Gateway-Model") != "fallback/second" {
        t.Fatalf("final model header = %q", rec.Header().Get("X-Gateway-Model"))
    }
}

func TestStructuredRoleFallbackNormalizesToItsOwnCapability(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "primary", healthy: true}, errs: []error{errors.New("transport failed")}}
    fallback := &sequenceChatProvider{mockProvider: mockProvider{name: "fallback", healthy: true}, contents: []string{`{"operations":[{"op":"replace","path":"/title"}]}`}}
    s := newTestServer()
    s.pool.Register("primary", primary, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://primary.invalid", Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://fallback.invalid", Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:patch": {Primary: "primary/first", Fallback: "fallback/second"}}
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "primary/first": {SupportsJSONSchema: true, StructuredOutputBackend: "openai"},
        "fallback/second": {SupportsJSONObject: true, StructuredOutputBackend: "prompt_only"},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:patch","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusOK || fallback.attempts != 1 {
        t.Fatalf("fallback capability response = %d attempts=%d body=%s", rec.Code, fallback.attempts, rec.Body.String())
    }
    format, ok := fallback.requests[0].ResponseFormat.(map[string]any)
    if !ok || format["type"] != "json_object" {
        t.Fatalf("fallback received unsupported native schema: %#v", fallback.requests[0].ResponseFormat)
    }
    if len(fallback.requests[0].Messages) == 0 {
        t.Fatal("fallback schema prompt missing")
    }
    prompt, _ := fallback.requests[0].Messages[0].Content.(string)
    if !strings.Contains(prompt, `"required"`) {
        t.Fatalf("fallback schema prompt = %#v", fallback.requests[0].Messages[0].Content)
    }
}

func TestStructuredInvalidThenTransportFailureStaysWithinTwoAttempts(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "primary", healthy: true}, contents: []string{`{"operations":[]}`}, errs: []error{nil, errors.New("transport failed")}}
    fallback := &sequenceChatProvider{mockProvider: mockProvider{name: "fallback", healthy: true}, contents: []string{`{"operations":[{"op":"replace","path":"/title"}]}`}}
    s := newTestServer()
    s.pool.Register("primary", primary, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.pool.Register("fallback", fallback, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.cfg.Config.Roles = map[string]config.RoleConfig{"role:patch": {Primary: "primary/first", Fallback: "fallback/second"}}
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "primary/first": {SupportsJSONObject: true},
        "fallback/second": {SupportsJSONObject: true},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"role:patch","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if total := primary.attempts + fallback.attempts; total != 2 {
        t.Fatalf("structured retry plus failover attempts = %d (primary=%d fallback=%d), want 2", total, primary.attempts, fallback.attempts)
    }
}

func TestStructuredHelperRespectsShellTenantModelPolicy(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "test-cloud", healthy: true}, contents: []string{`{"operations":[]}`, `{"operations":[]}`}}
    helper := &sequenceChatProvider{mockProvider: mockProvider{name: "repair", healthy: true}, contents: []string{`{"operations":[{"op":"replace","path":"/title"}]}`}}
    s := newTestServer()
    s.pool.Register("test-cloud", primary, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://cloud.invalid", Enabled: true})
    s.pool.Register("repair", helper, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://repair.invalid", Enabled: true})
    s.cfg.Config.Backends = map[string]config.BackendConfig{
        "test-cloud": {Type: "openai-compatible", BaseURL: "https://cloud.invalid", Enabled: true},
        "repair": {Type: "openai-compatible", BaseURL: "https://repair.invalid", Enabled: true},
    }
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "test-cloud/gpt-4": {RepairModel: "repair/fast"},
        "repair/fast": {SupportsJSONObject: true},
    }
    s.initModelPolicyStore()
    if err := s.modelPolicies.SetPolicy("local", modelpolicy.Policy{UserAllowlist: []string{"gpt-4"}}); err != nil {
        t.Fatal(err)
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-cloud/gpt-4","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    req = req.WithContext(withShellClaims(req.Context(), shell.SessionClaims{Sub: "user-1", TenantID: "local"}))
    var logs strings.Builder
    previous := slog.Default()
    slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
    t.Cleanup(func() { slog.SetDefault(previous) })
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusUnprocessableEntity || primary.attempts != 2 || helper.attempts != 0 {
        t.Fatalf("disallowed helper response = %d primary=%d helper=%d body=%s logs=%s", rec.Code, primary.attempts, helper.attempts, rec.Body.String(), logs.String())
    }
    var body struct {
        Error string `json:"error"`
        Raw string `json:"raw"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
        t.Fatal(err)
    }
    if body.Error != "schema_validation_failed" || body.Raw != `{"operations":[]}` {
        t.Fatalf("disallowed helper typed failure = %#v", body)
    }
}

func TestStructuredHelperTransportFailureReturnsOriginalRawTypedFailure(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "test-cloud", healthy: true}, contents: []string{`{"operations":[]}`}}
    helper := &sequenceChatProvider{mockProvider: mockProvider{name: "repair", healthy: true}, contents: []string{""}, errs: []error{errors.New("repair transport failed")}}
    s := newTestServer()
    s.pool.Register("test-cloud", primary, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://cloud.invalid", Enabled: true})
    s.pool.Register("repair", helper, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://repair.invalid", Enabled: true})
    if s.cfg.Config.Backends == nil {
        s.cfg.Config.Backends = make(map[string]config.BackendConfig)
    }
    s.cfg.Config.Backends["repair"] = config.BackendConfig{Type: "openai-compatible", BaseURL: "https://repair.invalid", Enabled: true}
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "test-cloud/gpt-4": {RepairModel: "repair/fast"},
        "repair/fast": {SupportsJSONObject: true},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-cloud/gpt-4","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusUnprocessableEntity {
        t.Fatalf("helper transport failure = %d %s", rec.Code, rec.Body.String())
    }
    var body struct {
        Error string `json:"error"`
        Code string `json:"code"`
        Raw string `json:"raw"`
    }
    if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
        t.Fatal(err)
    }
    if body.Error != "schema_validation_failed" || body.Code != "schema_validation_failed" || body.Raw != `{"operations":[]}` {
        t.Fatalf("helper transport typed failure = %#v", body)
    }
    if primary.attempts != 1 || helper.attempts != 1 {
        t.Fatalf("helper transport attempts primary=%d helper=%d", primary.attempts, helper.attempts)
    }
}

func TestStructuredIssueLocalHelperUsesConfiguredBackend(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}, contents: []string{"unused"}}
    s := newTestServer()
    backend := config.BackendConfig{Type: "fusion-mlx", Enabled: true}
    s.pool.Register("fusion-mlx", primary, backend)
    s.cfg.Config.Backends = map[string]config.BackendConfig{"fusion-mlx": backend}
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "fusion-mlx/source": {RepairModel: "mlx-community/Qwen3-32B-4bit"},
        "fusion-mlx/mlx-community/Qwen3-32B-4bit": {SupportsJSONObject: true},
    }
    resolver := s.structuredRepairResolver(context.Background(), "fusion-mlx/source", `{"operations":[]}`, []byte(structured858TestSchema))
    if resolver == nil {
        t.Fatal("issue-compatible local helper was not resolved")
    }
    if _, err := resolver(context.Background(), &adapter.ChatRequest{}); err != nil {
        t.Fatal(err)
    }
    if primary.requests[0].Model != "mlx-community/Qwen3-32B-4bit" {
        t.Fatalf("local helper model = %q", primary.requests[0].Model)
    }
}

func TestStructuredPromptOnlyModelUsesHelperRepairWithinTwoAttempts(t *testing.T) {
    primary := &sequenceChatProvider{mockProvider: mockProvider{name: "test-cloud", healthy: true}, contents: []string{`{"operations":[]}`}}
    helper := &sequenceChatProvider{mockProvider: mockProvider{name: "repair", healthy: true}, contents: []string{`{"operations":[{"op":"replace","path":"/title"}]}`}}
    s := newTestServer()
    s.pool.Register("test-cloud", primary, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://cloud.invalid", Enabled: true})
    s.pool.Register("repair", helper, config.BackendConfig{Type: "openai-compatible", BaseURL: "https://repair.invalid", Enabled: true})
    if s.cfg.Config.Backends == nil {
        s.cfg.Config.Backends = make(map[string]config.BackendConfig)
    }
    s.cfg.Config.Backends["repair"] = config.BackendConfig{Type: "openai-compatible", BaseURL: "https://repair.invalid", Enabled: true}
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "test-cloud/gpt-4": {RepairModel: "repair/fast"},
        "repair/fast": {SupportsJSONObject: true},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-cloud/gpt-4","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusOK {
        t.Fatalf("helper repair response = %d %s", rec.Code, rec.Body.String())
    }
    if primary.attempts != 1 || helper.attempts != 1 {
        t.Fatalf("repair attempts primary=%d helper=%d, want one each", primary.attempts, helper.attempts)
    }
    repairReq := helper.requests[0]
    if repairReq.Model != "fast" || repairReq.Temperature == nil || *repairReq.Temperature != 0 {
        t.Fatalf("repair request model/temperature = %q/%v", repairReq.Model, repairReq.Temperature)
    }
    if format, ok := repairReq.ResponseFormat.(map[string]any); !ok || format["type"] != "json_object" {
        t.Fatalf("helper capability was not applied: %#v", repairReq.ResponseFormat)
    }
    prompt, ok := repairReq.Messages[0].Content.(string)
    if !ok || !strings.Contains(prompt, `{"operations":[]}`) || !strings.Contains(prompt, `"required"`) {
        t.Fatalf("repair prompt missing schema or invalid output: %#v", repairReq.Messages[0].Content)
    }
    var response adapter.ChatResponse
    if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
        t.Fatal(err)
    }
    content := response.Choices[0].Message.(map[string]any)["content"]
    if content != `{"operations":[{"op":"replace","path":"/title"}]}` {
        t.Fatalf("repaired content = %#v", content)
    }
}

func TestStructuredInvalidLocalResponseCannotReturnUnvalidatedCloudSuccess(t *testing.T) {
    local := &sequenceChatProvider{mockProvider: mockProvider{name: "fusion-mlx", healthy: true}, contents: []string{`{"operations":[]}`, `{"operations":[]}`}}
    cloud := &sequenceChatProvider{mockProvider: mockProvider{name: "test-cloud", healthy: true}, contents: []string{`not-json`}}
    s := newTestServer()
    s.pool.Register("fusion-mlx", local, config.BackendConfig{Type: "fusion-mlx", Enabled: true})
    s.pool.Register("test-cloud", cloud, config.BackendConfig{Type: "openai-compatible", Enabled: true})
    s.router.SetLocalReady(true)
    s.cfg.Config.Routing.TokenThreshold = 10000
    s.cfg.Config.Routing.Fallback.Overflow.Enabled = true
    s.cfg.Config.ModelCapabilities = map[string]config.ModelCapabilityConfig{
        "fusion-mlx/test-model": {SupportsJSONObject: true},
        "test-cloud/test-model": {SupportsJSONObject: true},
    }
    req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-model","messages":[],"response_format":{"type":"json_schema","json_schema":{"schema":`+structured858TestSchema+`}}}`))
    rec := httptest.NewRecorder()
    s.handleChatCompletions(rec, req)
    if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "schema_validation_failed") {
        t.Fatalf("invalid structured fallback = %d %s", rec.Code, rec.Body.String())
    }
    if total := local.attempts + cloud.attempts; total != 2 {
        t.Fatalf("attempts local=%d cloud=%d total=%d, want 2", local.attempts, cloud.attempts, total)
    }
}

type sequenceChatProvider struct {
    mockProvider
    contents []string
    errs []error
    attempts int
    requests []adapter.ChatRequest
}

func (p *sequenceChatProvider) Chat(_ context.Context, req *adapter.ChatRequest) (*adapter.ChatResponse, error) {
    copied := *req
    copied.ResponseFormat = req.ResponseFormat
    p.requests = append(p.requests, copied)
    index := p.attempts
    p.attempts++
    if index < len(p.errs) && p.errs[index] != nil {
        return nil, p.errs[index]
    }
    content := p.contents[index]
    return &adapter.ChatResponse{Choices: []adapter.ChatChoice{{Message: map[string]any{"content": content}}}, Usage: adapter.UsageResponse{CompletionTokens: 4}}, nil
}
