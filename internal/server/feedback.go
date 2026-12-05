package server

// fusion-site#215: structured in-site feedback ingest. The site BFF
// (fusion-site /api/feedback) verifies the local SVG CAPTCHA and applies a
// per-IP rate limit, then forwards here; this handler is the only writer of
// user feedback rows into fusion_ops.feedback (Loop A schema family,
// dahai80/fusion-ops migration 0008). Loopback-only: public nginx does not
// route /api/feedback, so the Bearer check (shell admin key / master key)
// is defense in depth, not the perimeter.

import (
    "context"
    "crypto/rand"
    "crypto/subtle"
    "encoding/hex"
    "encoding/json"
    "fmt"
    "log/slog"
    "net/http"
    "strings"
    "sync"
    "time"

    "github.com/jackc/pgx/v5/pgxpool"
)

const feedbackMaxDescription = 2000

// feedbackClasses is the widget's closed type set; anything else is a 400.
var feedbackClasses = map[string]bool{"bug": true, "feature": true, "experience": true}

// FeedbackStore lazily pools the fusion_ops PostgreSQL connection used by
// the feedback ingest. User-submitted volume is tiny, so the pool is built
// on first insert; a nil DSN keeps the endpoint returning 503 (visible
// misconfiguration, not a silent drop).
type FeedbackStore struct {
    mu   sync.Mutex
    dsn  string
    pool *pgxpool.Pool
}

func NewFeedbackStore(dsn string) *FeedbackStore {
    return &FeedbackStore{dsn: dsn}
}

func (f *FeedbackStore) acquire(ctx context.Context) (*pgxpool.Pool, error) {
    f.mu.Lock()
    defer f.mu.Unlock()
    if f.pool != nil {
        return f.pool, nil
    }
    cfg, err := pgxpool.ParseConfig(f.dsn)
    if err != nil {
        return nil, fmt.Errorf("feedback dsn: %w", err)
    }
    // Two conns cover the ingest comfortably; keeps the gateway footprint flat.
    cfg.MaxConns = 2
    pool, err := pgxpool.NewWithConfig(ctx, cfg)
    if err != nil {
        return nil, fmt.Errorf("feedback pool: %w", err)
    }
    f.pool = pool
    return pool, nil
}

func (f *FeedbackStore) Insert(ctx context.Context, class string, payload map[string]any) (string, error) {
    pool, err := f.acquire(ctx)
    if err != nil {
        return "", err
    }
    raw := make([]byte, 8)
    if _, err := rand.Read(raw); err != nil {
        return "", fmt.Errorf("feedback id entropy: %w", err)
    }
    messageID := "fb-" + hex.EncodeToString(raw)
    body, err := json.Marshal(payload)
    if err != nil {
        return "", fmt.Errorf("feedback payload: %w", err)
    }
    _, err = pool.Exec(ctx,
        "INSERT INTO feedback (message_id, class, payload) VALUES ($1, $2, $3::jsonb)",
        messageID, class, body)
    if err != nil {
        return "", fmt.Errorf("feedback insert: %w", err)
    }
    return messageID, nil
}

// Close releases the pool (called on shutdown; nil-safe).
func (f *FeedbackStore) Close() {
    f.mu.Lock()
    defer f.mu.Unlock()
    if f.pool != nil {
        f.pool.Close()
        f.pool = nil
    }
}

// handleFeedback implements POST /api/feedback.
func (s *Server) handleFeedback(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodPost {
        writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }
    token := bearerToken(r)
    if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(s.feedbackAdminToken())) != 1 {
        writeJSONError(w, http.StatusUnauthorized, "invalid credential")
        return
    }
    if s.feedbackStore == nil {
        writeJSONError(w, http.StatusServiceUnavailable, "feedback store not configured")
        return
    }
    var body struct {
        Type        string `json:"type"`
        Description string `json:"description"`
        Path        string `json:"path"`
        Contact     string `json:"contact"`
    }
    dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
    if err := dec.Decode(&body); err != nil {
        writeJSONError(w, http.StatusBadRequest, "invalid json body")
        return
    }
    body.Type = strings.ToLower(strings.TrimSpace(body.Type))
    body.Description = strings.TrimSpace(body.Description)
    if !feedbackClasses[body.Type] {
        writeJSONError(w, http.StatusBadRequest, "type must be one of: bug, feature, experience")
        return
    }
    if body.Description == "" || len(body.Description) > feedbackMaxDescription {
        writeJSONError(w, http.StatusBadRequest, "description required, max 2000 chars")
        return
    }
    if len(body.Path) > 500 {
        body.Path = body.Path[:500]
    }
    if len(body.Contact) > 200 {
        body.Contact = body.Contact[:200]
    }
    payload := map[string]any{
        "description": body.Description,
        "path":        body.Path,
        "contact":     body.Contact,
        "source":      "site",
        "user_agent":  truncate(strings.TrimSpace(r.Header.Get("User-Agent")), 200),
    }
    ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
    defer cancel()
    messageID, err := s.feedbackStore.Insert(ctx, body.Type, payload)
    if err != nil {
        slog.Error("feedback ingest failed", "error", err)
        writeJSONError(w, http.StatusInternalServerError, "feedback write failed")
        return
    }
    slog.Info("feedback ingested", "message_id", messageID, "class", body.Type, "path", body.Path)
    w.Header().Set("Content-Type", "application/json")
    w.WriteHeader(http.StatusOK)
    fmt.Fprintf(w, `{"ok":true,"message_id":%q}`, messageID)
}

// feedbackAdminToken is the shared secret the site BFF presents: the shell
// admin key (same credential family as the heartbeat admin check).
func (s *Server) feedbackAdminToken() string {
    if s.cfg == nil {
        return ""
    }
    return s.cfg.Config.Shell.AdminKey
}

func truncate(s string, n int) string {
    if len(s) > n {
        return s[:n]
    }
    return s
}
