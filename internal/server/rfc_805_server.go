package server

// RFC-012 stages 2-4 server-side wiring (gateway#805): the harness
// transition header and the warm-prefix feedback loop from response usage.

import (
    "context"
    "net/http"
    "strings"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
)

// harnessStateFromReq (#805): RFC stage-4b transition context from the
// calling harness (X-Fusion-Harness-State). Metadata only — it biases
// routing, never authentication or content handling.
func harnessStateFromReq(r *http.Request) string {
    if r == nil {
        return ""
    }
    return strings.ToLower(strings.TrimSpace(r.Header.Get("X-Fusion-Harness-State")))
}

// tierHintFromReq (#820): raw X-Fusion-Tier value; validation/normalization
// happens router-side (normalizeTierHint warns on unknown values).
func tierHintFromReq(r *http.Request) string {
    if r == nil {
        return ""
    }
    return strings.TrimSpace(r.Header.Get("X-Fusion-Tier"))
}

// recordWarmPrefix (#805): feed the engine's per-session warm-prefix table
// from the response usage (prompt-cache hit size, #421). No-op without a
// session id or without reported cache hits.
func (s *Server) recordWarmPrefix(ctx context.Context, model string, cachedTokens int) {
    if s == nil || cachedTokens <= 0 || model == "" {
        return
    }
    spaceID := adapter.SpaceIDFromContext(ctx)
    if spaceID == "" {
        return
    }
    s.router.RecordWarmPrefix(spaceID, model, int64(cachedTokens))
}
