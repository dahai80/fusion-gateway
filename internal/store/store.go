package store

import (
    "encoding/json"
    "time"
)

type RequestLog struct {
    SettlementSkipped bool `json:"-"`
    ID           string    `json:"id"`
    RequestID    string    `json:"request_id"`
    Timestamp    time.Time `json:"timestamp"`

    // TraceID (#325): the X-Fusion-Trace business trace id (client-issued
    // ULID, gateway-seeded uuid when the client omits it). One trace threads
    // gateway + upstream (rag/speech) calls; the admin trace endpoint joins
    // log rows on it.
    TraceID      string    `json:"trace_id,omitempty"`

    // CorrelationID (#765): the X-Fusion-Correlation-Id echo (#755). Stamped
    // on the usage row so tenant spend per task is queryable by joining
    // fg_request_logs to fg_correlation_logs on the id — metering economics
    // become a first-class join, not a separate silo.
    CorrelationID string `json:"correlation_id,omitempty"`

    ReplayOriginalRequestID string `json:"replay_original_request_id,omitempty"`
    ReplayID                string `json:"replay_id,omitempty"`

    APIKeyName   string `json:"api_key_name"`
    Model        string `json:"model"`
    // ModelMapped carries the client-facing qualified ("backend/model")
    // or alias form when it differs from Model (plan §13.2): Model stays
    // the bare id for aggregation, ModelMapped disambiguates the actual
    // provider pin.
    ModelMapped  string `json:"model_mapped,omitempty"`
    RequestType  string `json:"request_type"`
    IsStream     bool   `json:"is_stream"`

    ChannelName  string `json:"channel_name"`
    ChannelType  string `json:"channel_type"`
    RouteReason  string `json:"route_reason"`
    Role         string `json:"role,omitempty"`
    RolePrimary  string `json:"role_primary,omitempty"`
    FinalModel   string `json:"final_model,omitempty"`
    FallbackUsed bool   `json:"fallback_used,omitempty"`

    // RouteReceipt (RFC-012 2b, gateway#800): marshaled routing receipt —
    // decision + rejected-candidate reasons + decision latency + pricing
    // version. Metadata only by construction (never prompt content).
    RouteReceipt string `json:"route_receipt,omitempty"`

    ProjectID    string `json:"project_id,omitempty"`
    ChatID       string `json:"chat_id,omitempty"`
    SpaceID      string `json:"space_id,omitempty"`
    // Scenario (#326) is the business scenario label from the
    // X-Fusion-Scenario header (e.g. "question-gen" / "oral-scoring") —
    // the per-scenario cost aggregation and alerting key.
    Scenario     string `json:"scenario,omitempty"`

    // TryQuotaSub (#514) stamps the fusion-identity subject when the request
    // passed the try-quota gate. The quota meter reads it at finalize (the
    // outer withMiddleware defer) — same entry-pointer pattern as
    // StampAPIKeyName, since the middleware's derived ctx is invisible there.
    TryQuotaSub  string `json:"try_quota_sub,omitempty"`

    // IdentityLeaseID/IdentityTenantID (#630): lease acquired by IdentityAuth.
    // Stamped on the entry for the same reason as TryQuotaSub — the lease
    // context value lives only in the middleware's derived ctx, which the
    // outer withMiddleware defer can never read, so ReleaseLease/ReportUsage
    // previously never fired (leaked leases, zero usage metering).
    IdentityLeaseID   string `json:"identity_lease_id,omitempty"`
    IdentityTenantID  string `json:"identity_tenant_id,omitempty"`
    TryQuotaEst  int    `json:"try_quota_est,omitempty"`

    // TryQuotaPaid (gateway#779): the PAT user was past the daily free
    // budget and admitted against their tenant wallet — real usage is
    // charged to fusion-commerce at finalize/recordAndCharge.
    TryQuotaPaid bool `json:"try_quota_paid,omitempty"`

    InputTokens  int `json:"input_tokens"`
    OutputTokens int `json:"output_tokens"`
    TotalTokens  int `json:"total_tokens"`
    // CachedTokens (#421) carries upstream prompt-cache hit tokens
    // (OpenAI prompt_tokens_details.cached_tokens / Anthropic
    // cache_read_input_tokens). Zero when the backend reports none.
    CachedTokens int `json:"cached_tokens,omitempty"`
    // CacheWriteInputTokens (CE-2, survey 2026-12-23) carries the cache
    // WRITE side (Anthropic cache_creation_input_tokens; OpenAI has no
    // equivalent — zero there). Writes cost 1.25-2x base input while reads
    // cost 0.1x: recording only the read side blurred a 10x+ cost swing.
    CacheWriteInputTokens int `json:"cache_write_input_tokens,omitempty"`

    Cost         float64 `json:"cost"`
    CostUSD      float64 `json:"cost_usd"`
    LocalSavings float64 `json:"local_savings"`

    Latency      float64 `json:"latency_ms"`
    TTFT         float64 `json:"ttft_ms"`
    // TPotMS / TPotP95 / ChunkCount / TokensPerSec are the stream-latency
    // signals for the TTFT/TPOT report pipeline (plan §5.2): per-token TPOT
    // (duration-ttft)/(output_tokens-1) in ms, P95 inter-chunk gap (ms),
    // chunk count, and output tokens per second over the generation window.
    // Zero/omitted for non-stream requests.
    TPotMS       float64 `json:"tpot_ms,omitempty"`
    TPotP95      float64 `json:"tpot_p95_ms,omitempty"`
    ChunkCount   int     `json:"chunk_count,omitempty"`
    TokensPerSec float64 `json:"tokens_per_sec,omitempty"`

    StatusCode   int    `json:"status_code"`
    IsSuccess    bool   `json:"is_success"`
    // TerminalOutcome (GW-003) records the handler-observed stream end for
    // requests whose committed HTTP status cannot express it (SSE sends 200
    // before streaming). Non-clean values: client_canceled, write_failed,
    // watchdog_tripped, incomplete. Empty = clean/unknown. Finalize turns a
    // non-clean outcome into a failure row without rewriting the committed
    // status.
    TerminalOutcome string `json:"terminal_outcome,omitempty"`
    ErrorMessage string `json:"error_message,omitempty"`
    // ContainsPII (G6) stamps whether the captured payload matched any guard
    // SSOT pattern — an evidence marker on the row, independent of the pii
    // middleware action config.
    ContainsPII  bool   `json:"contains_pii,omitempty"`

    // Chunks (G10) carries per-chunk stream timings for the fg_stream_chunks
    // persistence table (capture.stream_chunks, default off). Collected by the
    // streamTiming observer, emptied by the persist sink at finalize. json:"-":
    // the in-memory log API never serializes it — it is persistence-only
    // transport, not stored state.
    Chunks []ChunkTiming `json:"-"`

    // Traffic-shape features (#752), computed once at request start from the
    // rendered prompt and stamped here so both the persist path
    // (fg_request_logs columns) and the cost record (UsageRecord.Traffic) can
    // read them at finalize. PromptSHA256 is over the rendered prompt text —
    // identity only, never content (content retention stays on the opt-in
    // capture plane).
    PromptSHA256   string  `json:"prompt_sha256,omitempty"`
    PromptLenBucket string `json:"prompt_len_bucket,omitempty"`
    MaxTokens      int     `json:"max_tokens,omitempty"`
    Temperature    float64 `json:"temperature,omitempty"`
    ToolsCount     int     `json:"tools_count,omitempty"`
    SessionID      string  `json:"session_id,omitempty"`
    // PrefixOverlap is the longest-common-prefix ratio vs the session's
    // previous prompt (0..1); negative = no prior prompt for the session.
    PrefixOverlap  float64 `json:"prefix_overlap"`
}

// ChunkTiming is one observed stream chunk for the fg_stream_chunks table
// (plan §4.1, G10). Seq starts at 1; DeltaMS is the gap to the previous
// chunk (0 for the first); Bytes is the raw-passthrough payload length,
// 0 for frames the gateway marshals in-process.
type ChunkTiming struct {
    Seq     int
    TS      time.Time
    DeltaMS float64
    Bytes   int
}

type APIKeyEntry struct {
    Name            string            `json:"name"`
    KeyPrefix       string            `json:"key_prefix"`
    KeyHash         string            `json:"key_hash,omitempty"`
    Status          string            `json:"status"`
    QuotaLimit      float64           `json:"quota_limit"`
    QuotaUsed       float64           `json:"quota_used"`
    QuotaRemaining  float64           `json:"quota_remaining"`
    AllowedModels   []string          `json:"allowed_models"`
    RPM             int               `json:"rpm"`
    TPM             int               `json:"tpm"`
    ExpiresAt       *time.Time        `json:"expires_at"`
    BudgetLimit     float64           `json:"budget_limit"`
    DailyBudgetLimit float64          `json:"daily_budget_limit"`
    DailyUsed       float64           `json:"daily_used"`
    DailyDate       string            `json:"daily_date"`
    AllowedBackends []string          `json:"allowed_backends"`
    ModelModules    []string          `json:"model_modules"`
    // Scopes (#262 K2) is the module×action grant matrix for /v1/*
    // enforcement ("chat", "rag", "chat:generate", "*"). Empty = no scope
    // restriction (legacy/admin keys keep their historical behavior).
    Scopes []string `json:"scopes,omitempty"`
    // KeyPrevHash/KeyRotatedAt (#262 K2) carry the pre-rotation key hash and
    // the rotation timestamp: the previous key stays valid for the rotation
    // grace window (auth.key_rotation_grace, dual-active semantics).
    KeyPrevHash string     `json:"key_prev_hash,omitempty"`
    KeyRotatedAt *time.Time `json:"key_rotated_at,omitempty"`
    Metadata        map[string]string `json:"metadata"`
    CreatedAt       time.Time         `json:"created_at"`
    UpdatedAt       time.Time         `json:"updated_at"`
}

type ChannelEntry struct {
    Name      string    `json:"name"`
    Type      string    `json:"type"`
    Provider  string    `json:"provider"`
    BaseURL   string    `json:"base_url"`
    Status    string    `json:"status"`
    Priority  int       `json:"priority"`
    Weight    int       `json:"weight"`
    Models    []string  `json:"models"`
    Enabled   bool      `json:"enabled"`
    CreatedAt time.Time `json:"created_at"`
    UpdatedAt time.Time `json:"updated_at"`
}

type LogFilter struct {
    StartTime *time.Time `json:"start_time,omitempty"`
    EndTime   *time.Time `json:"end_time,omitempty"`
    KeyName   string     `json:"key_name,omitempty"`
    Model     string     `json:"model,omitempty"`
    Channel   string     `json:"channel,omitempty"`
    Status    string     `json:"status,omitempty"`
    // ProjectID (#290) filters by the X-Fusion-Project-Id header captured on
    // the request — the per-project audit export key for downstream
    // consumers (EnviPermit). Empty = no restriction.
    ProjectID string     `json:"project_id,omitempty"`
    // TraceID (#325) filters by the X-Fusion-Trace business trace id —
    // exact match; the admin trace query endpoint's key.
    TraceID   string     `json:"trace_id,omitempty"`
    // Scenario (#326) filters by the X-Fusion-Scenario business label.
    Scenario  string     `json:"scenario,omitempty"`
    MinTokens int        `json:"min_tokens,omitempty"`
    MinCost   float64    `json:"min_cost,omitempty"`
    Page      int        `json:"page"`
    PageSize  int        `json:"page_size"`
}

type LogFilters struct {
    Models   []string `json:"models"`
    Channels []string `json:"channels"`
}

type TokenStat struct {
    Time         string `json:"time"`
    InputTokens  int64  `json:"input_tokens"`
    OutputTokens int64  `json:"output_tokens"`
    TotalTokens  int64  `json:"total_tokens"`
}

type CostStat struct {
    Time    string  `json:"time"`
    Cost    float64 `json:"cost"`
    CostUSD float64 `json:"cost_usd"`
    Savings float64 `json:"savings"`
}

type ModelStat struct {
    Model        string  `json:"model"`
    RequestCount int64   `json:"request_count"`
    InputTokens  int64   `json:"input_tokens"`
    OutputTokens int64   `json:"output_tokens"`
    Cost         float64 `json:"cost"`
}

type LatencyStat struct {
    Channel string  `json:"channel"`
    P50     float64 `json:"p50_ms"`
    P90     float64 `json:"p90_ms"`
    P99     float64 `json:"p99_ms"`
}

type ErrorStat struct {
    Channel   string `json:"channel"`
    Model     string `json:"model"`
    ErrorType string `json:"error_type"`
    Count     int64  `json:"count"`
}

type DashboardOverview struct {
    TotalRequests      int64              `json:"total_requests"`
    TotalTokens        int64              `json:"total_tokens"`
    TotalCost          float64            `json:"total_cost"`
    LocalHitRate       float64            `json:"local_hit_rate"`
    RequestsTrend      []TokenStat        `json:"requests_trend"`
    TokensTrend        []TokenStat        `json:"tokens_trend"`
    CostTrend          []CostTrendItem    `json:"cost_trend"`
    ModelDistribution  []ModelDistItem    `json:"model_distribution"`
    RouteDistribution  map[string]float64 `json:"route_distribution"`
}

type CostTrendItem struct {
    Date string  `json:"date"`
    Cost float64 `json:"cost"`
}

type ModelDistItem struct {
    Model string  `json:"model"`
    Count float64 `json:"count"`
}

// UsageAggItem is one (app, scenario, model) aggregation row (#326): call
// counts, token totals, and estimated cost over the requested window.
// App is the API key name (gateway-authoritative app identity); Scenario
// is the X-Fusion-Scenario label; "" in a filter means "any".
type UsageAggItem struct {
    App           string  `json:"app"`
    Scenario      string  `json:"scenario"`
    Model         string  `json:"model"`
    RequestCount  int64   `json:"request_count"`
    InputTokens   int64   `json:"input_tokens"`
    OutputTokens  int64   `json:"output_tokens"`
    TotalTokens   int64   `json:"total_tokens"`
    CostUSD       float64 `json:"cost_usd"`
}

type KeyProfitStat struct {
    KeyName      string  `json:"key_name"`
    TotalInput   int64   `json:"total_input"`
    TotalOutput  int64   `json:"total_output"`
    Ratio        float64 `json:"ratio"`
    TotalCost    float64 `json:"total_cost"`
    RequestCount int     `json:"request_count"`
}

// A3 fix: domain types migrated from sub-packages for shared Store interface

type TeamMember struct {
    UserID string `json:"user_id"`
    Role   string `json:"role"`
}

type Team struct {
    ID              string       `json:"id"`
    Name            string       `json:"name"`
    OrgID           string       `json:"org_id,omitempty"`
    QuotaLimit      float64      `json:"quota_limit"`
    QuotaUsed       float64      `json:"quota_used"`
    Members         []TeamMember `json:"members"`
    AllowedModels   []string     `json:"allowed_models,omitempty"`
    CostAccumulated float64      `json:"cost_accumulated"`
    // #159 multi-tenant quota: tier (heavy/general/light) drives the
    // priority-queue admission class; DailyQuotaLimit is a per-tenant
    // daily-reset USD cap enforced above multi-node (which stays Redis-free).
    Tier            string  `json:"tier,omitempty"`
    DailyQuotaLimit float64 `json:"daily_quota_limit,omitempty"`
    DailyQuotaUsed  float64 `json:"daily_quota_used,omitempty"`
    DailyQuotaDate  string  `json:"daily_quota_date,omitempty"`
    CreatedAt       time.Time    `json:"created_at"`
    UpdatedAt       time.Time    `json:"updated_at"`
}

type Organization struct {
    ID        string    `json:"id"`
    Name      string    `json:"name"`
    CreatedAt time.Time `json:"created_at"`
    UpdatedAt time.Time `json:"updated_at"`
}

type BatchStatus string

const (
    BatchStatusPending   BatchStatus = "pending"
    BatchStatusRunning   BatchStatus = "running"
    BatchStatusCompleted BatchStatus = "completed"
    BatchStatusFailed    BatchStatus = "failed"
    BatchStatusCancelled BatchStatus = "cancelled"
)

type BatchRequest struct {
    CustomID string          `json:"custom_id"`
    Method   string          `json:"method"`
    URL      string          `json:"url"`
    Body     json.RawMessage `json:"body"`
}

type BatchResponse struct {
    StatusCode int             `json:"status_code"`
    Body       json.RawMessage `json:"body"`
}

type BatchResult struct {
    CustomID string         `json:"custom_id"`
    Response *BatchResponse `json:"response,omitempty"`
    Error    string         `json:"error,omitempty"`
}

type Batch struct {
    ID               string         `json:"id"`
    Status           BatchStatus    `json:"status"`
    Requests         []BatchRequest `json:"requests"`
    Results          []BatchResult  `json:"results,omitempty"`
    Total            int            `json:"total"`
    Completed        int            `json:"completed"`
    Failed           int            `json:"failed"`
    CreatedAt        time.Time      `json:"created_at"`
    CompletedAt      *time.Time     `json:"completed_at,omitempty"`
    Endpoint         string         `json:"endpoint,omitempty"`
    CompletionWindow string         `json:"completion_window,omitempty"`
}

type UsageRecord struct {
    Timestamp        time.Time `json:"timestamp"`
    KeyName          string    `json:"key_name"`
    Backend          string    `json:"backend"`
    Model            string    `json:"model"`
    PromptTokens     int       `json:"prompt_tokens"`
    CompletionTokens int       `json:"completion_tokens"`
    TotalTokens      int       `json:"total_tokens"`
    CostUSD          float64   `json:"cost_usd"`
}

type CostSummary struct {
    TotalCostUSD  float64           `json:"total_cost_usd"`
    ByKey         map[string]float64 `json:"by_key"`
    ByBackend     map[string]float64 `json:"by_backend"`
    ByModel       map[string]float64 `json:"by_model"`
    TotalTokens   int               `json:"total_tokens"`
    TotalRequests int               `json:"total_requests"`
}

type Store interface {
    AppendLog(log *RequestLog) error
    QueryLogs(filter LogFilter) ([]*RequestLog, int, error)
    GetLog(id string) (*RequestLog, error)
    ExportLogs(filter LogFilter, format string) ([]byte, error)
    DistinctLogFilters() (*LogFilters, error)

    ListKeys() ([]*APIKeyEntry, error)
    GetKey(name string) (*APIKeyEntry, error)
    GetKeyByHash(hash string) (*APIKeyEntry, error)
    CreateKey(key *APIKeyEntry) error
    UpdateKey(key *APIKeyEntry) error
    DeleteKey(name string) error

    ListChannels() ([]*ChannelEntry, error)
    GetChannel(name string) (*ChannelEntry, error)
    CreateChannel(ch *ChannelEntry) error
    UpdateChannel(ch *ChannelEntry) error
    DeleteChannel(name string) error

    GetTokenStats(from, to time.Time, groupBy string) ([]*TokenStat, error)
    GetCostStats(from, to time.Time, groupBy string) ([]*CostStat, error)
    GetModelStats(from, to time.Time) ([]*ModelStat, error)
    GetLatencyStats(from, to time.Time) ([]*LatencyStat, error)
    GetErrorStats(from, to time.Time) ([]*ErrorStat, error)
    GetDashboardOverview() (*DashboardOverview, error)
    GetKeyProfitStats(from, to time.Time) ([]*KeyProfitStat, error)
    // GetUsageAggregate (#326) groups log rows by (app, scenario, model)
    // over [from, to] — call counts, tokens, cost. Empty app/scenario/model
    // means "any" (no restriction on that dimension).
    GetUsageAggregate(from, to time.Time, app, scenario, model string) ([]*UsageAggItem, error)

    CheckQuota(keyName string) (used, limit float64, exceeded bool, err error)
    DeductQuota(keyName string, amount float64) error

    // A3 fix: teams/orgs/batch/cost methods for multi-instance persistence

    // Teams
    CreateTeam(team *Team) error
    GetTeam(id string) (*Team, error)
    ListTeams() ([]*Team, error)
    UpdateTeam(team *Team) error
    DeleteTeam(id string) error
    BindKeyToTeam(apiKey, teamID string) error
    GetTeamByKey(apiKey string) (*Team, error)
    AddTeamCost(teamID string, cost float64) error
    CheckTeamQuota(teamID string) (limit, used float64, ok bool, err error)
    AddTeamMember(teamID, userID, role string) error
    RemoveTeamMember(teamID, userID string) error

    // Organizations
    CreateOrg(org *Organization) error
    GetOrg(id string) (*Organization, error)
    ListOrgs() ([]*Organization, error)
    DeleteOrg(id string) error

    // Batch
    CreateBatch(requests []BatchRequest, endpoint, window string) (*Batch, error)
    GetBatch(id string) (*Batch, error)
    ListBatches() ([]*Batch, error)
    CancelBatch(id string) (*Batch, error)
    UpdateBatch(batch *Batch) error

    // Cost
    RecordUsage(keyName, backend, model string, promptTokens, completionTokens int, costUSD float64) error
    GetCostSummary(keyName string) (*CostSummary, error)
    GetCostSummaryAll() (*CostSummary, error)
}
