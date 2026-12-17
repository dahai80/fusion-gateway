package server

import (
    "bytes"
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "log/slog"
    "net/http"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/config"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

type StructuredOutputError struct {
    Raw string
    Cause error
}

func (e *StructuredOutputError) Error() string {
    return fmt.Sprintf("schema_validation_failed: %v", e.Cause)
}

func (e *StructuredOutputError) Unwrap() error {
    return e.Cause
}

type structuredChatFunc func(context.Context, *adapter.ChatRequest) (*adapter.ChatResponse, error)

type structuredAttemptContextKey struct{}

type structuredAttemptBudget struct {
    used int
    initialConsumed bool
    lastRaw string
}

func structuredLastRaw(ctx context.Context) string {
    budget, _ := ctx.Value(structuredAttemptContextKey{}).(*structuredAttemptBudget)
    if budget == nil {
        return ""
    }
    return budget.lastRaw
}

func withStructuredAttemptBudget(ctx context.Context) context.Context {
    return context.WithValue(ctx, structuredAttemptContextKey{}, &structuredAttemptBudget{})
}

func consumeStructuredAttempt(ctx context.Context) bool {
    budget, ok := ctx.Value(structuredAttemptContextKey{}).(*structuredAttemptBudget)
    if !ok {
        return true
    }
    if budget.used >= 2 {
        return false
    }
    budget.used++
    return true
}

func consumeInitialStructuredAttempt(ctx context.Context) bool {
    budget, ok := ctx.Value(structuredAttemptContextKey{}).(*structuredAttemptBudget)
    if !ok || budget.initialConsumed {
        return true
    }
    budget.initialConsumed = true
    return consumeStructuredAttempt(ctx)
}

type structuredRepairResolver func(context.Context, string, string, []byte) structuredChatFunc

type structuredRepairContextKey struct{}

func withStructuredRepairResolver(ctx context.Context, resolver structuredRepairResolver, model string) context.Context {
    return context.WithValue(ctx, structuredRepairContextKey{}, struct {
        resolver structuredRepairResolver
        model string
    }{resolver: resolver, model: model})
}

func structuredRepairCall(ctx context.Context, raw string, schema []byte) (structuredChatFunc, bool) {
    configured, ok := ctx.Value(structuredRepairContextKey{}).(struct {
        resolver structuredRepairResolver
        model string
    })
    if !ok || configured.resolver == nil {
        return nil, false
    }
    capability := configured.resolver(ctx, configured.model, raw, schema)
    return capability, capability != nil
}

func (s *Server) structuredRepairResolver(ctx context.Context, model, raw string, schema []byte) structuredChatFunc {
    snap := s.snapshot()
    source := s.resolveModelIdentity(model)
    capability := capabilityForModel(snap.Config, source)
    if capability.RepairModel == "" {
        return nil
    }
    target := config.ResolveRoleCandidate(&snap.Config, capability.RepairModel)
    provider, ok := s.pool.Get(target.Backend)
    if !ok {
        slog.Error("structured repair model backend unavailable", "repair_model", target.Qualified())
        return nil
    }
    accessRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", nil)
    if err != nil || !middleware.CheckModelAllowlist(accessRequest, target.Bare) || !middleware.CheckBackendAccess(accessRequest, target.Backend) {
        slog.Warn("structured repair model rejected by authenticated access policy", "repair_model", target.Qualified())
        return nil
    }
    if claims := shellClaimsFrom(ctx); claims.Sub != "" {
        tenant := claims.TenantID
        if tenant == "" {
            tenant = "local"
        }
        if !s.modelPolicyAllowsModel(tenant, target.Bare) {
            slog.Warn("structured repair model rejected by shell tenant model policy", "repair_model", target.Qualified(), "tenant", tenant)
            return nil
        }
    }
    if !s.pool.IsLocalProvider(target.Backend) && !router.PrivacyCloudAllowed(ctx, config.GetSnapshot()) {
        slog.Warn("structured repair model rejected by privacy routing", "repair_model", target.Qualified())
        return nil
    }
    repairFormat, _, err := normalizeStructuredRequest(map[string]any{
        "type": "json_schema", "json_schema": map[string]any{"schema": json.RawMessage(schema)},
    }, capabilityForModel(snap.Config, target), nil)
    if err != nil {
        slog.Error("structured repair model capability rejected", "repair_model", target.Qualified(), "error", err)
        return nil
    }
    return func(ctx context.Context, original *adapter.ChatRequest) (*adapter.ChatResponse, error) {
        zero := 0.0
        repairReq := &adapter.ChatRequest{
            Model: target.Bare,
            RouteHealthModel: target.Bare,
            Messages: []adapter.ChatMessage{{Role: "system", Content: structuredRepairPrompt(raw, schema)}},
            Temperature: &zero,
            ResponseFormat: repairFormat,
            MaxTokens: original.MaxTokens,
        }
        slog.Info("dispatching structured output repair", "source_model", source.Qualified(), "repair_model", target.Qualified())
        return provider.Chat(ctx, repairReq)
    }
}

func structuredRepairPrompt(raw string, schema []byte) string {
    return "Repair the invalid JSON so it matches the supplied JSON Schema. Return only corrected JSON with no commentary.\nSchema: " + string(schema) + "\nInvalid JSON: " + raw
}

var errStructuredAttemptsExhausted = errors.New("structured output provider attempts exhausted")

func validateStructuredContent(schemaData []byte, content string) error {
    schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaData))
    if err != nil {
        return fmt.Errorf("invalid JSON Schema: %w", err)
    }
    compiler := jsonschema.NewCompiler()
    if err := compiler.AddResource("gateway-schema.json", schemaDoc); err != nil {
        return fmt.Errorf("register JSON Schema: %w", err)
    }
    schema, err := compiler.Compile("gateway-schema.json")
    if err != nil {
        return fmt.Errorf("compile JSON Schema: %w", err)
    }
    contentDoc, err := jsonschema.UnmarshalJSON(bytes.NewBufferString(content))
    if err != nil {
        return fmt.Errorf("invalid JSON response: %w", err)
    }
    if err := schema.Validate(contentDoc); err != nil {
        return fmt.Errorf("JSON Schema validation failed: %w", err)
    }
    return nil
}

func normalizeStructuredRequest(format any, capability config.ModelCapabilityConfig, messages []adapter.ChatMessage) (any, string, error) {
    root, ok := format.(map[string]any)
    if !ok || root["type"] != "json_schema" {
        return format, "", nil
    }
    wrapper, ok := root["json_schema"].(map[string]any)
    if !ok {
        return nil, "", errors.New("response_format.json_schema must be an object")
    }
    rawSchema := wrapper["schema"]
    if rawSchema == nil {
        rawSchema = wrapper
    }
    normalized := make(map[string]any)
    switch schema := rawSchema.(type) {
    case map[string]any:
        for key, value := range schema {
            if key != "name" && key != "strict" && key != "description" {
                normalized[key] = value
            }
        }
    case json.RawMessage:
        if err := json.Unmarshal(schema, &normalized); err != nil {
            return nil, "", fmt.Errorf("decode JSON Schema: %w", err)
        }
    default:
        return nil, "", errors.New("response_format.json_schema.schema must be an object")
    }
    schemaData, err := json.Marshal(normalized)
    if err != nil {
        return nil, "", fmt.Errorf("marshal normalized JSON Schema: %w", err)
    }
    schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaData))
    if err != nil {
        return nil, "", fmt.Errorf("invalid JSON Schema: %w", err)
    }
    compiler := jsonschema.NewCompiler()
    if err := compiler.AddResource("gateway-request.json", schemaDoc); err != nil {
        return nil, "", err
    }
    if _, err := compiler.Compile("gateway-request.json"); err != nil {
        return nil, "", fmt.Errorf("invalid JSON Schema: %w", err)
    }
    if capability.SupportsJSONSchema {
        switch capability.StructuredOutputBackend {
        case "xgrammar", "outlines", "openai", "gbnf":
        default:
            return nil, "", errors.New("structured output backend has unproven json_schema support")
        }
        return format, string(schemaData), nil
    }
    if capability.StructuredOutputBackend == "xgrammar" || capability.StructuredOutputBackend == "outlines" {
        return nil, "", errors.New("structured output backend has unproven json_schema support")
    }
    if capability.SupportsJSONObject {
        return map[string]any{"type": "json_object"}, string(schemaData), nil
    }
    return nil, string(schemaData), nil
}

func executeStructuredChat(ctx context.Context, req *adapter.ChatRequest, call structuredChatFunc, schema []byte) (*adapter.ChatResponse, error) {
    consumeInitialStructuredAttempt(ctx)
    originalTemperature := req.Temperature
    originalFormat := req.ResponseFormat
    originalMessages := req.Messages
    defer func() {
        req.Temperature = originalTemperature
        req.ResponseFormat = originalFormat
        req.Messages = originalMessages
    }()
    var lastRaw string
    var lastErr error
    for attempt := 1; attempt <= 2; attempt++ {
        if attempt > 1 && !consumeStructuredAttempt(ctx) {
            slog.Warn("structured execution budget exhausted", "model", req.Model, "attempt", attempt)
            return nil, &StructuredOutputError{Raw: lastRaw, Cause: errors.Join(lastErr, errStructuredAttemptsExhausted)}
        }
        if attempt == 2 {
            zero := 0.0
            req.Temperature = &zero
            req.Messages = appendStructuredInstruction(req.Messages, schema, true)
            slog.Warn("retrying invalid structured response", "attempt", attempt)
        }
        resp, err := call(ctx, req)
        if err != nil {
            slog.Error("structured provider call failed", "model", req.Model, "attempt", attempt, "error", err)
            return nil, err
        }
        raw, err := structuredResponseContent(resp)
        if err == nil {
            err = validateStructuredContent(schema, raw)
        }
        if err == nil {
            return resp, nil
        }
        lastRaw = raw
        lastErr = err
        if budget, _ := ctx.Value(structuredAttemptContextKey{}).(*structuredAttemptBudget); budget != nil {
            budget.lastRaw = raw
        }
        slog.Warn("structured response failed schema validation", "attempt", attempt, "error", err)
        if attempt == 1 {
            if repair, ok := structuredRepairCall(ctx, raw, schema); ok {
                zero := 0.0
                req.Temperature = &zero
                slog.Info("using configured helper model for structured output repair")
                if !consumeStructuredAttempt(ctx) {
                    return nil, &StructuredOutputError{Raw: raw, Cause: errors.Join(err, errStructuredAttemptsExhausted)}
                }
                resp, err := repair(ctx, req)
                if err != nil {
                    return nil, &StructuredOutputError{Raw: raw, Cause: fmt.Errorf("helper repair failed after invalid source response: %w", err)}
                }
                repairedRaw, repairErr := structuredResponseContent(resp)
                if repairErr == nil {
                    repairErr = validateStructuredContent(schema, repairedRaw)
                }
                if repairErr == nil {
                    return resp, nil
                }
                return nil, &StructuredOutputError{Raw: repairedRaw, Cause: repairErr}
            }
        }
    }
    return nil, &StructuredOutputError{Raw: lastRaw, Cause: lastErr}
}

func structuredResponseContent(resp *adapter.ChatResponse) (string, error) {
    if resp == nil || len(resp.Choices) == 0 {
        return "", errors.New("structured response has no choices")
    }
    message, ok := resp.Choices[0].Message.(map[string]any)
    if !ok {
        return "", errors.New("structured response message is not an object")
    }
    content, ok := message["content"].(string)
    if !ok {
        return "", errors.New("structured response content is not a string")
    }
    return content, nil
}

func appendStructuredInstruction(messages []adapter.ChatMessage, schema []byte, retry bool) []adapter.ChatMessage {
    prompt := "Return only JSON matching this JSON Schema: " + string(schema)
    if retry {
        prompt = "Previous output failed schema validation. Return only corrected JSON with no commentary. " + prompt
    }
    copied := append([]adapter.ChatMessage(nil), messages...)
    return append([]adapter.ChatMessage{{Role: "system", Content: prompt}}, copied...)
}
