package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"crypto/subtle"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"runtime/debug"

	"github.com/fusion-gateway/fusion-gateway/internal/adapter"
	"github.com/fusion-gateway/fusion-gateway/internal/admin"
	adminui "github.com/fusion-gateway/fusion-gateway/internal/admin/ui"
	"github.com/fusion-gateway/fusion-gateway/internal/attemptjournal"
	"github.com/fusion-gateway/fusion-gateway/internal/billing"
	"github.com/fusion-gateway/fusion-gateway/internal/browser"
	"github.com/fusion-gateway/fusion-gateway/internal/budgetjournal"
	"github.com/fusion-gateway/fusion-gateway/internal/cache"
	"github.com/fusion-gateway/fusion-gateway/internal/cluster"
	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/connector"
	"github.com/fusion-gateway/fusion-gateway/internal/correlation"
	"github.com/fusion-gateway/fusion-gateway/internal/cost"
	"github.com/fusion-gateway/fusion-gateway/internal/crypto"
	"github.com/fusion-gateway/fusion-gateway/internal/exchange"
	"github.com/fusion-gateway/fusion-gateway/internal/filelog"
	"github.com/fusion-gateway/fusion-gateway/internal/hardware"
	"github.com/fusion-gateway/fusion-gateway/internal/harness"
	"github.com/fusion-gateway/fusion-gateway/internal/httpx"
	"github.com/fusion-gateway/fusion-gateway/internal/identity"
	pb "github.com/fusion-gateway/fusion-gateway/internal/identity/pb"
	"github.com/fusion-gateway/fusion-gateway/internal/insights"
	"github.com/fusion-gateway/fusion-gateway/internal/interrupt"
	"github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
	"github.com/fusion-gateway/fusion-gateway/internal/mcp"
	"github.com/fusion-gateway/fusion-gateway/internal/middleware"
	"github.com/fusion-gateway/fusion-gateway/internal/modelpolicy"
	"github.com/fusion-gateway/fusion-gateway/internal/observability"
	"github.com/fusion-gateway/fusion-gateway/internal/ops"
	"github.com/fusion-gateway/fusion-gateway/internal/persist"
	"github.com/fusion-gateway/fusion-gateway/internal/realtime"
	"github.com/fusion-gateway/fusion-gateway/internal/rollout"
	"github.com/fusion-gateway/fusion-gateway/internal/router"
	"github.com/fusion-gateway/fusion-gateway/internal/safego"
	"github.com/fusion-gateway/fusion-gateway/internal/shell"
	"github.com/fusion-gateway/fusion-gateway/internal/store"
	memorystore "github.com/fusion-gateway/fusion-gateway/internal/store/memory"
	redisstore "github.com/fusion-gateway/fusion-gateway/internal/store/redis"
	"github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
	"github.com/fusion-gateway/fusion-gateway/internal/traffic"
	"github.com/fusion-gateway/fusion-gateway/internal/trafficx"
	"github.com/fusion-gateway/fusion-gateway/internal/tryquota"

	"gopkg.in/natefinch/lumberjack.v2"
)

// oauth2StateEntry binds an issued OAuth2 state to the connector_key that
// initiated the flow (B13). The callback verifies stored.connectorKey matches
// the connector_key in the redirect — without this, a state issued for
// connector A could be replayed against connector B's callback (cross-connector
// state replay), exfiltrating a token into the wrong connector.
type oauth2StateEntry struct {
	connectorKey string
	issuedAt     time.Time
}

type Server struct {
	cfg         *config.ConfigSnapshot
	cfgPath     string
	hwCollector *hardware.Collector
	router      *router.Engine
	pool        *adapter.Pool
	tokEngine   *tokenizer.Engine
	httpServer  *http.Server
	// unixListener holds the inbound UDS listener when server.unix_socket is
	// enabled; nil otherwise. Closed + unlinked in Shutdown.
	unixListener  net.Listener
	startTime     time.Time
	realtimeProxy *realtime.Proxy
	rateLimiter   *middleware.RateLimiter
	// shellDaily (#586): the shell chat plane's per-user daily token ledger
	// (the shared rateLimiter only has RPM/TPM windows).
	shellDaily *shellDailyTokens
	// shellLoginThrottle (#587): failed-login lockout state for the public
	// shell session endpoint (per source IP + per username).
	shellLoginThrottle *shellLoginThrottle
	// shellCaptcha (#592): single-use SVG challenges gating the public shell
	// login endpoint. nil when shell disabled.
	shellCaptcha *shellCaptchaStore
	// #451: true when the union-web shell SPA is hosted at gateway root —
	// gates the anonymous /shell/* navigation redirect to /login?return=...
	spaRegistered bool
	// rolloutTap (#608): mirrors production chat traffic into a local JSONL
	// sink for fusion-trainer RL datasets. nil when the plane is disabled —
	// every touchpoint is nil-safe.
	rolloutTap *rollout.Tap
	// attemptJournal (#844): durable idempotent settlement journal for
	// per-attempt token usage. nil when accounting.attempt_journal.enabled
	// is false — every touchpoint is nil-safe and behavior is unchanged.
	attemptJournal *attemptjournal.Journal
	cache          *cache.Cache
	// R2: coalesces concurrent same-key non-stream chat fetches to prevent
	// cold-key cache stampede (N misses → N upstream calls). nil-safe: the
	// fetch path skips coalescing when this is nil (e.g. cache disabled).
	fetchCoalescer *coalescer
	costTracker    *cost.Tracker
	// trafficSessions (#752): per-session previous-prompt heads for the
	// prefix-overlap signal. Bounded in-package; always built (idle cost ≈ 0).
	trafficSessions *traffic.Store
	// correlation (#755): opt-in flywheel correlation store (metadata-only
	// rows keyed by correlation id). nil when the plane is disabled — every
	// touchpoint is nil-safe, and disabled means byte-identical behavior
	// (no response header, no write, no schema touch).
	correlation correlation.Store
	// billingLedger (#633): prepaid token balances per key. Built
	// unconditionally in New (idle cost ≈ 0) so billing can be enabled via
	// hot reload without a restart — same boot-state rule as the try-quota
	// meter (#619).
	billingLedger *billing.Ledger
	// #1037: per-provider last-known /v1/models catalog. A marginal cloud
	// backend that intermittently fails its live listing (1s cloud timeout,
	// connection refused) otherwise flaps its ids in and out of the merged
	// catalog on every request. On listing failure the last known catalog is
	// served (stale but stable); a provider with no prior success stays
	// skipped (#29). Built unconditionally — idle cost is one map.
	modelsCatalog *modelsCatalogStore
	// #301: runtime cloud-overflow state (cooldown window + daily cost
	// counter). Policy knobs live in routing.fallback.overflow config.
	overflow       overflowState
	piiMiddleware  *middleware.PIIMiddleware
	guardrailChain *middleware.GuardrailChain
	cloudStrategy  *router.CloudStrategy
	latencyTracker *router.LatencyTracker
	store          store.Store
	semanticCache  *cache.SemanticCache
	otelShutdown   func(context.Context) error
	// A1 fix: DI-constructed auth dependencies (no package-level globals)
	oidcAuth  *middleware.OIDCAuthenticator
	adminAuth *admin.AdminAuth
	// M1 fix: middleware chain constructed once, rebuilt on reload
	middlewareChainMu sync.RWMutex
	middlewareChain   func(http.Handler) http.Handler
	// cfgMu guards the s.cfg pointer swap on config reload. The single writer
	// is RebuildMiddlewareChain (OnReload). Background reaper goroutines
	// (reapExpiredTasks, reapExpiredStreamBuffers) read s.cfg concurrently on
	// lifecycle.Worker goroutines — without this mutex, the reload swap races
	// the reaper reads (race detector flagged server.go:937 vs
	// agent_tasks.go:91). Request-handler goroutines also read s.cfg but never
	// concurrently with a reload in the same test window; the mutex is
	// nonetheless correct for all readers. snapshot() is the RLock helper.
	cfgMu            sync.RWMutex
	clusterDiscovery interface {
		Status() []cluster.NodeStatus
		GetNode(id string) (*cluster.Node, bool)
	}
	// adapterIndexRefresher is wired by main.go so the inbound model-hub
	// webhook receiver can trigger an immediate AdapterIndex refresh on
	// adapter.* events (instead of waiting for the 60s poll). nil when no
	// fusion-mlx backend is configured — the receiver then acknowledges
	// adapter events but skips the refresh (nothing to refresh).
	adapterIndexRefresher adapterIndexRefresher
	connectorRegistry     *connector.Registry
	oauth2States          map[string]oauth2StateEntry
	mcpHandler            *mcp.Handler
	// #951: interrupt classifier — registry (session map + L3 arbiter) and
	// the L0/L1 classifier. Both nil unless interrupt.enabled=true.
	interruptRegistry   *interrupt.Registry
	interruptClassifier *interrupt.Classifier
	// #173: root mux saved by Start so the batch worker can loop batch
	// requests back through the full middleware chain. nil until Start.
	mux *http.ServeMux
	// #118: dedicated MCP HTTP listener for security-domain isolation from the
	// main :11432 mux. nil unless mcp.enabled && mcp.listen_enabled. Drained in
	// Shutdown BEFORE the main httpServer so MCP's forwardToNode outbound calls
	// finish before the main drain cuts their upstream (F7 ordering).
	mcpServer   *http.Server
	mcpListener net.Listener
	// mcpGate is the MCP-specific auth gate (mcp.token || auth.master_key),
	// independent of the main auth chain. Applied to BOTH the dedicated
	// listener (sole gate) and the shared-listener path (layered on top of
	// withMiddleware) so auth.enabled=false does not open MCP. nil when MCP
	// is disabled.
	mcpGate        func(http.Handler) http.Handler
	oauth2StatesMu sync.RWMutex
	// taskRegistry tracks in-flight inference tasks by id (X-Request-ID) so
	// the POST /v1/agent/tasks/{id}/cancel endpoint can propagate cancellation
	// to a running stream's ctx (#102 ADR-001 sub-task 4). Slot release stays
	// on the stream goroutine's defer — registry only holds the cancel func.
	taskRegistry *TaskRegistry
	// activeReqs tracks handlers currently inside withMiddleware so a drain
	// timeout can name the requests it cut instead of just logging the
	// deadline. nil-safe (tests build &Server{} literals).
	activeReqs *activeRequests
	// streamBuffers holds resumable SSE event windows keyed by stream_id
	// (issue #116) for the local MLX path only. Populated when
	// routing.stream.resume_enabled; the /v1/messages/{stream_id}/events
	// replay endpoint drains it honoring Last-Event-ID. nil when disabled.
	streamBuffers *StreamBufferStore
	// persistSink is the PostgreSQL request-persistence sink (plan §4.2),
	// wired by main.go when persistence.enabled. nil-safe: withMiddleware
	// skips capture + enqueue entirely when nil — the default (persistence
	// off) request path is byte-identical to before.
	persistSink persist.Sink
	// opsEmitter (#689, flywheel Loop A): fire-and-forget ops event emission
	// into fusion_ops.ops_events, wired by main.go when ops.enabled. nil-safe:
	// withMiddleware skips emission entirely when nil — the default request
	// path is byte-identical to before.
	opsEmitter ops.Sink
	// taskLedger (#822): bounded in-memory per-task budget accumulator.
	// Exists even when routing.task_budget is disabled (zero cost until
	// first Add) so hot-reload can enable the feature without a restart.
	// nil-safe: gates and the record sink skip when nil.
	taskLedger *TaskBudgetLedger
	// budgetJournal (#950): durable reservation ledger for fail-closed task
	// budget enforcement. Non-nil only when routing.task_budget.durable is
	// set at startup (journal lifecycle matches accounting.attempt_journal).
	budgetJournal *budgetjournal.Journal
	harness       *harness.Manager
	// feedbackStore is the fusion_ops.feedback ingest (fusion-site#215),
	// wired by main.go when the ops DSN is present; nil keeps the endpoint
	// answering 503.
	feedbackStore *FeedbackStore
	// adminHandler is the admin API handler, retained so main.go can wire the
	// insights (PG read) service into it after New (P3).
	adminHandler *admin.Handler
	// insightsSvc is the PG read layer (P3). The admin handler is constructed
	// in Start (not New), so a service wired before Start would be lost —
	// Start re-applies this field onto the fresh handler.
	insightsSvc *insights.Service
	// trafficSession is the API traffic record/replay layer (keploy-inspired,
	// fusion-autotest#117 Phase 2 / KEPLOY_ADOPTION_PLAN). Wired lazily in
	// withMiddleware from FUSION_GW_TRAFFIC_DIR / FUSION_GW_TRAFFIC_MODE;
	// nil-safe — unset env means the traffic layer is fully off and the
	// default request path is byte-identical to before. Replay mode is
	// test-only: it short-circuits upstream calls and must never run on a
	// production gateway.
	trafficSession *trafficx.Session
	trafficOnce    sync.Once
	// eventRecorder is the fg_gateway_events audit sink (P3b-2) for anomaly
	// ack/mute trails; same Start-time re-apply contract as insightsSvc.
	eventRecorder insights.EventRecorder
	// R1: lifecycle.Workers wrapping the 3 server-owned reaper goroutines so
	// Shutdown can Stop (cancel + join) each instead of leaking. The cache/
	// semantic/ratelimit evictors are owned by their respective constructors and
	// stopped via their own Close() below.
	reapTasksWorker         *lifecycle.Worker
	reapStreamBuffersWorker *lifecycle.Worker
	evictOAuth2Worker       *lifecycle.Worker
	// R6: server-wide shutdown signal. liveCtx in handleStreamChatResumable is
	// a child of shutdownCtx so a graceful Shutdown cancels every in-flight
	// resumable pump (unblocking its upstream body.Read, releasing the local
	// slot) instead of letting it keep hitting a torn-down fusion-mlx until the
	// 5-min idle watchdog or a read error fires. shutdownCancel is called in
	// Shutdown BEFORE the main httpServer drain so the pumps stop issuing new
	// upstream reads while in-flight responses still flush.
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	// B19 (audit): cancellable fallback root for liveCtx when shutdownCtx was
	// never wired (Server built as a struct literal instead of New). The old
	// plain context.Background() fallback made Shutdown unable to cancel those
	// pumps. Created once via liveFallbackOnce; canceled in Shutdown.
	liveFallbackOnce   sync.Once
	liveFallbackCtx    context.Context
	liveFallbackCancel context.CancelFunc
	// #344: persistence enabled via hot-reload but no sink (built once at
	// startup) — warn once per process, not per request.
	persistNoSinkWarned sync.Once
	// R4 (audit): build-time version/commit, stamped by main.go via SetVersion
	// and surfaced on /v1/status. Defaults until SetVersion is called.
	version string
	commit  string
	// R10 (audit): global concurrent-stream semaphore (buffered struct channel).
	// Sized by routing.stream.max_concurrent_streams in server.New; nil when the
	// cap is 0 (disabled, back-compat). acquireStreamSlot acquires/releases.
	streamSem chan struct{}
	// #130: cross-node browser-session scheduling HTTP handler. nil when
	// browser.enabled is false (no routes registered, no subsystem wired). The
	// registry/scheduler/proxy lifecycle is owned by main.go (registry.Start via
	// a tracked lifecycle.Worker, registry.Stop on shutdown); the server only
	// holds the handler to register its routes on the main mux. Routes are
	// registered in New only when this is non-nil — a hot-disable makes the
	// handlers return 503 (matches the mcp toggle behavior); a full unregister
	// needs a restart.
	browserHandler *browser.Handler
	// managedSettingsSigner (#151) holds the Ed25519 key pair for signing
	// managed-settings payloads served at /gateway/v1/managed-settings. nil
	// when managed_settings is disabled — the routes are not registered in
	// that case. Rebuilt on hot-reload via the ConfigSnapshot read in New (a
	// key rotation takes effect on the next server.New, not mid-flight; the
	// endpoint reads s.cfg.Config.ManagedSettings.Payload live per request so
	// payload edits apply without a rebuild).
	managedSettingsSigner *managedSettingsSigner
	// #157: fusion-identity gRPC control-plane client. nil when
	// identity.enabled is false — IdentityAuth middleware is a no-op
	// pass-through in that case (the local APIKeyAuthWithStore path handles
	// auth). Constructed in New from cfg.Config.Identity; rebuilt on
	// hot-reload via RebuildMiddlewareChain (a new identityClient dials the
	// new endpoint). Closed in Shutdown to tear down the gRPC channel.
	identityClient *identity.Client

	// #215: union-web shell subsystem. All nil when shell.enabled=false (no
	// routes, no poll worker — inert). Sessions sign /api/v1/shell/* tokens;
	// registry holds dynamic + static-fallback manifests; proxy forwards
	// /shell/<id>/ with the standardized error envelope; pollWorker is the
	// lifecycle-managed health poller (Stop on Shutdown).
	shellSessions *shell.Manager
	// shellSessionSecret (#679): the raw secret backing shellSessions, kept
	// so the module proxy can sign upstream identity headers. Never logged.
	shellSessionSecret []byte
	// identityVault (#715): per-shell-session identity refresh tokens backing
	// the session-authed /api/messaging bridge. Nil when shell disabled or
	// shell.identity_bridge.enabled=false (SSO logins discard refresh tokens).
	identityVault *identityVault
	// linkCredentialFile (#717): preloaded device credential from
	// shell.link.credential_file (Credential config wins when both set).
	// Resolved once at setup; consulted live via linkCredentialLive so a
	// reload can flip the plane without a restart.
	linkCredentialFile string
	// claimedPrefixes (#715): mount paths the shell subsystem registered so
	// a colliding config-only service_routes prefix is skipped instead of
	// panicking ServeMux on duplicate registration.
	claimedPrefixes map[string]bool
	shellRegistry   *shell.Registry
	shellProxy      *shell.Proxy
	// #199: identity RS256 verifier for the module-proxy bearer plane.
	// nil when shell.identity_token is not configured — plane inactive.
	identityTokens *identityTokenVerifier
	shellUsers     *shell.UserStore
	shellPoller    *lifecycle.Worker
	// #514: identity-keyed daily token quota meter (cloud-try Phase 1).
	// nil when try_quota.enabled=false — the gate middleware is then a
	// pass-through and finalize accounting is a no-op.
	tryQuotaMeter *tryquota.Store
	// #595: exchange-plane signer (RS256, persisted keypair). nil when
	// auth.token_exchange.enabled=false — no exchange route, no JWKS route,
	// and the middleware accepts no minted tokens.
	tokenSigner *exchange.Signer
	// #506: auth-portal janitor (expired codes + stale rate windows); a
	// lifecycle worker so Shutdown cancels + joins it (bare-goroutine gate).
	authPortalWorker *lifecycle.Worker
	// #275: E6 admin surfaces — encrypted adapter vault, connector document
	// store, policy overrides, hash-chain audit, roles + menu matrix. All nil
	// when shell.enabled=false.
	shellVault      *shell.AdapterVault
	shellConnectors *shell.ConnectorStore
	shellOverrides  *shell.ConfigOverrides
	shellAudit      *shell.AuditLog
	shellRoles      *shell.RoleStore
	shellMenus      *shell.MenuPermissions
	// #486 model-policy plane: tenant-scoped policy store + hash-chained
	// audit log (data_dir/model_policy*.json). Nil (degraded) → handlers 503.
	modelPolicies    *modelpolicy.Store
	modelPolicyAudit *shell.AuditLog
	// #488 catalog merge view: cached supervisor status fetch.
	catalogSup supervisorSnapshot
	// shellBootstrap is the first-run admin account (PRD §4.1.5) when no
	// shell.session.users are configured; hash lives only in memory.
	shellBootstrap *shellUserRecord
	// #438: per-provider most-recent route error surfaced in /health as
	// last_route_error, so a wedged backend (process alive, healthcheck
	// green, requests failing) is diagnosable from /health alone. Keyed by
	// provider name — same keys as the /health backends map. Lazily created;
	// nil-safe on zero-value Servers (tests build &Server{} literals).
	routeErrMu sync.Mutex
	routeErrs  map[string]routeErrEntry
	// #449: set from the signal handler the moment shutdown begins; /healthz
	// and /readyz answer 503 while true (see drain.go). atomic — probers hit
	// it concurrently with the shutdown path.
	draining atomic.Bool
}

// SetVersion stamps the build-time version + commit onto the server so /v1/status
// reports the running binary. Called from main.go right after server.New.
func (s *Server) SetVersion(version, commit string) {
	s.version = version
	s.commit = commit
	slog.Info("gateway build version", "version", version, "commit", commit)
}

// setupLogging configures the global slog default from the server.log_level
// config knob (R5 audit fix) and, when observability.log_file is set, mirrors
// structured logs to a rotating file via lumberjack (S3). Before S3 the file
// rotation knobs were dead config and logs grew unbounded on stderr. Call once
// at startup; unknown levels fall back to Info with a warning so a typo never
// silently disables logging. An empty logFile keeps the stderr-only behavior.
//
// When filelog.Setup already installed its fanout (file_log.enabled=true),
// this MUST extend it via filelog.AddSink instead of SetDefault: a plain
// SetDefault here replaces the fanout and the daily JSON file goes silent
// right after boot — request and shutdown lines never reach it (#649 made
// graceful SIGTERM shutdowns look like silent process deaths).
func setupLogging(logLevel, logFile string, maxSize, maxBackups int) {
	level, known := parseLevel(logLevel)
	if !known {
		// Warn via a fresh Info-level handler BEFORE SetDefault so the message
		// is always visible even when the (unknown) level would have hidden it.
		slog.Warn("unknown log_level, falling back to info", "configured", logLevel)
	}
	var w io.Writer = os.Stderr
	if strings.TrimSpace(logFile) != "" {
		lw := &lumberjack.Logger{
			Filename:   logFile,
			MaxSize:    maxSize,
			MaxBackups: maxBackups,
			Compress:   true,
		}
		w = io.MultiWriter(os.Stderr, lw)
		slog.Info("file logging enabled",
			"file", logFile,
			"max_size_mb", maxSize,
			"max_backups", maxBackups)
	}
	if filelog.AddSink(w, logLevel) {
		return
	}
	handler := slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(handler))
}

// parseLevel maps a config log_level string to an slog.Level. Returns known=false
// for anything outside the accepted set so the caller can warn; empty defaults
// to Info silently (the common no-config path).
func parseLevel(logLevel string) (slog.Level, bool) {
	switch strings.ToLower(strings.TrimSpace(logLevel)) {
	case "debug":
		return slog.LevelDebug, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	case "", "info":
		return slog.LevelInfo, true
	default:
		return slog.LevelInfo, false
	}
}

func (s *Server) SetClusterDiscovery(d interface {
	Status() []cluster.NodeStatus
	GetNode(id string) (*cluster.Node, bool)
}) {
	s.clusterDiscovery = d
}

// SetAdapterIndexRefresher wires the LoRA AdapterIndex refresh callback used by
// the inbound model-hub webhook receiver (POST /webhooks/model-hub). main.go
// passes a shim around *adapter.AdapterIndex; nil when no fusion-mlx backend
// is configured (the receiver then skips refresh on adapter.* events).
func (s *Server) SetAdapterIndexRefresher(r adapterIndexRefresher) {
	s.adapterIndexRefresher = r
	if r == nil {
		slog.Info("adapter index refresher not wired (nil), webhook adapter.* events will skip refresh")
	} else {
		slog.Info("adapter index refresher wired to webhook receiver")
	}
}

func (s *Server) GetStore() store.Store {
	return s.store
}

// chargeQuota deducts a billed cost from BOTH the per-key quota (cumulative +
// daily in the memory store's per-key path) and the per-tenant/team quota
// (cumulative + daily via AddTeamCost). #159: prior to this the gateway metered
// cost for the /v1/cost dashboard but never decremented any budget counter on
// the request path — BudgetBlock checked at request start, so a key could spend
// past its cap within a single check window, and team quotas were enforced
// nowhere on the hot path. Both deductions are best-effort: a store error is
// logged, never surfaced, because the inference response is already delivered
// to the client (the deduction runs at stream/completion end). keyName/teamID
// empty → skip that leg (anonymous/master key has no budget; unbound key has
// no team).
func (s *Server) chargeQuota(keyName, teamID string, costUSD float64) {
	if costUSD <= 0 || s.store == nil {
		return
	}
	if keyName != "" && keyName != "anonymous" && keyName != "master" {
		if err := s.store.DeductQuota(keyName, costUSD); err != nil {
			slog.Debug("per-key quota deduct failed (best-effort)",
				"key", keyName, "cost", costUSD, "error", err)
		}
	}
	if teamID != "" {
		if err := s.store.AddTeamCost(teamID, costUSD); err != nil {
			slog.Debug("per-tenant quota deduct failed (best-effort)",
				"team", teamID, "cost", costUSD, "error", err)
		}
	}
}

// recordAndCharge is the #159 request-path cost sink: it records the usage into
// the cost tracker (for /v1/cost + analytics) AND deducts the billed cost from
// the per-key + per-tenant quota counters. Replaces the prior
// costTracker.Record-only call sites so a request actually decrements the
// budget it consumed. ctx carries the Principal (key name + bound team).
func (s *Server) recordLLMAndCharge(ctx context.Context, backend, model string, promptTokens, completionTokens int) {
    s.recordLLMOutcome(ctx, backend, model, promptTokens, completionTokens, false, "")
}

func (s *Server) recordLLMOutcome(ctx context.Context, backend, model string, promptTokens, completionTokens int, abort bool, errorClass string) {
    if s.recordAndCharge(ctx, backend, model, promptTokens, completionTokens) {
        s.publishHarnessSettlement(ctx, backend, model, promptTokens, completionTokens, abort, errorClass)
    } else {
        s.releaseHarnessReservation(ctx)
    }
}

func (s *Server) recordAndCharge(ctx context.Context, backend, model string, promptTokens, completionTokens int) bool {
    if s.costTracker == nil {
        return true
    }
    keyName, teamID, isMaster := harnessIdentity(ctx)
    trustedKeys := []string(nil)
    if snap := config.SnapshotFromContext(ctx); snap != nil {
        trustedKeys = snap.Config.Correlation.TrustedTaskKeys
        s.costTracker.SyncConfigMarkup(snap.Config.CostMarkup.Enabled, snap.Config.CostMarkup.GlobalMarkup)
        s.costTracker.SyncConfigBilling(snap.Config.Billing.Enabled, snap.Config.Billing.ListPricePer1KTokensUSD)
    }
    if p := middleware.PrincipalFromContext(ctx); p == nil || p.Team == nil {
        // Harness falls back to the key name, but quota deductions require an actual team.
        teamID = ""
    }
    tc := taskContextForSink(ctx, keyName, isMaster, trustedKeys)
    task := tc.toCostTask()
    cachedTokens := 0
    entry := middleware.GetRequestLog(ctx)
    if tc.IdempotencyKey != "" && attemptJournalIncomplete(ctx) {
        // A partial delivery is not a settled logical call. Keep the durable
        // reservation for reconciliation without blocking a completed retry.
        if entry != nil {
            entry.SettlementSkipped = true
        }
        slog.Warn("task settlement deferred", "outcome", "incomplete_attempt")
        return false
    }
    if entry != nil {
        cachedTokens = entry.CachedTokens
    }
    if s.costTracker.AdmitTaskSettlement(keyName, backend, model, promptTokens, completionTokens, cachedTokens, task, tc.IdempotencyKey) != cost.SettlementAccepted {
        if entry != nil {
            entry.SettlementSkipped = true
        }
        s.releaseTaskBudgetReservation(ctx, tc)
        return false
    }
	// #844: fsync the exact usage to the durable journal BEFORE publication
	// so a crash between the two is recoverable without loss or
	// double-counting. An incomplete attempt (upstream closed without a
	// terminal chunk) already has a zero-billable partial on disk — never
	// settle over it.
	journalKey := ""
	if s.attemptJournal != nil && !attemptJournalIncomplete(ctx) {
		if entry := middleware.GetRequestLog(ctx); entry != nil && entry.ID != "" {
			journalKey = attemptjournal.Key(entry.ID, backend)
			if err := s.attemptJournal.CommitSettled(attemptjournal.Record{
				ClientRequestID:   entry.ID,
				UpstreamAttemptID: backend,
				State:             attemptjournal.StatePending,
				Backend:           backend,
				Model:             model,
				Usage: attemptjournal.Usage{
					PromptTokens:     int64(promptTokens),
					CompletionTokens: int64(completionTokens),
				},
			}); err != nil {
				slog.Warn("attempt journal: settlement commit failed; publishing without durable record", "error", err, "backend", backend, "model", model)
				journalKey = ""
			}
		}
	}
    billed := s.costTracker.RecordWithTask(keyName, backend, model, promptTokens, completionTokens, trafficFeaturesFromLog(ctx), task, "")
	// #844: the publication succeeded — mark the durable record published so
	// a restart never replays it (idempotency: no double-count).
	if journalKey != "" {
		if err := s.attemptJournal.MarkPublished(journalKey); err != nil {
			slog.Warn("attempt journal: publish marker failed; record stays pending for restart replay", "error", err, "backend", backend, "model", model)
		}
	}
	s.chargeQuota(keyName, teamID, billed)
	// #822: accumulate the accounted call into the per-task budget ledger
	// (trusted work-item attribution only; no-op when the feature is off or
	// the call was unattributed).
	s.taskBudgetRecord(ctx, tc, promptTokens, completionTokens, billed)
	// Shell-plane daily ledger (#779 Phase 1): admission charged the
	// estimated input tokens (enforceShellRateLimit); completion tokens are
	// charged here once the response finished, so the web_shell daily cap
	// meters input+output, not input only.
	if claims := shellClaimsFrom(ctx); claims.Sub != "" {
		tenant := claims.TenantID
		if tenant == "" {
			tenant = "local"
		}
		s.dailyTokens().record(claims.Sub+"@"+tenant, completionTokens)
	}
	// gateway#779: a paid PAT call (past the daily free budget) charges real
	// usage to the tenant wallet via fusion-commerce. Best-effort — the
	// response is already delivered; a commerce outage logs, never fails the
	// response path.
	if entry := middleware.GetRequestLog(ctx); entry != nil && entry.TryQuotaPaid {
		if p := middleware.PrincipalFromContext(ctx); p != nil && p.PAT != nil {
			s.consumeWallet(p.PAT, entry)
		}
	}
    return true
}

// consumeWallet charges one finished paid call's real token usage to the
// tenant wallet (fusion-commerce POST /api/wallet/consume — the same
// contract the identity billing hook #60 uses). Best-effort: any failure is
// logged, never surfaced; a failed charge is visible in the WARN log and the
// user's wallet simply under-deducts (operator-side reconciliation, no user
// harm).
func (s *Server) consumeWallet(ident *middleware.PATIdentity, entry *store.RequestLog) {
	tokens := entry.TotalTokens
	if tokens <= 0 {
		return
	}
	url := strings.TrimRight(s.cfg.Config.TokenEconomy.CommerceURL, "/")
	if url == "" {
		slog.Warn("token economy: paid call but token_economy.commerce_url not configured, wallet not charged",
			"sub", ident.Sub, "tokens", tokens)
		return
	}
	tenant := ident.TenantID
	if tenant == "" {
		tenant = "local"
	}
	payload, err := json.Marshal(map[string]interface{}{
		"amount": tokens,
		"ref_id": entry.ID,
		"module": "gateway",
	})
	if err != nil {
		return
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: httpx.TransportForBackend(config.BackendConfig{Type: "openai-compatible", BaseURL: url})}
	req, err := http.NewRequest(http.MethodPost, url+"/api/wallet/consume", bytes.NewReader(payload))
	if err != nil {
		slog.Warn("token economy: wallet consume request build failed", "error", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Fusion-Tenant", tenant)
	// Commerce /api/wallet/consume sits behind internalAuth (mTLS mode
	// "token", the default) — present the configured internal token or the
	// charge is rejected 401 and logged as skipped.
	if token := strings.TrimSpace(s.cfg.Config.TokenEconomy.CommerceToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// #779 phase 4: commerce wallets are keyed (tenant_id, user_sub) — without
	// this header the charge lands on the shared tenant pool instead of the
	// individual user's wallet.
	req.Header.Set("X-Fusion-User", ident.Sub)
	safego.Go("token_economy_wallet_consume", func() {
		resp, err := client.Do(req)
		if err != nil {
			slog.Warn("token economy: wallet consume unreachable (charge skipped)", "sub", ident.Sub, "tokens", tokens, "error", err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			slog.Warn("token economy: wallet consume rejected", "sub", ident.Sub, "tokens", tokens, "status", resp.StatusCode)
			return
		}
		slog.Info("token economy: wallet charged", "sub", ident.Sub, "tenant", tenant, "tokens", tokens)
	})
}

// trafficFeaturesFromLog (#752) projects the request-log traffic features
// (computed at request start, stamped by the chat planes) into the cost
// record. Nil when the entry or its features are absent — embedding/rerank
// and legacy paths record plain usage.
func trafficFeaturesFromLog(ctx context.Context) *cost.TrafficFeatures {
	entry := middleware.GetRequestLog(ctx)
	if entry == nil || entry.PromptSHA256 == "" {
		return nil
	}
	return &cost.TrafficFeatures{
		PromptSHA256:  entry.PromptSHA256,
		LengthBucket:  entry.PromptLenBucket,
		MaxTokens:     entry.MaxTokens,
		Temperature:   entry.Temperature,
		Stream:        entry.IsStream,
		ToolsCount:    entry.ToolsCount,
		SessionID:     entry.SessionID,
		PrefixOverlap: entry.PrefixOverlap,
	}
}

// stampTrafficFeatures (#752) computes the traffic-shape features once per
// generation request and stamps them on the request-log entry. sessionId
// anchors on the X-Fusion-Session-Id header, falling back to the chat/space
// ids the request-log middleware already stamped.
func (s *Server) stampTrafficFeatures(ctx context.Context, r *http.Request, promptText string, maxTokens int, temperature float64, stream bool, toolsCount int) {
	entry := middleware.GetRequestLog(ctx)
	if entry == nil || s.trafficSessions == nil {
		return
	}
	sessionID := traffic.NormalizeSessionID(
		r.Header.Get("X-Fusion-Session-Id"), entry.ChatID, entry.SpaceID)
	f := s.trafficSessions.Compute(promptText, traffic.RequestParams{
		MaxTokens: maxTokens, Temperature: temperature,
		Stream: stream, ToolsCount: toolsCount,
	}, sessionID)
	entry.PromptSHA256 = f.PromptSHA256
	entry.PromptLenBucket = f.LengthBucket
	entry.MaxTokens = f.MaxTokens
	entry.Temperature = f.Temperature
	entry.ToolsCount = f.ToolsCount
	entry.SessionID = f.SessionID
	entry.PrefixOverlap = f.PrefixOverlap
}

func (s *Server) Cache() *cache.Cache {
	return s.cache
}

// billingGate is the #633 hot-path admission check for prepaid keys: a key
// with a ledger entry whose balance is exhausted gets 429 BILLING_EXHAUSTED.
// Keys without an entry are not balance-enforced (postpaid plane). In-memory
// map read — no per-request identity round-trip (issue constraint). Inserted
// after BudgetBlock in the chain so fully-authenticated requests pay the
// check exactly once.
func (s *Server) billingGate() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.billingLedger != nil && s.cfg.Config.Billing.Enabled {
				// GW-009: degraded ledger means prepaid state is unknown —
				// fail_closed opts into rejecting rather than silently
				// converting prepaid keys into unbilled postpaid capacity.
				if s.billingLedger.Degraded() && s.cfg.Config.Billing.FailClosed {
					slog.Error("billing ledger degraded, fail_closed rejecting request",
						"path", r.URL.Path)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":{"message":"billing state unavailable — prepaid ledger unrecovered, fail_closed active","type":"billing_error","code":"BILLING_UNAVAILABLE"}}`))
					return
				}
				keyCfg := middleware.GetAuthKeyConfig(r.Context())
				if keyCfg != nil && keyCfg.Name != "" && s.billingLedger.HasBalance(keyCfg.Name) {
					if s.billingLedger.Balance(keyCfg.Name) <= 0 {
						slog.Warn("billing balance exhausted, rejecting request (#633)",
							"key", keyCfg.Name, "path", r.URL.Path)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(`{"error":{"message":"prepaid token balance exhausted — top up to continue","type":"billing_error","code":"BILLING_EXHAUSTED"}}`))
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// deductBilling records the request's REAL token count against the prepaid
// balance at request end (outer wrapper; entry is the only channel that
// carries final token counts + key name out of the middleware chain).
func (s *Server) deductBilling(entry *store.RequestLog) {
	if s.billingLedger == nil || entry == nil || entry.APIKeyName == "" {
		return
	}
	tokens := float64(entry.InputTokens + entry.OutputTokens)
	if tokens <= 0 {
		return
	}
	if s.billingLedger.HasBalance(entry.APIKeyName) {
		s.billingLedger.Deduct(entry.APIKeyName, tokens)
	}
}

func (s *Server) SemanticCache() *cache.SemanticCache {
	return s.semanticCache
}

func (s *Server) checkBackendAccess(w http.ResponseWriter, r *http.Request, backend string) bool {
	if !middleware.CheckBackendAccess(r, backend) {
		slog.Warn("backend access denied", "backend", backend)
		http.Error(w, `{"error":{"message":"Backend not allowed for this API key","type":"auth_error"}}`, http.StatusForbidden)
		return false
	}
	return true
}

// writeRouteRejection emits the HTTP response for a Rejected route decision
// (issue #429). Default status 403 (laya guard / qualified-model lock); a
// decision carrying RejectStatus (429 overloaded: local-exclusive model with
// the local breaker open, issue #708) uses it so clients see an honest,
// retryable error instead of a permission failure. A decision carrying
// RejectRetryAfter emits the Retry-After header so callers with retry logic
// back off for the stated window instead of hammering the half-open gate.
func writeRouteRejection(w http.ResponseWriter, decision *router.RouteDecision) {
	body := decision.RejectDetail
	if body == "" {
		body = `{"dimension":"unknown","score":0,"threshold":0}`
	}
	status := http.StatusForbidden
	if decision.RejectStatus > 0 {
		status = decision.RejectStatus
	}
	if decision.RejectRetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(decision.RejectRetryAfter))
	}
	http.Error(w, body, status)
}

// recordOutcome routes a success/failure record to the right breaker (RR5).
// For cluster requests with a specific node ID, it records on the per-node
// breaker so one bad node trips itself without poisoning the N-1 healthy
// nodes through the shared cluster breaker. For local/cloud (no node ID) it
// falls back to the legacy per-backend breaker.
func (s *Server) recordOutcome(backend router.Backend, nodeID string, success bool) {
	if backend == router.ClusterBackend && nodeID != "" {
		if success {
			s.router.RecordNodeSuccess(nodeID)
		} else {
			s.router.RecordNodeFailure(nodeID)
		}
		return
	}
	if success {
		s.router.RecordSuccess(string(backend))
	} else {
		s.router.RecordFailure(string(backend))
	}
}

// streamDeadline (R9 audit) wraps ctx with a per-request duration ceiling from
// routing.stream.max_request_duration. The stream HTTP client uses Timeout:0
// (R3), so Client.Timeout no longer bounds the body read; without a server-side
// deadline a cloud backend configured Timeout:0 could stall a handler goroutine
// + client connection indefinitely. Returns the parent ctx unchanged (no
// cancel) when the configured duration is 0 — preserves back-compat and leaves
// short ops (embeddings, rerank, models) unbounded by the stream ceiling. The
// caller MUST defer the returned cancel so the deadline ctx releases when the
// handler returns, even on panic.
func (s *Server) streamDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	d := s.snapshot().Config.Routing.Stream.MaxRequestDuration
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// acquireStreamSlot (R10 audit) acquires a slot from the global concurrent-
// stream semaphore, sized by routing.stream.max_concurrent_streams. Returns
// true on success. On a full pool, returns false so the caller answers 429
// (the local path is already hard-capped by max_concurrent slots; this caps
// cloud fan-out so a burst cannot exhaust FDs/goroutines). A nil/empty channel
// disables the cap (back-compat). The returned release func MUST be deferred.
// Implemented with a buffered struct channel — a counting semaphore without
// pulling in golang.org/x/sync (keeps the single-binary offline-first build
// lean per the project's no-new-dep preference).
func (s *Server) acquireStreamSlot() (bool, func()) {
	if s.streamSem == nil {
		return true, func() {}
	}
	select {
	case s.streamSem <- struct{}{}:
		return true, func() {
			<-s.streamSem
		}
	default:
		return false, func() {}
	}
}

func newConnectorRegistry(cfg *config.ConfigSnapshot) *connector.Registry {
	r := connector.NewRegistry()
	connector.RegisterBuiltins(r)

	// Set up encryption cipher if master key configured
	var cipher *crypto.AESCipher
	if cfg.Config.Encryption != nil && cfg.Config.Encryption.MasterKey != "" {
		var err error
		cipher, err = crypto.NewAESCipher(cfg.Config.Encryption.MasterKey)
		if err != nil {
			slog.Error("encryption init failed, tokens will not be encrypted", "error", err)
		} else {
			slog.Info("AES-256-GCM encryption enabled")
		}
	}

	// Set up OAuth2 cipher
	if cipher != nil {
		r.OAuth2().SetCipher(cipher)
		r.SetCipher(cipher)
	}

	// #434: register per-connector OAuth2 client apps from config. Before
	// this the OAuth2 provider had no config source at all — authorize
	// always failed with "no oauth2 config" even for builtin connectors.
	if cfg.Config.Connector != nil {
		for key, oc := range cfg.Config.Connector.OAuth2 {
			if oc == nil || oc.ClientID == "" {
				slog.Warn("connector oauth2 entry missing client_id, skipping", "connector", key)
				continue
			}
			authURL, tokenURL := connector.DefaultOAuth2Endpoints(key)
			if oc.AuthURL != "" {
				authURL = oc.AuthURL
			}
			if oc.TokenURL != "" {
				tokenURL = oc.TokenURL
			}
			if authURL == "" || tokenURL == "" {
				slog.Warn("connector oauth2 entry missing auth_url/token_url and no builtin default, skipping", "connector", key)
				continue
			}
			scopes := oc.Scopes
			if len(scopes) == 0 {
				scopes = connector.DefaultOAuth2Scopes(key)
			}
			r.OAuth2().RegisterConnector(key, &connector.OAuth2Config{
				ClientID:     oc.ClientID,
				ClientSecret: oc.ClientSecret,
				AuthURL:      authURL,
				TokenURL:     tokenURL,
				Scopes:       scopes,
				RedirectURL:  oc.RedirectURL,
			})
		}
	}

	// Set up persistence
	persistPath := "data/connections.json"
	if cfg.Config.Connector != nil && cfg.Config.Connector.PersistencePath != "" {
		persistPath = cfg.Config.Connector.PersistencePath
	}
	p := connector.NewPersistence(persistPath, cipher)
	r.SetPersistence(p)

	// Load existing connections
	if err := r.LoadFromPersistence(); err != nil {
		slog.Warn("failed to load persisted connections, starting fresh", "error", err)
	}

	return r
}

func New(
	cfg *config.ConfigSnapshot,
	hwCollector *hardware.Collector,
	routerEngine *router.Engine,
	pool *adapter.Pool,
	tokEngine *tokenizer.Engine,
	cfgPath string,
	browserHandler *browser.Handler,
) *Server {
	// R5 (audit): wire config log_level to the global slog default. Without
	// this, the server log_level knob was dead config — slog defaulted to
	// Info regardless. Static at startup; a hot-reload of log_level needs a
	// re-SetDefault (documented in runbook, out of scope here).
	// S3: mirror structured logs to observability.log_file (rotating via
	// lumberjack) so logs are no longer an unbounded stderr stream.
	setupLogging(
		cfg.Config.Server.LogLevel,
		cfg.Config.Observability.LogFile,
		cfg.Config.Observability.LogRotationMaxSize,
		cfg.Config.Observability.LogRotationMaxBackups,
	)

	var rp *realtime.Proxy
	if cfg.Config.Realtime.Enabled {
		rp = realtime.NewProxy(
			cfg.Config.Routing.Negotiation.RouteHeader,
			cfg.Config.Routing.Negotiation.RouteHeaderValue,
			cfg.Config.Realtime.MaxMessageMB,
		)
		slog.Info("realtime proxy enabled", "backend_url", cfg.Config.Realtime.BackendURL)
	}
	lt := router.NewLatencyTracker(1000)
	cs := router.NewCloudStrategy(cfg.Config.CloudRouting, lt)
	// G1: cloud provider outcomes (from the cloudTrackingProvider decorator)
	// feed the strategy's per-deployment cooldown. Requests routed before
	// this line simply record nothing — nil-safe on the adapter side.
	adapter.SetCloudOutcomeRecorder(cs)

	// #514: identity-keyed daily token quota meter (cloud-try Phase 1).
	// Built UNCONDITIONALLY (#619 live-verify): the gate's enabled flag is
	// read hot-reload, but a boot-time-only store meant enabling try_quota
	// via /admin/config/reload left a nil meter and panicked every gated
	// request (#617-class boot-time-state trap). With empty state_path the
	// store is memory-only and idle while disabled — cheap. The gate and
	// finalize accounting stay nil-safe regardless.
	quotaMeter := tryquota.NewStore(cfg.Config.TryQuota.StatePath)
	// G3: honor the configured reset window from the first request.
	quotaMeter.SetWindow(cfg.Config.TryQuota.ResetWindow)
	if cfg.Config.TryQuota.Enabled {
		slog.Info("try-quota meter enabled", "daily_token_budget", cfg.Config.TryQuota.DailyTokenBudget, "state_path", cfg.Config.TryQuota.StatePath, "reset_window", cfg.Config.TryQuota.ResetWindow)
	}

	logMaxLen := 10000
	if cfg.Config.Admin != nil && cfg.Config.Admin.LogMaxLen > 0 {
		logMaxLen = cfg.Config.Admin.LogMaxLen
	}

	// A3 fix: store factory — select memory or redis backend from config
	var s store.Store
	storeBackend := cfg.Config.Store.Backend
	if storeBackend == "" {
		storeBackend = "memory"
	}
	switch storeBackend {
	case "redis":
		addr := cfg.Config.Store.Redis.Addr
		if addr == "" {
			slog.Error("store.redis.addr is required for redis backend, falling back to memory")
			s = memorystore.NewMemoryStoreWithConfig(logMaxLen, cfg.Config.Batch)
		} else {
			rs, err := redisstore.NewRedisStore(addr, cfg.Config.Store.Redis.Password, cfg.Config.Store.Redis.DB)
			if err != nil {
				slog.Error("redis store init failed, falling back to memory", "error", err)
				s = memorystore.NewMemoryStoreWithConfig(logMaxLen, cfg.Config.Batch)
			} else {
				s = rs
				slog.Info("using redis store", "addr", addr)
			}
		}
	default:
		s = memorystore.NewMemoryStoreWithConfig(logMaxLen, cfg.Config.Batch)
		slog.Info("using memory store")
	}

	if cfg.Config.Store.DataDir != "" {
		if ms, ok := s.(*memorystore.MemoryStore); ok {
			if err := ms.EnablePersistence(cfg.Config.Store.DataDir); err != nil {
				slog.Error("store persistence init failed, continuing non-persistent", "error", err)
			}
		}
	}

	otelShutdown, err := observability.InitTracing(context.Background(), observability.OTelConfig{
		Enabled:     cfg.Config.Observability.OtelEnabled,
		Endpoint:    cfg.Config.Observability.OtelEndpoint,
		Protocol:    cfg.Config.Observability.OtelProtocol,
		ServiceName: cfg.Config.Observability.OtelServiceName,
	})
	if err != nil {
		slog.Warn("otel tracing init failed, continuing without tracing", "error", err)
	}

	// A1 fix: construct OIDCAuthenticator via DI instead of global InitOIDC
	oidcAuth, err := middleware.NewOIDCAuthenticator(middleware.OIDCConfig{
		Enabled:       cfg.Config.OIDC.Enabled,
		Issuer:        cfg.Config.OIDC.Issuer,
		ClientID:      cfg.Config.OIDC.ClientID,
		Audiences:     cfg.Config.OIDC.Audiences,
		Scopes:        cfg.Config.OIDC.Scopes,
		ClaimMappings: cfg.Config.OIDC.ClaimMappings,
	})
	if err != nil {
		slog.Warn("oidc authenticator init failed, OIDC auth disabled", "error", err)
	}
	if oidcAuth.Enabled() {
		slog.Info("oidc authenticator initialized", "issuer", cfg.Config.OIDC.Issuer)
	}

	// A1 fix: construct AdminAuth via DI instead of global SetJWTSecret/SetAdminUsers
	var adminAuthObj *admin.AdminAuth
	if cfg.Config.Admin != nil && cfg.Config.Admin.Enabled {
		adminAuthObj, err = admin.NewAdminAuth(cfg.Config.Admin.JWTSecret, cfg.Config.Admin.Users)
		if adminAuthObj != nil && cfg.Config.Server.TLS == nil {
			adminAuthObj.SetInsecureCookie(true)
		}
		if err != nil {
			slog.Warn("admin auth init failed", "error", err)
		} else if adminAuthObj.Enabled() {
			slog.Info("admin auth initialized")
		}
	}
	if adminAuthObj == nil {
		adminAuthObj = &admin.AdminAuth{}
	}

	// R6: server-wide shutdown signal for the resumable-stream liveCtx roots.
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	srv := &Server{
		cfg:             cfg,
		cfgPath:         cfgPath,
		hwCollector:     hwCollector,
		router:          routerEngine,
		pool:            pool,
		tokEngine:       tokEngine,
		startTime:       time.Now(),
		realtimeProxy:   rp,
		rateLimiter:     middleware.NewRateLimiter(),
		shellDaily:      newShellDailyTokens(),
		cache:           cache.New(cfg.Config.Cache),
		fetchCoalescer:  newCoalescer(),
		costTracker:     cost.NewTracker(10000),
		trafficSessions: traffic.NewStore(),
		modelsCatalog:  newModelsCatalogStore(),
		piiMiddleware:   middleware.NewPIIMiddleware(cfg.Config.PII),
		// G4: the guardrail chain activates only when guardrails: is
		// configured; nil keeps the legacy single-point PII behavior.
		guardrailChain: middleware.NewGuardrailChain(cfg.Config.Guardrails, cfg.Config.PII),
		cloudStrategy:  cs,
		latencyTracker: lt,
		store:          s,
		tryQuotaMeter:  quotaMeter,
		// #400: wire the embedding function from the adapter pool so an
		// enabled semantic cache actually caches. nil (disabled) when the
		// provider/model config is incomplete — NewSemanticCache WARNs.
		semanticCache:     cache.NewSemanticCache(cfg.Config.SemanticCache, buildSemanticEmbedFn(cfg.Config.SemanticCache, pool)),
		otelShutdown:      otelShutdown,
		oidcAuth:          oidcAuth,
		adminAuth:         adminAuthObj,
		connectorRegistry: newConnectorRegistry(cfg),
		oauth2States:      make(map[string]oauth2StateEntry),
		mcpHandler:        initMCPHandler(cfg),
		taskRegistry:      NewTaskRegistry(),
		taskLedger:        newTaskBudgetLedgerFromConfig(cfg),
		budgetJournal:     initBudgetJournal(cfg),
		harness:           harness.NewManager(),
		activeReqs:        newActiveRequests(),
		shutdownCtx:       shutdownCtx,
		shutdownCancel:    shutdownCancel,
		browserHandler:    browserHandler,
	}
	if err := srv.harness.Configure(cfg.Config.Routing.Harness); err != nil {
		slog.Error("harness hooks remain unavailable after initialization failure", "error", err)
	}
	// Governance dashboard: cooldown arm/clear land in fg_gateway_events
	// via the persistence sink (no-op log-only when persistence is off).
	cs.SetEventHook(srv.recordGovernanceEvent)
	// #595: build the exchange-plane signer when token exchange is enabled.
	// The RSA keypair is generated on first boot and persisted in the store
	// data dir so minted tokens survive restarts.
	if cfg.Config.Auth.TokenExchange.Enabled {
		signer, err := exchange.NewSigner(cfg.Config.Store.DataDir)
		if err != nil {
			slog.Error("token exchange enabled but signer init failed; exchange plane disabled (#595)", "error", err)
		} else {
			srv.tokenSigner = signer
			slog.Info("token exchange plane wired (#595)", "data_dir", cfg.Config.Store.DataDir, "max_ttl", cfg.Config.Auth.TokenExchange.MaxTTL)
		}
	}
	// #151: build the managed-settings Ed25519 signer when enabled. nil when
	// disabled — routes are not registered below in that case.
	srv.managedSettingsSigner = newManagedSettingsSigner(cfg.Config.ManagedSettings)
	if srv.managedSettingsSigner != nil {
		slog.Info("managed-settings signing endpoint wired")
	}
	// #598: tenant model-policy store is constructed + loaded at boot
	// unconditionally (not gated on web_shell.enabled) so policies survive
	// restarts regardless of which surfaces are active.
	srv.initModelPolicyStore()
	// #608: rollout tap plane. nil tap when disabled — decision + record
	// paths are nil-safe, and the sink only opens when enabled.
	if cfg.Config.RolloutTap.Enabled {
		srv.rolloutTap = rollout.NewTap(rollout.TapConfig{
			Enabled:     cfg.Config.RolloutTap.Enabled,
			ContentMode: cfg.Config.RolloutTap.ContentMode,
			Tenants:     cfg.Config.RolloutTap.Tenants,
			SinkPath:    cfg.Config.RolloutTap.SinkPath,
			MaxQueue:    cfg.Config.RolloutTap.MaxQueue,
		})
		slog.Info("rollout tap plane wired (#608)", "sink_path", cfg.Config.RolloutTap.SinkPath, "content_mode", cfg.Config.RolloutTap.ContentMode, "tenants", len(cfg.Config.RolloutTap.Tenants))
	}
	// #844: durable attempt journal. nil when disabled — no file is opened
	// and settlement behaves exactly as before (fail-closed off).
	if cfg.Config.Accounting.AttemptJournal.Enabled {
		if j, jerr := openAttemptJournal(cfg.Config.Store.DataDir, cfg.Config.Accounting.AttemptJournal.Path, cfg.Config.Accounting.AttemptJournal.MaxBytes); jerr != nil {
			slog.Error("attempt journal open failed; settlement journaling disabled this run", "error", jerr)
		} else {
			srv.attemptJournal = j
			if rerr := srv.recoverAttemptJournal(); rerr != nil {
				slog.Error("attempt journal recovery incomplete; pending records kept for next restart", "error", rerr)
			}
		}
	}
	// #157: build the fusion-identity gRPC control-plane client. NewClient
	// returns nil on empty endpoint (caller convention: nil = disabled,
	// IdentityAuth middleware pass-through). The local APIKeyAuthWithStore
	// path remains the fallback when identity is disabled or unreachable
	// (fallback_to_local). Rebuilt on hot-reload in RebuildMiddlewareChain.
	srv.identityClient = identity.NewClient(
		cfg.Config.Identity.Endpoint,
		cfg.Config.Identity.DeadlineMS,
		cfg.Config.Identity.KeepAliveSec,
		cfg.Config.Identity.BreakerThreshold,
		cfg.Config.Identity.BreakerOpenSec,
		cfg.Config.Identity.FallbackToLocal,
		cfg.Config.Identity.ServiceTokenFile,
	)
	if srv.identityClient != nil {
		slog.Info("identity control-plane client wired", "endpoint", cfg.Config.Identity.Endpoint)
	}
	// #633: prepaid-bucket balances. Built unconditionally (a nil-ledger hot
	// reload would panic the gate) — idle cost is a map + one JSON file read.
	// NewLedger expands the tilde in data_dir itself (config values carry a
	// literal `~/` Go's os package does not expand).
	srv.billingLedger = billing.NewLedger(cfg.Config.Store.DataDir)
	// R10 (audit): size the global concurrent-stream semaphore. 0 disables the
	// cap (streamSem stays nil → acquireStreamSlot is a no-op, back-compat).
	if n := cfg.Config.Routing.Stream.MaxConcurrentStreams; n > 0 {
		srv.streamSem = make(chan struct{}, n)
		slog.Info("global concurrent stream cap enabled", "max", n)
	}
	srv.taskRegistry.SetLimits(
		cfg.Config.Routing.AgentTasks.TTL,
		cfg.Config.Routing.AgentTasks.MaxEntries,
	)
	// #118: build the MCP auth gate once. Credentials resolve from mcp.token
	// (preferred) falling back to auth.master_key. Config validation already
	// rejects an enabled MCP with no credential, so the gate here is defense in
	// depth — if both are empty and MCP somehow enabled, the gate rejects every
	// request (fail-closed). nil when MCP is disabled.
	if cfg.Config.MCP.Enabled {
		srv.mcpGate = mcp.AuthGate(mcp.AuthConfig{
			Token:     cfg.Config.MCP.Token,
			MasterKey: cfg.Config.Auth.MasterKey,
		})
		slog.Info("MCP auth gate armed (independent of main auth chain)",
			"has_token", cfg.Config.MCP.Token != "",
			"has_master_key", cfg.Config.Auth.MasterKey != "")
	}
	if cfg.Config.Routing.Stream.ResumeEnabled {
		srv.streamBuffers = NewStreamBufferStore(
			cfg.Config.Routing.Stream.ResumeMaxEvents,
			cfg.Config.Routing.Stream.ResumeMaxBytes,
			cfg.Config.Routing.Stream.ResumeMaxEntries,
			cfg.Config.Routing.Stream.ResumeTTL,
		)
		slog.Info("resumable streams enabled (local MLX path)",
			"max_events", cfg.Config.Routing.Stream.ResumeMaxEvents,
			"max_bytes", cfg.Config.Routing.Stream.ResumeMaxBytes,
			"max_entries", cfg.Config.Routing.Stream.ResumeMaxEntries,
			"ttl", cfg.Config.Routing.Stream.ResumeTTL.String())
		// R1: launch the stream-buffer reaper through lifecycle.Worker so
		// Shutdown can Stop (cancel + join) it instead of leaking. H3
		// panic-restart inherited from the Worker; the loop honors ctx.Done().
		srv.reapStreamBuffersWorker = lifecycle.Start(context.Background(),
			"server_reap_expired_stream_buffers", srv.reapExpiredStreamBuffers)
	}
	// R1: launch the task + oauth2 reapers through lifecycle.Worker so Shutdown
	// can Stop (cancel + join) each instead of leaking. H3 panic-restart
	// inherited from the Worker; each loop honors ctx.Done().
	srv.reapTasksWorker = lifecycle.Start(context.Background(),
		"server_reap_expired_tasks", srv.reapExpiredTasks)
	srv.evictOAuth2Worker = lifecycle.Start(context.Background(),
		"server_evict_oauth2_states", srv.evictOAuth2States)

	// #215: construct the shell subsystem + start the health poller when
	// enabled. Poller is a lifecycle worker (R1 lesson) so Shutdown cancels
	// and joins it.
	srv.setupShell()
	if srv.shellRegistry != nil {
		// Relative health paths (#223 same-origin) are resolved against the
		// gateway's own origin — the built-in admin console ships
		// health=/healthz and would otherwise go unreachable one heartbeat
		// timeout after every restart.
		baseOrigin := "http://127.0.0.1:" + strconv.Itoa(cfg.Config.Server.Port)
		poller := shell.NewHealthPoller(srv.shellRegistry, cfg.Config.Shell.HealthPollInterval, baseOrigin)
		poller.SetUpstreamResolver(srv.resolveShellUpstream)
		slog.Info("shell health poller started", "interval", cfg.Config.Shell.HealthPollInterval, "base_origin", baseOrigin)
		srv.shellPoller = lifecycle.Start(context.Background(), "shell_health_poller", poller.Run)
	}
	return srv
}

func initMCPHandler(cfg *config.ConfigSnapshot) *mcp.Handler {
	if !cfg.Config.MCP.Enabled {
		slog.Info("MCP gateway disabled")
		return nil
	}
	gwCfg := mcp.GatewayConfig{
		Host:        cfg.Config.MCP.Host,
		Port:        cfg.Config.MCP.Port,
		TokenBudget: cfg.Config.MCP.TokenBudget,
		MaxRequests: cfg.Config.MCP.MaxRequests,
		NodePort:    cfg.Config.MCP.NodePort,
		LocalPort:   cfg.Config.MCP.LocalPort,
	}
	gw := mcp.NewMCPClusterGateway(gwCfg)
	gw.Start()
	// #129 Gap 3: install the managed-MCP per-node tool allowlist from config.
	// Empty = unrestricted; non-empty rejects unlisted tools at admission.
	if len(cfg.Config.MCP.ManagedToolAllowlist) > 0 {
		gw.SetManagedToolAllowlist(cfg.Config.MCP.ManagedToolAllowlist)
		slog.Info("MCP managed tool allowlist wired",
			"permitted_tools", len(cfg.Config.MCP.ManagedToolAllowlist),
		)
	}
	slog.Info("MCP cluster gateway initialized", "host", gwCfg.Host, "port", gwCfg.Port)
	return mcp.NewHandler(gw)
}

func (s *Server) Start() error {
	// M1 fix: build middleware chain once at startup
	s.buildMiddlewareChain()

	mux := http.NewServeMux()
	s.mux = mux // #173: batch worker loops requests back through this mux
	// fusion-site#215: in-site feedback ingest (loopback-only, Bearer-gated).
	mux.HandleFunc("/api/feedback", s.handleFeedback)
	// #973: fusion-code OAuth profile endpoint (new path + legacy alias).
	s.registerProfileRoutes(mux)

	mux.HandleFunc("/v1/chat/completions", s.withMiddleware(s.handleChatCompletions))
	// #203: dedicated K-12 BNUP streaming endpoint — forces bnup model +
	// grammar regardless of bnup_mode, always SSE.
	mux.HandleFunc("/v1/solve-stream", s.withMiddleware(s.handleSolveStream))
	mux.HandleFunc("/v1/completions", s.withMiddleware(s.handleCompletions))
	mux.HandleFunc("/v1/embeddings", s.withMiddleware(s.handleEmbeddings))
	mux.HandleFunc("/v1/rerank", s.withMiddleware(s.handleRerank))
	mux.HandleFunc("/v1/realtime", s.withMiddleware(s.handleRealtime))
	mux.HandleFunc("/v1/models", s.withMiddleware(s.handleModels))
	// #486 model-policy plane: admin policy admin + per-user resolution.
	mux.HandleFunc("/v1/model-policy", s.withPrincipalBridge(s.handleModelPolicy))
	mux.HandleFunc("/v1/model-preference", s.withPrincipalBridge(s.handleModelPreference))
	// #488 product catalog merge view (catalog x manifests x supervisor);
	// degrade-by-design per source, gated by catalog.enabled (snapshot at
	// Start time — route registration is not hot-reloadable). #504: wrapped
	// in withPrincipalBridge so a browser shell session (or admin JWT)
	// passes the auth chain — the shell cannot hold an fg-key; /api/v1/
	// catalog is the shell-path alias (mirror of /api/v1/model-policy).
	if snap := s.snapshot(); snap == nil || snap.Config.Catalog.Enabled {
		mux.HandleFunc("/v1/catalog", s.withPrincipalBridge(s.handleCatalog))
		mux.HandleFunc("/api/v1/catalog", s.withPrincipalBridge(s.handleCatalog))
	}
	mux.HandleFunc("/v1/cost", s.withMiddleware(s.handleCost))
	// #628: per-call usage ledger for the site /my/usage page — same
	// middleware chain (key auth) and same access scoping as /v1/cost.
	mux.HandleFunc("/v1/usage/report", s.withMiddleware(s.handleUsageReport))
	mux.HandleFunc("/v1/images/generations", s.withMiddleware(s.handleImages))
	mux.HandleFunc("/v1/messages", s.withMiddleware(s.handleAnthropicMessages))
	mux.HandleFunc("/v1/responses", s.withMiddleware(s.handleResponses))
	// #116 resumable SSE: replay endpoint for the local MLX path. Prefix-matched
	// (/v1/messages/{stream_id}/events); path parsed in handleStreamResume. Only
	// responds when routing.stream.resume_enabled — otherwise 404.
	mux.HandleFunc("/v1/messages/", s.withMiddleware(s.handleStreamResume))
	// #139 namespace-neutral replay route: /v1/stream/{stream_id}/events.
	// Same handler as /v1/messages/{sid}/events so an OpenAI-wire client
	// (/v1/chat/completions) need not cross into the Anthropic namespace to
	// resume a broken stream — the self-describing X-Fusion-Stream-Resume-URL
	// header on the original stream response points here.
	mux.HandleFunc("/v1/stream/", s.withMiddleware(s.handleStreamResume))
	// #102 ADR-001 sub-task 4: agent task cancel endpoint. Prefix-matched so
	// the {id}/cancel suffix is parsed manually in handleAgentTask (no Go
	// 1.22 path-pattern dep). Auth via withMiddleware (existing key auth).
	mux.HandleFunc("/v1/agent/tasks/", s.withMiddleware(s.handleAgentTask))
	mux.HandleFunc("/v1/audio/transcriptions", s.withMiddleware(s.handleTranscriptions))
	mux.HandleFunc("/v1/audio/speech", s.withMiddleware(s.handleSpeech))
	// #698: fusion-mlx media surfaces the drama pipeline needs — local-only
	// passthrough with full router admission (breaker, access checks) and the
	// media body cap (ProxyMaxBodySize, video i2v embeds base64 frames).
	mux.HandleFunc("/v1/images/generate", s.withMiddleware(s.mediaJSONHandler("images-generate")))
	mux.HandleFunc("/v1/images/edits", s.withMiddleware(s.mediaMultipartHandler("images-edits")))
	mux.HandleFunc("/v1/images/super-resolution", s.withMiddleware(s.mediaMultipartHandler("images-super-resolution")))
	mux.HandleFunc("/v1/videos/generate", s.withMiddleware(s.mediaJSONHandler("videos-generate")))
	// #698: voice capability metadata (drama TTS voice-pool discovery).
	mux.HandleFunc("/v1/audio/voices", s.withMiddleware(s.handleAudioVoices))
	mux.HandleFunc("/v1/moderations", s.withMiddleware(s.handleModeration))
	mux.HandleFunc("/v1/batches", s.withMiddleware(s.handleBatches))
	mux.HandleFunc("/v1/batches/", s.withMiddleware(s.handleBatchCRUD))

	// Model load/unload interception -> redirect to model-hub
	mux.HandleFunc("/v1/models/", s.withMiddleware(s.handleModelLoadUnload))

	// #340: fusion-mlx tool-surface passthrough + distinct model-manage route.
	s.registerMLXToolRoutes(mux)

	// Model-hub reverse proxy routes
	s.setupModelHubRoutes(mux)

	// MCP cluster gateway routes. F1 fix: route through withMiddleware so MCP
	// endpoints share the gateway auth/rate-limit/budget gate — previously
	// mounted on the bare mux, /mcp/v1/call was reachable unauthenticated and
	// could trigger forwardToNode's outbound dial (SSRF amplifier).
	// #118: the shared chain alone is NOT enough — auth.enabled=false or
	// passthrough reopens /mcp/v1/call. The MCP auth gate (mcp.token ||
	// master_key, independent of the main chain) is now layered on top. When a
	// dedicated MCP listener is configured (mcp.listen_enabled), MCP routes are
	// served ONLY there with the gate as the sole middleware — NOT on the shared
	// mux — for security-domain isolation. Otherwise they stay on the shared mux
	// under shared-chain + gate.
	if s.mcpHandler != nil {
		if s.cfg.Config.MCP.ListenEnabled {
			// Dedicated listener owns MCP routes exclusively; do NOT register
			// them on the shared mux. Listener started below in startMCPListener.
			slog.Info("MCP routes delegated to dedicated listener (not on shared mux)",
				"host", s.cfg.Config.MCP.Host, "port", s.cfg.Config.MCP.Port)
		} else {
			s.mcpHandler.RegisterRoutesWithGate(mux, s.withMiddleware, s.mcpGate)
		}
	}

	// #130: cross-node browser-session scheduling routes. Registered only when
	// the browser handler is non-nil (browser.enabled in config). Create/
	// execute/close go through the key-auth wrap; the admin node map + metrics
	// go through the admin-role wrap — same auth surfaces as /v1/* and /admin/*,
	// no parallel auth path. RegisterRoutes is a no-op when the handler/ proxy
	// is nil, so a disabled subsystem adds no routes.
	if s.browserHandler != nil {
		s.browserHandler.RegisterRoutes(mux, s.withMiddleware, s.withAdminOnly)
		slog.Info("browser scheduling routes registered",
			"node_count", len(s.cfg.Config.Browser.Nodes))
	}

	// #215: union-web shell routes — manifest registry, session issuance,
	// and the /shell/<module_id>/ proxy with the standardized error envelope.
	// No-op when shell.enabled=false (nothing registered, subsystem inert).
	if s.shellSessions != nil {
		s.registerShellRoutes(mux)
	}

	// /svc/<name>/ platform-service routes (config-conventions §1/§5): the
	// single entry business apps use to reach identity/rag/drawing-parser
	// with FUSION_CLIENT_KEY. No-op when service_routes is unset.
	s.registerServiceRoutes(mux)

	// #949: /domain-factory/* loopback control-plane proxy for the domain-factory
	// daemon (settlement P7 consumer leg). No-op when domain_factory.base_url
	// is unset (fail-closed default).
	s.registerDomainFactoryProxy(mux)

	// #772: /gw/distributed/{peer}/ engine-to-engine activation-transfer
	// proxy for pipeline-parallel clusters. No-op when distributed.peers is
	// empty (fail-closed default — engines stay loopback-only, no routes).
	s.registerDistributedRoutes(mux)

	// #506: unified auth portal — /auth SPA, public identity auth proxy
	// (allowlisted), and one-time code handoff. No-op when
	// auth_portal.enabled=false (fail-closed).
	s.registerAuthPortalRoutes(mux)

	// #262 K2: user API key CRUD — master-gated credential issuance surface.
	// Always registered (the control plane is not feature-flagged); auth is
	// the master key itself via withMasterKey inside registerUserKeyRoutes.
	s.registerUserKeyRoutes(mux)

	// Connector plugin framework routes
	mux.HandleFunc("/gateway/v1/connector/list", s.withMiddleware(s.handleConnectorList))
	mux.HandleFunc("/gateway/v1/connector/test", s.withMiddleware(s.handleConnectorTest))
	mux.HandleFunc("/gateway/v1/connector/", s.withMiddleware(s.handleConnectorAction))
	mux.HandleFunc("/gateway/v1/interrupt/classify", s.withMiddleware(s.handleInterruptClassify))
	mux.HandleFunc("/gateway/v1/connection", s.withMiddleware(s.handleConnectionList))
	mux.HandleFunc("/gateway/v1/connection/", s.withMiddleware(s.handleConnectionCRUD))
	mux.HandleFunc("/gateway/v1/oauth2/authorize", s.withMiddleware(s.handleOAuth2Authorize))
	mux.HandleFunc("/gateway/v1/oauth2/callback", s.withMiddleware(s.handleOAuth2Callback))

	// #151: server-side signed managed-settings endpoint. Enterprise fusion-code
	// clients fetch remote policy here; the payload is signed with an Ed25519
	// private key (X-Fusion-Signature: ed25519:<base64>) so a compromised/
	// impersonating server cannot serve a consistently-poisoned payload that
	// passes the client's local checksum recompute. Pubkey endpoint lets the
	// client pin the verification key. Registered only when managed_settings
	// is enabled (signer non-nil); behind withMiddleware (fg-key auth).
	if s.managedSettingsSigner != nil {
		mux.HandleFunc("/gateway/v1/managed-settings", s.withMiddleware(s.handleManagedSettings))
		mux.HandleFunc("/gateway/v1/managed-settings/pubkey", s.withMiddleware(s.handleManagedSettingsPubkey))
		slog.Info("managed-settings routes registered",
			"payload_endpoint", "/gateway/v1/managed-settings",
			"pubkey_endpoint", "/gateway/v1/managed-settings/pubkey")
	}

	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	mux.HandleFunc("/livez", s.handleLivez)
	// #659: public machine-readable rate plan (gw#633 follow-up). No auth
	// wall — it publishes list prices only, nothing per-key. 404s while
	// billing is disabled so consumers fall back to placeholder copy.
	mux.HandleFunc("/v1/rates", s.handleRates)
	mux.HandleFunc("/v1/status", s.withMiddleware(s.handleStatus))

	// #595: token exchange plane. The exchange endpoint sits behind the
	// standard middleware chain (bootstrap credential resolves there); the
	// JWKS endpoint is public-read (public keys only) so downstream
	// verifiers validate minted tokens offline. Both 404 when
	// auth.token_exchange.enabled=false (signer nil).
	mux.HandleFunc("POST /auth/api/token/exchange", s.withMiddleware(s.handleTokenExchange))
	mux.HandleFunc("GET /.well-known/jwks.json", s.handleJWKS)

	// #163: cluster-wide admission + shared circuit-breaker visibility for
	// multi-node MLX clients (fusion-code). Read-only, fg-key auth. Returns
	// the gateway-owned per-node concurrency budget, aggregated per-node
	// breaker state, and routability so clients poll ONE source and route
	// around a failed node without per-process rediscovery. 404 when cluster
	// is disabled (clusterDiscovery nil) — same absence contract as /v1/status
	// omitting the cluster key.
	mux.HandleFunc("/gateway/v1/cluster/health", s.withMiddleware(s.handleClusterHealth))

	// #34: proxy fusion-mlx /stats through the gateway so clients configured to
	// route mlx traffic via :11432 (e.g. fusion-cli bench mem) can fetch
	// server-side memory stats. Shares the /v1/* fg-key auth chain
	// (withMiddleware); the provider's ReverseProxy injects the backend
	// Authorization + X-Fusion-Route. Path is forwarded verbatim (/stats).
	mux.HandleFunc("/stats", s.withMiddleware(s.handleMLXStats))

	// #327: proxy fusion-mlx /v1/laya/* through the gateway verbatim so
	// gateway-mode clients (fusion-bench gateway-default routing) reach the
	// laya-mlx surface routes without a direct :11434 exception. Shares the
	// /v1/* fg-key auth chain; the provider's ReverseProxy injects the backend
	// Authorization + X-Fusion-Route.
	mux.HandleFunc("/v1/laya/", s.withMiddleware(s.handleLayaProxy))

	// Audit fix: /metrics requires master-key auth
	mux.HandleFunc("/metrics", s.withMasterKey(observability.Handler().ServeHTTP))

	// Inbound model-hub webhook receiver (POST /webhooks/model-hub): verifies
	// HMAC-SHA256 over the raw body with routing.webhooks.model_hub.secret, and
	// on adapter.* events triggers an immediate AdapterIndex refresh. Only
	// registered when routing.webhooks.model_hub.enabled is true. Not behind
	// withMiddleware (fg-key auth chain) — webhooks authenticate via the shared
	// HMAC secret in the X-Webhook-Signature header, not an API key.
	if modelHubWebhookEnabled(s.cfg) {
		mux.HandleFunc("/webhooks/model-hub", s.handleModelHubWebhook)
		slog.Info("registered inbound model-hub webhook receiver", "path", "/webhooks/model-hub")
	}

	// B11: admin ops behind withAdminOnly (admin JWT role), not withMiddleware
	// (API-key auth). The prior wiring let any low-privilege inference key
	// (even one restricted by allowed_models) force a GC pause or trigger a
	// config reload racing in-flight requests. /admin/teams + /admin/orgs
	// already use withAdminOnly; gc/reload were the outliers.
	mux.HandleFunc("/admin/gc", s.withAdminOnly(s.handleAdminGC))
	mux.HandleFunc("/admin/config/reload", s.withAdminOnly(s.handleConfigReload))
	mux.HandleFunc("/admin/teams", s.withAdminOnly(s.handleAdminTeams))
	mux.HandleFunc("/admin/teams/", s.withAdminOnly(s.handleAdminTeamsCRUD))
	mux.HandleFunc("/admin/orgs", s.withAdminOnly(s.handleAdminOrgs))
	mux.HandleFunc("/admin/orgs/", s.withAdminOnly(s.handleAdminOrgsCRUD))

	// Admin API + Dashboard UI
	if s.cfg.Config.Admin != nil && s.cfg.Config.Admin.Enabled {
		// A1 fix: use DI-constructed adminAuth instead of globals
		adminHandler := admin.NewHandler(s.store, s.adminAuth, s.cfgPath)
		adminHandler.RegisterRoutes(mux)
		s.adminHandler = adminHandler
		// P3: re-apply the insights service wired before Start — the handler
		// above is created here, so a SetInsightsService call made between
		// New and Start had no handler to attach to.
		if s.insightsSvc != nil {
			adminHandler.SetInsightsService(s.insightsSvc)
		}
		if s.eventRecorder != nil {
			adminHandler.SetEventRecorder(s.eventRecorder)
		}
		if s.correlation != nil {
			adminHandler.SetCorrelationStore(s.correlation)
		}
		mux.HandleFunc("/admin/api/login", s.adminAuth.HandleLogin)
		mux.HandleFunc("/admin/api/logout", s.adminAuth.HandleLogout)
		// #471: one-click admin sign-in for the embedded console iframe —
		// exchanges the shell session (cookie or Bearer) for the admin JWT
		// cookie. Registered before the /admin/ SPA catch-all.
		mux.HandleFunc("/admin/api/sso", s.handleAdminSSO)
		// #514: try-quota admin surfaces (per-sub usage + budget overrides),
		// admin-role gated like the orgs routes.
		mux.HandleFunc("/admin/api/try-quota/usage", s.withAdminOnly(s.handleTryQuotaUsage))
		mux.HandleFunc("/admin/api/try-quota/quota", s.withAdminOnly(s.handleTryQuotaQuery))
		mux.HandleFunc("/admin/api/try-quota/budget", s.withAdminOnly(s.handleTryQuotaBudget))
		// Governance report (LiteLLM-gap dashboard wave) — exact pattern
		// wins over the admin handler's /admin/api/reports/ prefix.
		mux.HandleFunc("/admin/api/reports/governance", s.withAdminOnly(s.handleGovernanceReport))
		// #633: billing rate-plan admin surface — rate/catalog summary +
		// prepaid balance top-up (manual executor until the identity order
		// plane lands upstream).
		mux.HandleFunc("/admin/api/billing/summary", s.withAdminOnly(s.handleBillingSummary))
		mux.HandleFunc("/admin/api/billing/topup", s.withAdminOnly(s.handleBillingTopUp))
		// #30: proxy fusion-mlx admin fine-tune API through the gateway so
		// fusion-trainer can target :11432 exclusively. Registered before the
		// /admin/ SPA catch-all so it takes precedence; shares the /v1/*
		// fg-key auth chain (withMiddleware). Gateway injects X-Fusion-Route
		// internally — clients send nothing extra.
		mux.HandleFunc("/admin/api/fine-tune/", s.withMiddleware(s.handleMLXAdminProxy))
		// #836: nightly-flywheel canary surfaces — same fg-key chain as the
		// fine-tune proxy (the trainer already holds it). Register/promote/
		// delete mutate the engine-owned registry; GET is the ops readback.
		// Sampled traffic stays unchanged while routing.canary.enabled=false,
		// so the trainer's best-effort calls never 404 during rollout.
		mux.HandleFunc("/admin/api/canary/register", s.withMiddleware(s.handleCanaryRegister))
		mux.HandleFunc("/admin/api/canary/promote", s.withMiddleware(s.handleCanaryPromote))
		mux.HandleFunc("/admin/api/canary/", s.withMiddleware(s.handleCanaryDelete))
		mux.HandleFunc("/admin/api/canary", s.withMiddleware(s.handleCanaryList))
		// #843: role rollback state/history reads and audited stable overrides
		// stay on the management plane; inference keys are never admin actors.
		mux.HandleFunc("/admin/api/canary/rollback/state", s.withAdminOnly(s.handleCanaryRollbackState))
		mux.HandleFunc("/admin/api/canary/rollback/history", s.withAdminOnly(s.handleCanaryRollbackHistory))
		mux.HandleFunc("/admin/api/canary/rollback/override", s.withAdminOnly(s.handleCanaryRollbackOverride))
		mux.Handle("/admin/", http.StripPrefix("/admin/", adminui.Handler()))
	}

	// pprof endpoints — disabled by default, enable via server.enable_pprof
	if s.cfg.Config.Server.EnablePProf {
		mux.HandleFunc("/debug/pprof/", s.withMasterKey(pprof.Index))
		mux.HandleFunc("/debug/pprof/cmdline", s.withMasterKey(pprof.Cmdline))
		mux.HandleFunc("/debug/pprof/profile", s.withMasterKey(pprof.Profile))
		mux.HandleFunc("/debug/pprof/symbol", s.withMasterKey(pprof.Symbol))
		mux.HandleFunc("/debug/pprof/trace", s.withMasterKey(pprof.Trace))
		slog.Warn("pprof endpoints enabled — access requires master_key")
	}

	// #247: host the union-web shell SPA same-origin at the gateway root when
	// web_shell.spa_dir is configured. The "/" catch-all sits below every API
	// namespace via ServeMux longest-pattern precedence (/v1/*, /shell/,
	// /admin/, /api/v1/shell/*, /health ... all keep winning); unmatched
	// paths fall back to the SPA's index.html (deep links). Empty spa_dir
	// (default) registers nothing — the dev posture (:11430 vite proxy) and
	// today's 404-on-unmatched behavior stay unchanged.
	s.registerShellSPA(mux)

	addr := fmt.Sprintf("%s:%d", s.cfg.Config.Server.Host, s.cfg.Config.Server.Port)

	// #493: lan tier arms the hard auth gate around the whole mux — every
	// non-allowlisted route requires a credential before a handler runs.
	var muxHandler http.Handler = mux
	if guard := s.lanGuardHandler(); guard != nil {
		muxHandler = guard(mux)
	}

	s.httpServer = &http.Server{
		Addr:              addr,
		Handler:           muxHandler,
		ReadTimeout:       30 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // F3 fix: SSE streams need no write deadline; per-request timeouts handled by ctx
		IdleTimeout:       120 * time.Second,
	}

	// Inbound UDS listener (client -> gateway), orthogonal to TCP. When enabled
	// it serves the same mux on a unix socket. Served in a safeGo goroutine so
	// the TCP path still blocks Start() (main.go relies on Start() blocking until
	// shutdown). When only UDS is desired, TCP still binds (port 0 collision is
	// caught by validate) — keeping TCP up is intentional: admin/dashboard and
	// health probes stay reachable, and UDS is the low-latency app path.
	if uds := s.cfg.Config.Server.UnixSocket; uds != nil && uds.Enabled {
		ln, err := s.listenUnix(uds)
		if err != nil {
			return fmt.Errorf("listen unix socket: %w", err)
		}
		s.unixListener = ln
		slog.Info("inbound UDS listener serving", "path", uds.Path)
		safego.Go("uds_serve", func() {
			if err := s.serve(ln); err != nil && err != http.ErrServerClosed {
				slog.Error("uds serve error", "path", uds.Path, "error", err)
			}
		})
	}

	// #118: dedicated MCP HTTP listener — security-domain isolation from the
	// main :11432 mux. Serves ONLY the MCP routes under the MCP auth gate (sole
	// middleware; no shared rate-limit/budget chain, those are inference
	// concerns). Bound before the main ListenAndServe so a port collision fails
	// Start() fast rather than after the main server is up. Served in a safeGo
	// goroutine; drained in Shutdown BEFORE the main httpServer (F7 ordering —
	// MCP's forwardToNode outbound calls finish before the main drain cuts their
	// upstream). ListenEnabled + Host/Port + credential are validated in
	// config.Validate, so reaching here means a bind is safe to attempt.
	if s.mcpHandler != nil && s.cfg.Config.MCP.ListenEnabled {
		if err := s.startMCPListener(); err != nil {
			return fmt.Errorf("start MCP listener: %w", err)
		}
	}

	// #173: batch worker drains pending /v1/batches submissions. Loops each
	// request back through s.mux (same middleware chain as client traffic).
	// No-op when batch.enabled=false in config.
	s.startBatchWorker()

	if s.cfg.Config.Server.TLS != nil && s.cfg.Config.Server.TLS.CertFile != "" && s.cfg.Config.Server.TLS.KeyFile != "" {
		slog.Info("server starting with TLS", "addr", addr, "cert", s.cfg.Config.Server.TLS.CertFile)
		if s.cfg.Config.Server.ReusePort {
			ln, err := listenReusePort(addr)
			if err != nil {
				return fmt.Errorf("listen %s (reuse_port): %w", addr, err)
			}
			return s.httpServer.ServeTLS(ln, s.cfg.Config.Server.TLS.CertFile, s.cfg.Config.Server.TLS.KeyFile)
		}
		return s.httpServer.ListenAndServeTLS(s.cfg.Config.Server.TLS.CertFile, s.cfg.Config.Server.TLS.KeyFile)
	}

	slog.Info("server starting", "addr", addr)
	if s.cfg.Config.Server.ReusePort {
		ln, err := listenReusePort(addr)
		if err != nil {
			return fmt.Errorf("listen %s (reuse_port): %w", addr, err)
		}
		return s.httpServer.Serve(ln)
	}
	return s.httpServer.ListenAndServe()
}

// listenReusePort lives in reuseport_unix.go / reuseport_windows.go: the
// SO_REUSEPORT setsockopt is unix-only, and a single shared implementation
// broke the windows/amd64 release build (undefined: unix.SetsockoptInt).

// listenUnix creates the inbound UDS listener. A stale socket file from a
// previous unclean shutdown is removed first (os.Remove ignores NotExist), then
// net.Listen binds the socket and os.Chmod applies the configured permission
// bits (default 0660) so only the owning group can connect.
func (s *Server) listenUnix(uds *config.UnixSocketConfig) (net.Listener, error) {
	if err := os.Remove(uds.Path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("remove stale socket %s: %w", uds.Path, err)
	}
	ln, err := net.Listen("unix", uds.Path)
	if err != nil {
		return nil, fmt.Errorf("listen unix %s: %w", uds.Path, err)
	}
	mode := uds.Mode
	if mode == 0 {
		mode = 0660
	}
	if err := os.Chmod(uds.Path, os.FileMode(mode)); err != nil {
		ln.Close()
		return nil, fmt.Errorf("chmod socket %s: %w", uds.Path, err)
	}
	slog.Info("inbound UDS listener bound", "path", uds.Path, "mode", fmt.Sprintf("%04o", mode))
	return ln, nil
}

// startMCPListener binds the dedicated MCP HTTP listener (#118) on mcp.host:port
// and serves the MCP routes under the MCP auth gate as the sole middleware. The
// listener + server are stored on s for Shutdown drain. Config validation has
// already guaranteed Host/Port are set and a credential exists when MCP is
// enabled, so this only runs when a bind is valid to attempt. Served in a
// safeGo goroutine so the main TCP ListenAndServe still blocks Start().
func (s *Server) startMCPListener() error {
	addr := fmt.Sprintf("%s:%d", s.cfg.Config.MCP.Host, s.cfg.Config.MCP.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen tcp %s: %w", addr, err)
	}
	s.mcpListener = ln
	mcpMux := http.NewServeMux()
	s.mcpHandler.RegisterRoutesMCPOnly(mcpMux, s.mcpGate)
	s.mcpServer = &http.Server{
		Handler:           mcpMux,
		ReadTimeout:       30 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // MCP tool calls may stream / long-poll; no write deadline
		IdleTimeout:       120 * time.Second,
	}
	slog.Info("dedicated MCP listener serving (security-domain isolated, MCP auth gate only)",
		"addr", addr)
	safego.Go("mcp_serve", func() {
		if err := s.mcpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			slog.Error("mcp serve error", "addr", addr, "error", err)
		}
	})
	return nil
}

// serve runs httpServer.Serve on a listener. Used by the UDS path; the TCP
// path keeps ListenAndServe for its built-in addr binding.
func (s *Server) serve(ln net.Listener) error {
	return s.httpServer.Serve(ln)
}

func (s *Server) Shutdown(ctx context.Context) error {
	slog.Info("server shutting down")
	if s.otelShutdown != nil {
		if err := s.otelShutdown(ctx); err != nil {
			slog.Warn("otel shutdown error", "error", err)
		}
	}
	// #118: drain the dedicated MCP listener BEFORE the main httpServer. MCP
	// tool calls route through forwardToNode to fusion-mlx; draining MCP first
	// lets those in-flight outbound calls complete before the main drain (and
	// the subsequent autoStopLocal) cuts their upstream. Mirrors the F7
	// ordering principle (drain dependents before the upstream they depend on).
	// No-op when no dedicated listener is configured (shared-path MCP drains
	// with the main httpServer).
	if s.mcpServer != nil {
		if merr := s.mcpServer.Shutdown(ctx); merr != nil {
			slog.Warn("mcp listener shutdown error", "error", merr)
		}
	}
	// R6: cancel the resumable-stream liveCtx root so in-flight pumps stop
	// reading from a torn-down fusion-mlx and release their local slots,
	// instead of contending slots with the next process on a fast restart.
	// Done BEFORE the main httpServer drain: the pumps stop issuing new upstream
	// reads while the drain still flushes any in-flight client responses.
	if s.shutdownCancel != nil {
		s.shutdownCancel()
	}
	// B19: ensure the fallback root exists, then cancel it. Routing through
	// Once makes the read of liveFallbackCancel race-free against a request
	// goroutine lazily creating it.
	s.liveFallbackOnce.Do(func() {
		s.liveFallbackCtx, s.liveFallbackCancel = context.WithCancel(context.Background())
	})
	if s.liveFallbackCancel != nil {
		s.liveFallbackCancel()
	}
	var err error
	if s.httpServer != nil {
		err = s.httpServer.Shutdown(ctx)
	}
	// Inbound UDS cleanup: close the listener (stops the safeGo serve loop) and
	// unlink the socket file so a stale inode doesn't block the next start.
	if s.unixListener != nil {
		if cerr := s.unixListener.Close(); cerr != nil {
			slog.Warn("unix listener close error", "error", cerr)
		}
		if uds := s.cfg.Config.Server.UnixSocket; uds != nil && uds.Path != "" {
			if rerr := os.Remove(uds.Path); rerr != nil && !os.IsNotExist(rerr) {
				slog.Warn("unix socket unlink error", "path", uds.Path, "error", rerr)
			}
		}
	}
	// F2: flush any pending debounced team quota/cost write so the last burst
	// of AddCost before shutdown reaches disk (memory store only; redis
	// persists per-call). Done after HTTP drain so in-flight billed requests
	// have already recorded their cost. #117: the memory/redis write-profile
	// asymmetry (memory coalesces via debouncedPersister, redis per-call SET)
	// is the documented parity contract — see persistParityNote in
	// internal/store/memory/persist_debounce.go.
	if ms, ok := s.store.(*memorystore.MemoryStore); ok {
		ms.FlushQuota()
	}
	// R1: Stop (cancel + join) the 3 server-owned reapers and the 3
	// constructor-owned evictors so they do not outlive Shutdown and keep
	// ticking against a torn-down store/dead backend (goroutine leak). Before
	// R1 these used `for range ticker.C` with no stop signal and never joined.
	if s.reapTasksWorker != nil {
		s.reapTasksWorker.Stop()
	}
	if s.reapStreamBuffersWorker != nil {
		s.reapStreamBuffersWorker.Stop()
	}
	if s.evictOAuth2Worker != nil {
		s.evictOAuth2Worker.Stop()
	}
	// #506: stop the auth-portal janitor (cancel + join).
	if s.authPortalWorker != nil {
		s.authPortalWorker.Stop()
	}
	// #215: stop the shell health poller (cancel + join) so it does not tick
	// against a torn-down registry.
	if s.shellPoller != nil {
		s.shellPoller.Stop()
	}
	s.rateLimiter.Close()
	// #844: close the attempt journal last-ish so any settlement written
	// during the drain is fsynced before exit.
	if s.attemptJournal != nil {
		if jerr := s.attemptJournal.Close(); jerr != nil {
			slog.Warn("attempt journal close error", "error", jerr)
		}
	}
	// #950: close the budget journal so any settlement written during the
	// drain is fsynced before exit.
	if s.budgetJournal != nil {
		if jerr := s.budgetJournal.Close(); jerr != nil {
			slog.Warn("budget journal close error", "error", jerr)
		}
	}
	s.cache.Close()
	s.semanticCache.Close()
	// #157: tear down the identity gRPC control-plane channel. Best-effort —
	// in-flight ReleaseLease/ReportUsage goroutines already finished (they
	// run under fresh contexts, not the request ctx), so this just closes
	// the connection. No-op when identity is disabled (client nil).
	if s.identityClient != nil {
		if cerr := s.identityClient.Close(); cerr != nil {
			slog.Warn("identity client close error", "error", cerr)
		}
	}
	// #526: persist any pending debounced try-quota snapshot so the usage
	// rollup survives a graceful restart. No-op when the meter is disabled.
	if s.tryQuotaMeter != nil {
		s.tryQuotaMeter.Flush()
	}
	// #633: flush prepaid balances so a graceful restart never loses
	// deductions from the last second.
	s.billingLedger.Flush()
	if s.harness != nil {
		s.harness.Close()
	}
	return err
}

// SetPersistSink wires the PostgreSQL persistence sink (plan §4.2). Called
// by main.go after New when persistence.enabled; nil (default) keeps the
// request path capture-free.
func (s *Server) SetPersistSink(sink persist.Sink) {
	s.persistSink = sink
}

// SetOpsEmitter wires the ops flywheel event emitter (#689). Called by
// main.go after New when ops.enabled; nil (default) keeps the request path
// emission-free.
func (s *Server) SetOpsEmitter(e ops.Sink) {
	s.opsEmitter = e
}

// SetFeedbackStore wires the fusion_ops.feedback ingest (fusion-site#215).
// Called by main.go when the ops DSN is present; nil (default) keeps the
// endpoint returning 503 instead of silently dropping rows.
func (s *Server) SetFeedbackStore(f *FeedbackStore) {
	s.feedbackStore = f
}

// SetCorrelationStore wires the flywheel correlation store (#755). Called by
// main.go after New when correlation.enabled; nil (default) keeps the request
// path byte-identical — no header echo, no record write.
func (s *Server) SetCorrelationStore(st correlation.Store) {
	s.correlation = st
	if s.adminHandler != nil {
		s.adminHandler.SetCorrelationStore(st)
	}
}

// warnPersistNoSinkOnce (#344): a hot-reload can flip persistence.enabled on,
// but the sink is built once at startup — until a restart the gateway serves
// normally yet persists nothing. Fail visibly: one loud ERROR per process.
func (s *Server) warnPersistNoSinkOnce() {
	s.persistNoSinkWarned.Do(func() {
		slog.Error("persistence.enabled=true (hot-reload) but no persist sink — "+
			"request logs are NOT being persisted; restart the gateway with "+
			"FUSION_GW_PG_DSN set to activate persistence",
			"hint", "persistence sink is built once at startup; hot-reload cannot create it")
	})
}

// SetInsightsService wires the PG read layer into the admin API (P3). The
// admin Handler reads the service at request time, so wiring after New is
// safe — but the call must happen BEFORE Start (Start builds the handler;
// SetInsightsService re-application there races a post-Start call). A nil
// service keeps the insights endpoints answering 503.
func (s *Server) SetInsightsService(svc *insights.Service) {
	s.insightsSvc = svc
	if s.adminHandler != nil {
		s.adminHandler.SetInsightsService(svc)
	}
}

// SetEventRecorder wires the fg_gateway_events audit sink into the admin API
// for anomaly lifecycle mutations (P3b-2, plan §15.5). Same before-Start
// contract as SetInsightsService; Start re-applies it to the freshly built
// handler.
func (s *Server) SetEventRecorder(rec insights.EventRecorder) {
	s.eventRecorder = rec
	if s.adminHandler != nil {
		s.adminHandler.SetEventRecorder(rec)
	}
}

// enqueuePersistEntry assembles the persist.Entry at request finalize and
// hands it to the async sink. Called on EVERY exit (success, error, client
// cancel, panic-recovered) — cancel traffic is exactly what the persistence
// layer must keep. Enqueue is non-blocking; a dropped entry is logged at
// WARN with the drop counter as the only consequence.
func (s *Server) enqueuePersistEntry(entry *store.RequestLog, r *http.Request, rec *middleware.ResponseRecorder, pcfg config.PersistenceConfig, start time.Time) {
	capRes := middleware.FinalizeCapture(r, pcfg.Capture.RequestBody, pcfg.Capture.ResponseBody)
	reqBody := capRes.ReqBody
	if pcfg.Capture.StripAuthFields {
		reqBody = middleware.StripAuthFields(reqBody)
	}
	if pcfg.Capture.ImagePlaceholder {
		reqBody = middleware.PlaceholderImages(reqBody)
	}
	// G6: stamp contains_pii with the guard SSOT patterns — detection runs
	// regardless of the pii middleware config (Enabled gates request
	// handling, not evidence). Both directions are scanned: the model may
	// echo PII into the response.
	entry.ContainsPII = middleware.ScanGuardPII(string(reqBody)) ||
		middleware.ScanGuardPII(string(capRes.RespBody))
	// Stream responses accumulate raw SSE frames; the mime column tells the
	// Explorer (P3) how to render them.
	mime := rec.Header().Get("Content-Type")
	e := &persist.Entry{
		Log:           *entry,
		Endpoint:      r.URL.Path,
		ClientIP:      clientIPFromRequest(r),
		UserAgent:     r.UserAgent(),
		ReqBody:       reqBody,
		RespBody:      capRes.RespBody,
		ReqTruncated:  capRes.ReqTruncated,
		RespTruncated: capRes.RespTruncated,
		RespRawMime:   mime,
	}
	if err := s.persistSink.Enqueue(e); err != nil {
		slog.Warn("persist enqueue dropped", "error", err, "endpoint", e.Endpoint)
	}
}

// clientIPFromRequest prefers X-Forwarded-For (leftmost entry, proxy chain)
// then X-Real-IP, falling back to the connection peer.
func clientIPFromRequest(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i > 0 {
			return xff[:i]
		}
		return xff
	}
	if rip := r.Header.Get("X-Real-IP"); rip != "" {
		return rip
	}
	host := r.RemoteAddr
	if i := strings.IndexByte(host, ':'); i > 0 {
		return host[:i]
	}
	return host
}

// isLogSkippedPoll reports whether the request is a high-frequency poll that
// must not enter the request log (#351). Clients poll GET /v1/models and the
// shell manifest registry several times per second across keys; those rows
// flooded the 10k memory ring (and fg_request_logs) until the admin Logs page
// showed almost nothing but blank model/channel rows. Only logging is skipped
// — the handler itself still runs (stale-binary detection reads /v1/models).
func isLogSkippedPoll(r *http.Request) bool {
	if r.Method == http.MethodGet && (r.URL.Path == "/v1/models" || strings.HasPrefix(r.URL.Path, "/v1/models/")) {
		return true
	}
	if r.Method == http.MethodPost && r.URL.Path == "/api/v1/shell/manifests" {
		return true
	}
	return false
}

func (s *Server) withMiddleware(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// M1 fix: use cached middleware chain, rebuild on reload
		s.middlewareChainMu.RLock()
		chain := s.middlewareChain
		s.middlewareChainMu.RUnlock()

		start := time.Now()
		r = withTaskContext(r, parseTaskContext(r))
		entry := middleware.InitRequestLog(r)
		// Drain diagnostics: record the handler for as long as it runs so a
		// shutdown drain timeout can name the requests it is about to cut.
		slot := s.activeReqs.Begin(r.Method, r.URL.Path, entry.TraceID)
		defer s.activeReqs.End(slot)
		r = middleware.WithRequestLogContext(r, entry)
		r = r.WithContext(adapter.WithFusionHeaders(r.Context(), r))
		// #800: parse the privacy pin headers once (taint trust is decided
		// inside the engine from the authenticated principal) so Decide can
		// resolve the allowed backend set from the request context.
		if pinLocalOnly, pinTainted := parsePrivacyPin(r); pinLocalOnly || pinTainted {
			r = r.WithContext(router.WithPrivacyPin(r.Context(), pinLocalOnly, pinTainted))
		}
		rec := middleware.NewResponseRecorder(w)
		// #325: echo the resolved business trace id back so the caller can
		// correlate its own log lines with gateway call records — including
		// the gateway-seeded uuid when the client sent no X-Fusion-Trace.
		rec.Header().Set("X-Fusion-Trace", entry.TraceID)
		// Plan §9.2 (G5): self-identification headers so a client can verify
		// its request actually traversed the gateway — not a bare fusion-mlx
		// or a cloud endpoint answering directly. Server header carries the
		// build version for the same self-check.
		rec.Header().Set("X-Fusion-Via", "gateway")
		rec.Header().Set("Server", "fusion-gateway/"+s.version)

		// Per-request: inject fresh config snapshot, then run cached chain
		snap := config.GetSnapshot()
		snapMiddleware := middleware.ConfigSnapshot(snap)

		// #755 correlation plane: opt-in only. Disabled = byte-identical
		// proxy behavior (no header echo, no record, no schema touch). The
		// id comes from the client's X-Fusion-Correlation-Id when present,
		// else the gateway mints one; it is echoed so the caller can join
		// its outcome labels to these transport-side rows. Restricted to
		// the /v1/ proxy plane; high-frequency polls stay excluded.
		corrOn := s.correlation != nil && snap.Config.Correlation.Enabled &&
			strings.HasPrefix(r.URL.Path, "/v1/") && !isLogSkippedPoll(r)
		corrID := ""
		if corrOn {
			corrID = correlation.ResolveID(r.Header.Get(correlation.HeaderName))
			rec.Header().Set(correlation.HeaderName, corrID)
			// #765: stamp the usage row so tenant spend per task is queryable
			// by joining fg_request_logs to fg_correlation_logs.
			entry.CorrelationID = corrID
		}

		// Plan §4.2: body capture (request TeeReader + response mirror) when
		// persistence is on. crw is nil when off — the ServeHTTP call below
		// keeps passing rec, zero behavior change.
		var crw *middleware.CaptureResponseWriter
		if s.persistSink != nil && snap.Config.Persistence.Enabled {
			crw, r = middleware.InstallCapture(rec, r,
				snap.Config.Persistence.Capture.MaxBodyBytes,
				snap.Config.Persistence.Capture.RequestBody)
		} else if s.persistSink == nil && snap.Config.Persistence.Enabled {
			// #344: persistence was flipped on via hot-reload but the sink is
			// built once at startup — logs are silently NOT persisted until a
			// restart. Warn once per process instead of failing silently.
			s.warnPersistNoSinkOnce()
		}

        var acceptedTask taskContext
        authenticatedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            admittedReq, tc, ok := admitTaskIdentity(w, r, snap.Config.Correlation.TrustedTaskKeys)
            if ok {
                acceptedTask = tc
                handler(w, admittedReq)
            }
        })
        var final http.Handler = snapMiddleware(chain(authenticatedHandler))
		// Traffic record/replay (fusion-autotest#117 Phase 2). Env-gated,
		// lazy-init once; nil = off = zero behavior change. Record mode is
		// observational; replay mode is test-only and short-circuits upstream
		// calls (documented hazard: bypasses auth — never enable in prod).
		s.trafficOnce.Do(func() {
			sess, err := trafficx.FromEnv()
			if err != nil {
				slog.Error("traffic session init failed — layer off", "error", err)
			}
			s.trafficSession = sess
		})
		if s.trafficSession != nil {
			final = s.trafficSession.Middleware(final)
		}

		// R2 (audit): a panic in any handler/middleware escaped withMiddleware
		// with no recovery — Go's net/http top-level recover closed the
		// connection (no 500 body, no log) so the operator saw a silent drop
		// and the goroutine's panic stack was lost. Catch it here at the
		// middleware boundary: log the stack + path, write a 500 so the client
		// gets a body, and let the recorder still capture the status for the
		// request log. Keeps the process alive (net/http would too) but makes
		// the failure loud and observable.
		defer func() {
			if rv := recover(); rv != nil {
				slog.Error("handler panic recovered",
					"path", r.URL.Path,
					"method", r.Method,
					"panic", rv,
					"stack", string(debug.Stack()))
				if !rec.Written() {
					http.Error(rec, `{"error":{"message":"internal server error"}}`, http.StatusInternalServerError)
				}
			}
		}()
		if crw != nil {
			final.ServeHTTP(crw, r)
		} else {
			final.ServeHTTP(rec, r)
		}

		// #689: ops events cover ALL requests, including the high-frequency
		// polls that skip the request log below. Fire-and-forget — Emit never
		// blocks (drop-on-backpressure), so the response path cannot regress.
		s.emitOpsEvents(r, entry, rec.StatusCode, start)

		// #351: skip logging for high-frequency poll endpoints so they do not
		// flood the ring / fg_request_logs with blank rows.
		if isLogSkippedPoll(r) {
			s.releaseIdentityLease(r.Context(), entry)
			return
		}
		keyCfg := middleware.GetAuthKeyConfig(r.Context())
		keyName := "anonymous"
		if keyCfg != nil && keyCfg.Name != "" {
			keyName = keyCfg.Name
		}
		entry.StatusCode = rec.StatusCode
		middleware.FinalizeAndAppendLog(entry, s.store, start, keyName)
		// #755: metadata-only correlation row. Written after finalize so
		// latency/success are final; Append is async and never blocks the
		// response path (PG impl drops on a full queue).
		if corrOn {
			tenant := entry.APIKeyName
			if tenant == "" {
				tenant = keyName
			}
			corrRec := correlation.Record{
				CorrelationID: corrID,
				Timestamp:     start,
				Model:         entry.Model,
				Backend:       entry.ChannelName,
				RouteReason:   entry.RouteReason,
				RequestType:   entry.RequestType,
				Tenant:        tenant,
				StatusCode:    rec.StatusCode,
				Success:       entry.IsSuccess,
				LatencyMS:     entry.Latency * 1000,
				TTFTMS:        entry.TTFT,
				InputTokens:   entry.InputTokens,
				OutputTokens:  entry.OutputTokens,
				TotalTokens:   entry.TotalTokens,
				CachedTokens:  entry.CachedTokens,
				TraceID:       entry.TraceID,
				// #800: the routing receipt stamped at the Decide call
				// sites (metadata-only marshaled JSON).
				RouteReceipt: entry.RouteReceipt,
			}
			// #790: stamp task context only for trusted callers — the key
			// name on the entry is the gateway-authoritative identity.
			if tc := acceptedTask; tc.WorkItemID != "" {
				corrRec.WorkItemID = tc.WorkItemID
				corrRec.AttemptID = tc.AttemptID
				corrRec.Arm = tc.Arm
				corrRec.IdempotencyKey = tc.IdempotencyKey
			}
			s.correlation.Append(corrRec)
		}
		// #514: account real usage against the identity-keyed daily quota
		// after finalize (entry carries the metering key stamped by the gate).
		// #633: deduct the request's real token count from the key's prepaid
		// balance (bucket users only — ledger entries are the opt-in).
        if !entry.SettlementSkipped {
            middleware.TryQuotaFinalize(entry, s.tryQuotaMeter)
            s.deductBilling(entry)
        }
		if s.persistSink != nil && snap.Config.Persistence.Enabled {
			s.enqueuePersistEntry(entry, r, rec, snap.Config.Persistence, start)
		}
		// #157: release the identity lease + report usage at request end. The
		// lease was acquired by IdentityAuth (AuthorizeAndAcquire) and stamped
		// into ctx as *IdentityLease. Both calls are async + best-effort on
		// the identity.Client side (fresh ctx, fire-and-forget goroutine) so
		// they never block the response path or fail the request if identity
		// is slow/unreachable. No-op when no lease (identity disabled or the
		// request was admin/master/failed-local-auth). ReportUsage carries
		// the token counts the handler stamped on the request log entry.
		s.releaseIdentityLease(r.Context(), entry)
	}
}

// emitOpsEvents (#689, flywheel Loop A): request-level ops emission from the
// access path. One http_request event per request; 5xx and 429 additionally
// emit http_error with a stable status+route signature feeding the
// mined_issues clustering (flywheel §5). The route collapses id-like path
// segments to a template and query strings are dropped — raw paths are NEVER
// stored (issue desensitization requirement). tenant_hash is the sha256
// prefix of the identity lease tenant when authenticated. Emission is
// fire-and-forget: Emit never blocks (drop-on-backpressure), so gateway
// latency cannot regress.
func (s *Server) emitOpsEvents(r *http.Request, entry *store.RequestLog, status int, start time.Time) {
	if s.opsEmitter == nil {
		return
	}
	route := ops.RouteTemplate(r.URL.Path)
	tenantHash := ""
	if lease := middleware.IdentityLeaseFromContext(r.Context()); lease != nil && lease.TenantID != "" {
		tenantHash = ops.TenantHash(lease.TenantID)
	}
	latencyMS := int(time.Since(start).Milliseconds())
	statusStr := strconv.Itoa(status)
	s.opsEmitter.Emit(ops.Event{
		Source:     "gateway",
		TenantHash: tenantHash,
		EventType:  "http_request",
		LatencyMS:  latencyMS,
		Status:     statusStr,
		Payload:    map[string]any{"route": route, "method": r.Method},
	})
	if status >= 500 || status == http.StatusTooManyRequests {
		s.opsEmitter.Emit(ops.Event{
			Source:     "gateway",
			TenantHash: tenantHash,
			EventType:  "http_error",
			LatencyMS:  latencyMS,
			Status:     statusStr,
			Payload: map[string]any{
				"route":     route,
				"method":    r.Method,
				"signature": ops.ErrorSignature(status, route),
			},
		})
	}
}

// releaseIdentityLease finalizes the per-request identity lease acquired in
// IdentityAuth. ReleaseLease frees the concurrency slot; ReportUsage meters
// token consumption into identity's quota counters. Both are async/best-effort
// on the client (goroutine + fresh ctx) so a slow/unreachable identity never
// blocks the already-sent response or fails the request. No-op when no lease
// was acquired (identity disabled, admin/master request, or local-auth denial
// that rejected before AuthorizeAndAcquire). Status mapping: 2xx/3xx →
// SUCCESS, client cancel → CANCELED, else FAILED.
func (s *Server) releaseIdentityLease(ctx context.Context, entry *store.RequestLog) {
	if s.identityClient == nil {
		return
	}
	// #630: read the lease off the entry, not the request ctx — IdentityAuth
	// stamps it into its DERIVED ctx, which this outer defer can never see
	// (context propagation is inward-only). The ctx value still feeds the
	// in-handler paths (adapter lease signals); the entry is the end-of-
	// request channel, same pattern as TryQuotaSub.
	lease := middleware.IdentityLeaseFromContext(ctx)
	leaseID := entry.IdentityLeaseID
	tenantID := entry.IdentityTenantID
	if leaseID == "" {
		if lease == nil || lease.LeaseID == "" {
			return
		}
		leaseID = lease.LeaseID
		tenantID = lease.TenantID
	}
	status := identityStatusFor(entry)
	reason := "stream-end"
	if status == pb.InferenceStatus_CANCELED {
		reason = "client-cancel"
	} else if status == pb.InferenceStatus_FAILED {
		reason = "inference-failed"
	}
	s.identityClient.ReleaseLease(leaseID, tenantID, reason)
    if entry.SettlementSkipped {
        return
    }
	s.identityClient.ReportUsage(identity.UsageReport{
		LeaseID:          leaseID,
		TenantID:         tenantID,
		ModelName:        entry.Model,
		PromptTokens:     int32(entry.InputTokens),
		CompletionTokens: int32(entry.OutputTokens),
		ExecutionTimeMS:  int64(entry.Latency * 1000),
		Status:           status,
	})
	slog.Debug("identity lease released",
		"lease_id", leaseID, "tenant", tenantID,
		"status", status, "input", entry.InputTokens, "output", entry.OutputTokens)
}

// identityStatusFor (GW-003) maps a finalized request log entry to the
// identity-plane inference status. The committed HTTP status alone cannot
// express stream ends (SSE sends 200 before streaming), so a handler-stamped
// non-clean terminal outcome drives the mapping: canceled streams report
// CANCELED, other non-clean outcomes and failed statuses report FAILED, and
// only a clean 2xx/3xx row reports SUCCESS.
func identityStatusFor(entry *store.RequestLog) pb.InferenceStatus {
	if entry.TerminalOutcome == "client_canceled" || entry.StatusCode == 499 {
		return pb.InferenceStatus_CANCELED
	}
	if entry.IsSuccess && entry.StatusCode >= 200 && entry.StatusCode < 400 {
		return pb.InferenceStatus_SUCCESS
	}
	return pb.InferenceStatus_FAILED
}

// buildMiddlewareChain constructs the static middleware chain (everything except ConfigSnapshot)
func (s *Server) buildMiddlewareChain() {
	chain := []func(http.Handler) http.Handler{
		middleware.StripUntrustedTenantHeaders,
		middleware.RequestID,
		observability.HTTPMiddleware,
		middleware.CORS(&s.cfg.Config.CORS),
		// #327: when auth.accept_backend_keys is on, also accept a local
		// backend's api_key (e.g. fusion-mlx fg-admin-key) as a full-access
		// credential. Built per-chain (rebuilt on reload) so backend key
		// changes take effect without a restart.
		middleware.APIKeyAuthWithPAT(&s.cfg.Config.Auth, s.store, s.exchangeVerifier(), s.patResolver(), s.backendKeyMatcher()),
		// #157: identity gRPC control-plane sits AFTER local key auth (needs
		// the resolved plaintext key in p.KeyConfig.Key) and BEFORE RBAC so
		// the identity-derived tenant is authoritative for downstream role
		// checks. No-op pass-through when identityClient is nil (disabled).
		middleware.IdentityAuth(s.identityClient, &s.cfg.Config.Identity),
		s.oidcAuth.Middleware(&s.cfg.Config.Auth),
		middleware.RBACAuth(&s.cfg.Config.RBAC, &s.cfg.Config.Team),
		// #262 K2: scope enforcement for user-issued keys — runs after key
		// resolution so p.KeyConfig.Scopes is populated; no-op for master,
		// admin-JWT, legacy config keys (empty scopes), and non-inference
		// paths (inferenceModule == "").
		middleware.ScopeEnforce(),
		middleware.PromptInjectionMiddleware(s.cfg.Config.PromptInjection),
		middleware.BudgetBlock(s.store),
		middleware.RateLimit(&s.cfg.Config.Routing.RateLimit, s.rateLimiter, s.estimateRequestTokens),
		// #514: identity-keyed daily token quota gate (cloud-try Phase 1).
		// Last in the chain: the metering key is the fusion-identity JWT sub,
		// checked only after the request is fully authenticated + scoped.
		// No-op when try_quota.enabled=false.
		middleware.TryQuota(s.tryQuotaConfigSource, s.tryQuotaMeter, s.estimateRequestTokens),
		// #633: prepaid-bucket balance gate — last admission check, after
		// auth/budget/rate-limit. Pass-through unless billing.enabled and the
		// key carries a ledger entry.
		s.billingGate(),
	}
	// #619: with the gate on and no master key configured, the ONLY exempt
	// path is gone — identity-less callers ride the static-key metering
	// fallback ("key:<name>"). That is a coherent state, but an empty master
	// key is also how a misconfigured deployment looks; make it loud so the
	// operator can tell which one they are in.
	if s.cfg.Config.TryQuota.Enabled && s.cfg.Config.Auth.MasterKey == "" {
		slog.Warn("try_quota.enabled with an EMPTY auth.master_key: identity-less callers meter under their static key name (key:<name>); set auth.master_key (or FUSION_ADMIN_KEY) if a master exemption is intended",
			"try_quota_enabled", true)
	}

	s.middlewareChainMu.Lock()
	var combined func(http.Handler) http.Handler
	for i := len(chain) - 1; i >= 0; i-- {
		if combined == nil {
			combined = chain[i]
		} else {
			prev := combined
			mw := chain[i]
			combined = func(next http.Handler) http.Handler {
				return mw(prev(next))
			}
		}
	}
	if combined == nil {
		combined = func(next http.Handler) http.Handler { return next }
	}
	s.middlewareChain = combined
	s.middlewareChainMu.Unlock()
}

// RebuildMiddlewareChain rebuilds the middleware chain on config reload
func (s *Server) RebuildMiddlewareChain(newCfg *config.ConfigSnapshot) {
	if s.harness != nil {
		if err := s.harness.Configure(newCfg.Config.Routing.Harness); err != nil {
			slog.Error("harness hooks reload failed", "error", err, "config_version", newCfg.Version)
		}
	}
	// Issue #541: a reload that disables overflow (or zeroes the cooldown)
	// must drop the stale in-memory cooldown window — the gate already
	// checks Enabled, but arming is self-perpetuating while local fails, so
	// without the reset a disabled overflow keeps diverting traffic and the
	// stale window resurrects it on a later re-enable. Log the effective
	// policy either way so the operator can see what reload actually set.
	ov := newCfg.Config.Routing.Fallback.Overflow
	if !ov.Enabled || ov.Cooldown <= 0 {
		s.overflow.clearCooldown()
	}
	slog.Info("overflow policy after reload", "enabled", ov.Enabled, "cooldown", ov.Cooldown.String(), "cost_ceiling", ov.CostCeiling, "config_version", newCfg.Version)
	// cfgMu: the pointer swap must not race background reaper goroutines that
	// read s.cfg on their own lifecycle.Worker (race detector: server.go:937
	// write vs agent_tasks.go:91 read). Take the write lock for the swap, then
	// rebuild the middleware chain under the existing middlewareChainMu.
	s.cfgMu.Lock()
	s.cfg = newCfg
	// G4: the guardrail chain (and the legacy PII middleware it replaces)
	// were built once at startup — a reload that added/changed guardrails
	// or pii config silently kept the old chain (live-verified on v0.9.136:
	// a deny link added via reload never fired). Both are pure in-process
	// recomputes; rebuild under cfgMu so request readers of the fields are
	// race-free. Log the effective policy either way.
	s.piiMiddleware = middleware.NewPIIMiddleware(newCfg.Config.PII)
	s.guardrailChain = middleware.NewGuardrailChain(newCfg.Config.Guardrails, newCfg.Config.PII)
	links := s.guardrailChain.Len()
	piiEnabled := newCfg.Config.PII.Enabled
	s.cfgMu.Unlock()
	slog.Info("guardrail policy after reload", "links", links, "pii_enabled", piiEnabled, "config_version", newCfg.Version)
	// G1: cloud_routing (strategy/weights/cooldown) was read from the copy
	// captured at startup — reload never reached the strategy and the old
	// settings silently stayed live. Push the new snapshot on every reload.
	if s.cloudStrategy != nil {
		s.cloudStrategy.UpdateConfig(newCfg.Config.CloudRouting)
	}
	// G3: a reload that changes try_quota.reset_window must reach the store
	// (the gate reads only per-request settings, not the store's bucket key).
	if s.tryQuotaMeter != nil {
		s.tryQuotaMeter.SetWindow(newCfg.Config.TryQuota.ResetWindow)
	}
	// #720 (G1 parity): the rollout tap was boot-time only — a reload that
	// flipped enabled/tenants/content_mode/sink_path silently kept the old
	// plane. UpdateConfig swaps decision inputs under the tap mutex and
	// rebuilds the sink only on a path change; a reload-disable denies at
	// Allows() without tearing down the writer mid-flight.
	if s.rolloutTap != nil {
		rt := newCfg.Config.RolloutTap
		s.rolloutTap.UpdateConfig(rollout.TapConfig{
			Enabled:     rt.Enabled,
			ContentMode: rt.ContentMode,
			Tenants:     rt.Tenants,
			SinkPath:    rt.SinkPath,
			MaxQueue:    rt.MaxQueue,
		})
		slog.Info("rollout tap after reload (#720)", "enabled", rt.Enabled,
			"content_mode", rt.ContentMode, "sink_path", rt.SinkPath,
			"tenants", len(rt.Tenants), "config_version", newCfg.Version)
	}
	// #157/#630: rebuild the identity control-plane client BEFORE
	// buildMiddlewareChain — the chain captures the client pointer at build
	// time, so swapping after the build left the fresh chain holding the OLD
	// client while its channel was then closed inline: every new request
	// after a reload failed with "grpc: the client connection is closing".
	// A disable (endpoint empty) → new client is nil → IdentityAuth
	// pass-through.
	oldIdentityClient := s.identityClient
	s.identityClient = identity.NewClient(
		newCfg.Config.Identity.Endpoint,
		newCfg.Config.Identity.DeadlineMS,
		newCfg.Config.Identity.KeepAliveSec,
		newCfg.Config.Identity.BreakerThreshold,
		newCfg.Config.Identity.BreakerOpenSec,
		newCfg.Config.Identity.FallbackToLocal,
		newCfg.Config.Identity.ServiceTokenFile,
	)
	s.buildMiddlewareChain()
	// #129 Gap 3: propagate managed-MCP tool allowlist changes on hot-reload
	// so toggling mcp.managed_tool_allowlist takes effect without a restart.
	// No-op when MCP disabled (mcpHandler nil). Empty list = unrestricted.
	if s.mcpHandler != nil {
		s.mcpHandler.SetManagedToolAllowlist(newCfg.Config.MCP.ManagedToolAllowlist)
	}
	// #151: rebuild the managed-settings signer on reload so an Ed25519 key
	// rotation (private_key change) takes effect without a restart. The routes
	// are registered once in New; a disable-after-enable keeps the routes
	// registered but the handlers return 503 (signer nil) — matches the
	// browser/mcp toggle behavior documented on browserHandler. A nil signer
	// is the disabled state.
	s.managedSettingsSigner = newManagedSettingsSigner(newCfg.Config.ManagedSettings)
	// #630: in-flight requests hold middleware closures over the OLD client —
	// closing its channel inline made those requests fail mid-flight. Close
	// it after a grace window instead (long enough for any in-flight RPC to
	// drain; new requests already see the new client).
	if oldIdentityClient != nil && oldIdentityClient != s.identityClient {
		delay := time.Duration(identityReloadGraceCloseDelay.Load())
		safego.Go("identity.graceClose", func() {
			time.Sleep(delay)
			_ = oldIdentityClient.Close()
			slog.Info("identity client from pre-reload chain closed after grace window",
				"grace_ms", delay.Milliseconds())
		})
	}
	slog.Info("middleware chain rebuilt on config reload")
}

// identityReloadGraceCloseDelay is how long a replaced identity gRPC client's
// channel stays open after a reload swap (#630). Atomic so tests can shrink
// it without racing the grace-close goroutine.
var identityReloadGraceCloseDelay atomic.Int64

func init() { identityReloadGraceCloseDelay.Store(int64(60 * time.Second)) }

// estimateRequestTokens approximates the prompt token count for the TPM rate
// limiter (audit A4: the middleware was wired with a nil estimator, so
// per-key TPM limits never fired). The body is fully buffered and restored —
// the same peek+restore pattern as the identity model peek — and counted by
// the tokenizer engine's whitespace heuristic. Called only for keys with
// tpm > 0 (gated in the middleware), so normal traffic pays nothing.
func (s *Server) estimateRequestTokens(r *http.Request) int {
	if r.Body == nil || s.tokEngine == nil {
		return 0
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		// Restore what was read so the downstream error path still sees a
		// readable body.
		r.Body = io.NopCloser(bytes.NewReader(body))
		middleware.MarkRequestBodyCaptured(r.Context())
		slog.Debug("rate limit: token estimation read failed", "error", err)
		return 0
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	middleware.MarkRequestBodyCaptured(r.Context())
	if len(body) == 0 {
		return 0
	}
	n, err := s.tokEngine.CountTokens(r.Context(), string(body))
	if err != nil {
		return 0
	}
	return n
}

// tryQuotaConfigSource resolves the live try_quota config from the current
// snapshot (hot-reload safe — the chain closure reads config per request).
// The rs256 identity URL falls back web_shell.identity_url →
// auth_portal.identity_url → the middleware default (:11470), matching the
// #517 shell-SSO resolution order. #514/#524.
func (s *Server) tryQuotaConfigSource() middleware.TryQuotaSettings {
	snap := s.snapshot()
	if snap == nil {
		return middleware.TryQuotaSettings{}
	}
	tq := snap.Config.TryQuota
	identityURL := tq.IdentityURL
	if identityURL == "" {
		identityURL = snap.Config.Shell.IdentityURL
	}
	if identityURL == "" {
		identityURL = snap.Config.AuthPortal.IdentityURL
	}
	return middleware.TryQuotaSettings{
		Enabled:          tq.Enabled,
		Budget:           tq.DailyTokenBudget,
		Algorithm:        tq.JwtAlgorithm,
		Secret:           tq.JWTSecret,
		IdentityURL:      identityURL,
		EstimateFallback: tq.EstimateFallback,
		ResetWindow:      tq.ResetWindow,
		SoftLimitPercent: tq.SoftLimitPercent,
		AlertWebhook:     tq.AlertWebhook,
		GuestSecret:      tq.GuestSecret,
		GuestBudget:      tq.GuestBudget,
		SubBudgets:       tq.SubBudgets,
		EmitEvent:        s.recordGovernanceEvent,
	}
}

// patResolver builds the #779 identity PAT resolver from the config the
// middleware chain is being built against. Nil unless token_economy.enabled
// (fail-closed: no fmk_ credential resolves when the plane is off).
func (s *Server) patResolver() middleware.PATResolver {
	te := s.cfg.Config.TokenEconomy
	if !te.Enabled {
		return nil
	}
	slog.Info("token economy PAT plane enabled", "identity_url", te.IdentityURL, "commerce_url", te.CommerceURL)
	return middleware.NewIdentityPATResolver(te)
}

// snapshot returns the current config snapshot under cfgMu.RLock. Background
// goroutines (reapers) use this instead of a bare s.cfg read so the reload
// pointer swap cannot race them.
func (s *Server) snapshot() *config.ConfigSnapshot {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg
}

// shortSecretFingerprint is the short non-secret credential fingerprint used
// by the #625 deny logs (same shape as config.secretFingerprint).
func shortSecretFingerprint(v string) string {
	sum := sha256.Sum256([]byte(v))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

// withMasterKey wraps handler to require master_key authentication
func (s *Server) withMasterKey(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		masterKey := s.cfg.Config.Auth.MasterKey
		if masterKey == "" {
			slog.Warn("master_key not configured, denying access to protected endpoint", "path", r.URL.Path)
			http.Error(w, `{"error":{"message":"Unauthorized","type":"auth_error"}}`, http.StatusUnauthorized)
			return
		}
		apiKey := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(apiKey), []byte(masterKey)) != 1 {
			// #625: log a short non-secret fingerprint of the presented
			// credential and point at the boot-time resolve line — the usual
			// cause of a "correct-looking" key being rejected is the env
			// override (FG_MASTER_KEY / FUSION_ADMIN_KEY beats the
			// config-file value, #611), and diffing the two fingerprints
			// makes that visible without echoing any secret.
			slog.Warn("invalid master_key for protected endpoint",
				"path", r.URL.Path, "remote", r.RemoteAddr,
				"presented_fingerprint", shortSecretFingerprint(apiKey),
				"hint", "diff against the boot log line 'auth.master_key resolved' — an env override (FG_MASTER_KEY / FUSION_ADMIN_KEY) beats the config-file value")
			http.Error(w, `{"error":{"message":"Unauthorized","type":"auth_error"}}`, http.StatusUnauthorized)
			return
		}
		handler(w, r)
	}
}

// maxAdminBodySize caps request bodies on admin/connector/oauth2 CRUD paths.
// B10: those handlers decode JSON directly off r.Body with no MaxBytesReader,
// so an authenticated key (or anonymous when auth.enabled=false) could OOM the
// gateway with an unbounded body. Admin payloads are small structured JSON
// (team/org/connector config) — 2 MiB is far beyond any legitimate request.
const maxAdminBodySize int64 = 2 << 20

// maxLegacyBodySize caps /v1/completions request bodies, matching the 10 MiB
// limit already applied to its sibling /v1/chat/completions and /v1/messages
// decode paths. B10: this legacy endpoint was the only inference path missing
// the cap.
const maxLegacyBodySize int64 = 10 << 20

// maxProxyBodySize caps request bodies on reverse-proxy paths (model-hub,
// fusion-mlx admin/fine-tune, /stats, model load/unload). E5 (audit): those
// handlers passed r.Body straight to httputil.ReverseProxy with no cap, so an
// authenticated client could stream an unbounded body into the fusion-mlx
// admin/fine-tune API → single-process OOM or admin event-loop stall, dragging
// local inference down with it. 256 MiB is far beyond any legitimate proxy
// payload (fine-tune config/dataset metadata, model serve request, stats read)
// — actual model binaries are fetched hub↔MLX directly, not through this body.
const maxProxyBodySize int64 = 256 << 20

// proxyBodyCap resolves the per-request body cap for reverse-proxy paths. E5
// (audit): a positive server.proxy_max_body_size from config overrides the
// const default; 0 falls back to the const so an omitted YAML key still caps
// the body (defense in depth — the const alone was never enforced before E5
// because the proxy paths never wrapped r.Body).
func (s *Server) proxyBodyCap() int64 {
	snap := s.snapshot()
	if snap != nil && snap.Config.Server.ProxyMaxBodySize > 0 {
		return snap.Config.Server.ProxyMaxBodySize
	}
	return maxProxyBodySize
}

// wrapProxyBody caps r.Body for a reverse-proxy forward. E5 (audit): returns
// r with the body wrapped in http.MaxBytesReader so an authenticated client
// cannot stream an unbounded body into fusion-mlx / model-hub admin APIs.
func (s *Server) wrapProxyBody(w http.ResponseWriter, r *http.Request) *http.Request {
	r.Body = http.MaxBytesReader(w, r.Body, s.proxyBodyCap())
	return r
}
