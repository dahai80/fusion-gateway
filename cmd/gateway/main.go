package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"github.com/fusion-gateway/fusion-gateway/internal/adapter"
	"github.com/fusion-gateway/fusion-gateway/internal/browser"
	"github.com/fusion-gateway/fusion-gateway/internal/cluster"
	"github.com/fusion-gateway/fusion-gateway/internal/config"
	"github.com/fusion-gateway/fusion-gateway/internal/correlation"
	"github.com/fusion-gateway/fusion-gateway/internal/filelog"
	"github.com/fusion-gateway/fusion-gateway/internal/fusevent"
	"github.com/fusion-gateway/fusion-gateway/internal/governor"
	"github.com/fusion-gateway/fusion-gateway/internal/hardware"
	"github.com/fusion-gateway/fusion-gateway/internal/interrupt"
	"github.com/fusion-gateway/fusion-gateway/internal/insights"
	"github.com/fusion-gateway/fusion-gateway/internal/lifecycle"
	"github.com/fusion-gateway/fusion-gateway/internal/media"
	"github.com/fusion-gateway/fusion-gateway/internal/observability"
	"github.com/fusion-gateway/fusion-gateway/internal/ops"
	"github.com/fusion-gateway/fusion-gateway/internal/persist/pg"
	"github.com/fusion-gateway/fusion-gateway/internal/router"
"github.com/fusion-gateway/fusion-gateway/internal/safego"
	"github.com/fusion-gateway/fusion-gateway/internal/server"
	"github.com/fusion-gateway/fusion-gateway/internal/shm"
	"github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
	"github.com/fusion-gateway/fusion-gateway/internal/usagealerts"
)

// R4 (audit): build-time version stamping. Defaults let a plain `go build` run
// (version="dev"); the release workflow injects real values via ldflags:
//
//	-ldflags "-X main.version=v0.8.46 -X main.commit=$(git rev-parse --short HEAD)"
//
// Surfaced on /v1/status via server.SetVersion so the running binary reports
// what it is, not just config_version.
var (
	version = "dev"
	commit  = "unknown"
)

type persistenceStatsReader interface {
	Stats() (int64, int64, int64)
}

type sinkPersistenceStats struct {
	readStats func() (int64, int64, int64)
}

func newSinkPersistenceStats(sink *pg.Sink) sinkPersistenceStats {
	if sink == nil {
		return sinkPersistenceStats{}
	}
	return sinkPersistenceStats{readStats: sink.Stats}
}

func (a sinkPersistenceStats) SnapshotPersistence() insights.PersistenceSnapshot {
	if a.readStats == nil {
		return insights.PersistenceSnapshot{}
	}
	enqueued, written, dropped := a.readStats()
	return insights.PersistenceSnapshot{Enqueued: enqueued, Written: written, Dropped: dropped}
}

// versionString (#582) is the one canonical binary identity string, used by
// the --version flag and the startup log line. Deploy scripts assert it
// against the artifact they just built so a path mismatch (bin/gateway vs
// ./fusion-gateway) can never again silently serve a stale binary.
func versionString(v, c string) string {
	return "fusion-gateway " + v + " (commit " + c + ")"
}

// safeGo launches a goroutine with panic recovery to prevent process crash
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Error("goroutine panic recovered",
					"goroutine", name,
					"panic", r,
					"stack", string(debug.Stack()),
				)
			}
		}()
		fn()
	}()
}

// cacheCounterSources projects the server's live caches into #421 sampler
// sources. A disabled cache yields a nil snapshot and is skipped per tick.
func cacheCounterSources(srv *server.Server) []func() *pg.CacheCounterSnapshot {
	return []func() *pg.CacheCounterSnapshot{
		func() *pg.CacheCounterSnapshot {
			hits, misses, size := srv.Cache().Stats()
			return &pg.CacheCounterSnapshot{Name: "response", Hits: hits, Misses: misses, Size: int64(size)}
		},
		func() *pg.CacheCounterSnapshot {
			hits, misses, size := srv.SemanticCache().Stats()
			return &pg.CacheCounterSnapshot{Name: "semantic", Hits: hits, Misses: misses, Size: int64(size)}
		},
	}
}

// defaultShutdownDrainTimeout is the historical hardcoded drain window, kept
// as the fallback when server.graceful_shutdown_timeout is unset or <= 0.
const defaultShutdownDrainTimeout = 30 * time.Second

// shutdownDrainTimeout maps the configured graceful_shutdown_timeout (seconds)
// to the HTTP drain window. Long streaming requests (agent/LLM clients) need a
// window they can actually finish in; anything non-positive keeps the default
// so a zeroed config can never drain for 0s and drop every in-flight stream.
func shutdownDrainTimeout(configuredSeconds int) time.Duration {
	if configuredSeconds <= 0 {
		return defaultShutdownDrainTimeout
	}
	return time.Duration(configuredSeconds) * time.Second
}

// mergedPricingTable (#765) flattens pricing.model_pricing + pricing.overrides
// into the single longest-prefix table the insights aggregations consume.
// An override key colliding with a base key replaces it; distinct keys keep
// the longest-prefix rule across both maps.
func mergedPricingTable(p config.PricingConfig) map[string]config.ModelPrice {
	if len(p.Overrides) == 0 {
		return p.ModelPricing
	}
	merged := make(map[string]config.ModelPrice, len(p.ModelPricing)+len(p.Overrides))
	for k, v := range p.ModelPricing {
		merged[k] = v
	}
	for k, v := range p.Overrides {
		merged[k] = v
	}
	slog.Info("pricing overrides applied", "overrides", len(p.Overrides), "total", len(merged))
	return merged
}

func insightsSLOConfig(cfg config.SLOConfig) insights.SLOConfig {
	convert := func(threshold *config.SLOThreshold) *insights.SLOThreshold {
		if threshold == nil {
			return nil
		}
		return &insights.SLOThreshold{TargetMS: threshold.TargetMS, AttainmentPct: threshold.AttainmentPct, Streaming: threshold.Streaming}
	}
	return insights.SLOConfig{TTFT: convert(cfg.TTFT), TPOT: convert(cfg.TPOT), EndToEnd: convert(cfg.EndToEnd)}
}

// supervisorActive reports whether fusion-supervisor (fusion-sv) owns the
// service lifecycle. When active, it starts fusion-mlx in its core layer on
// `fusion-sv up` and is authoritative for stop on `fusion-sv down`. Gateway's
// own auto_start for fusion-mlx is then redundant and risks fighting the
// supervisor (premature stop while the gateway still routes, or the supervisor
// flagging mlx down and restarting it mid-request). Detection is explicit so
// the handoff is not left to the supervisor's probe-first heuristic:
//   - FUSION_SV_ACTIVE=1 env (set by the supervisor or operator), OR
//   - the supervisor UDS socket exists (probe-first guard is not a
//     coordination protocol — a present socket is a strong signal the daemon is
//     running). Issue #141.
//
// supervisorSocketPath is a package var (not a const) so tests can point it
// at a throwaway path instead of touching the real /tmp/fusion-sv.sock.
var supervisorSocketPath = "/tmp/fusion-sv.sock"

func supervisorActive() bool {
	if v := os.Getenv("FUSION_SV_ACTIVE"); v == "1" {
		return true
	}
	if _, err := os.Stat(supervisorSocketPath); err == nil {
		return true
	}
	return false
}

// autoStartLocal launches the local inference backend and waits for it to
// become healthy. Returns started=true only when gateway actually launched the
// backend (so autoStopLocal can skip a stop it does not own). When the
// supervisor is active (#141), auto_start is skipped — the supervisor owns the
// fusion-mlx lifecycle and will start it in the core layer.
// #212: a backend that is ALREADY healthy at startup was started by someone
// else (operator, predecessor gateway, supervisor) — this gateway does not own
// it and returns false, so its shutdown never stops the engine. The prior
// behavior launched the command unconditionally (start.sh no-ops on a running
// engine) and claimed ownership, so a rolling restart's OLD instance tore the
// engine down right after the NEW instance's startup probe had seen it
// healthy — gateway up, local engine down.
func autoStartLocal(cfg *config.AutoStartConfig) bool {
	if cfg == nil || !cfg.Enabled || cfg.Command == "" {
		slog.Info("auto_start disabled or not configured")
		return false
	}
	if supervisorActive() {
		slog.Info("auto_start: skipped — fusion-supervisor is active and owns the fusion-mlx lifecycle (#141); gateway auto_start is a standalone fallback for non-supervisor environments")
		return false
	}
	if cfg.WaitURL != "" && waitURLHealthy(cfg.WaitURL) {
		slog.Info("auto_start: local backend already healthy — not gateway-owned, no stop on shutdown (#212)", "url", cfg.WaitURL)
		return false
	}
	slog.Info("auto_start: launching local backend", "command", cfg.Command)
	shell := exec.Command("sh", "-c", cfg.Command)
	shell.Stdout = os.Stdout
	shell.Stderr = os.Stderr
	if err := shell.Start(); err != nil {
		slog.Error("auto_start: failed to launch command", "error", err)
		return false
	}
	slog.Info("auto_start: process started", "pid", shell.Process.Pid)

	if cfg.WaitURL == "" {
		return true
	}
	waitSecs := cfg.WaitSecs
	if waitSecs <= 0 {
		waitSecs = 120
	}
	deadline := time.Now().Add(time.Duration(waitSecs) * time.Second)
	client := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		resp, err := client.Get(cfg.WaitURL)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 500 {
				slog.Info("auto_start: local backend is healthy", "url", cfg.WaitURL)
				return true
			}
		}
		slog.Info("auto_start: waiting for local backend", "url", cfg.WaitURL)
		time.Sleep(2 * time.Second)
	}
	slog.Warn("auto_start: timed out waiting for local backend", "url", cfg.WaitURL, "wait_secs", waitSecs)
	return true
}

// waitURLHealthy probes a backend health URL once: non-5xx within 2s counts
// as healthy (same semantics as the auto_start poll loop).
func waitURLHealthy(url string) bool {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode < 500
}

// autoStopLocal stops the local inference backend on shutdown. onlyStarted
// must be the value autoStartLocal returned: gateway stops the backend ONLY
// when it started it. When the supervisor is active (#141) it owns the stop —
// gateway must not tear down fusion-mlx out from under the supervisor.
func autoStopLocal(cfg *config.AutoStartConfig, onlyStarted bool) {
	if cfg == nil || !cfg.Enabled || cfg.StopCmd == "" || !onlyStarted {
		return
	}
	if supervisorActive() {
		slog.Info("auto_start: skipping stop — fusion-supervisor is active and owns the fusion-mlx lifecycle (#141)")
		return
	}
	slog.Info("auto_start: stopping local backend", "command", cfg.StopCmd)
	shell := exec.Command("sh", "-c", cfg.StopCmd)
	shell.Stdout = os.Stdout
	shell.Stderr = os.Stderr
	if err := shell.Run(); err != nil {
		slog.Error("auto_start: failed to stop local backend", "error", err)
	}
}

// wireIntentClassifier wires the D4 fusion-router-light intent classifier
// (issue #22) into the router engine when enabled. When disabled or when the
// config is incomplete (no base model), it installs NoopClassifier so the
// semantic layer is a no-op and the P0-P7 rule chain decides routing unchanged.
func wireIntentClassifier(e *router.Engine, cfg config.IntentClassifierConfig) {
	if !cfg.Enabled {
		e.SetIntentClassifier(router.NoopClassifier{})
		slog.Info("intent classifier disabled, using noop")
		return
	}
	classifierType := cfg.Type
	if classifierType == "" {
		classifierType = "router_light"
	}
	switch classifierType {
	case "laya":
		laya := router.NewLayaClassifier(cfg)
		rl := router.NewRouterLightClassifier(cfg)
		if rl != nil {
			laya.SetFallback(rl)
		}
		e.SetIntentClassifier(laya)
		slog.Info("laya intent classifier wired",
			"endpoint", cfg.Endpoint,
			"fallback", rl != nil,
			"min_confidence", cfg.MinConfidence,
		)
	case "router_light", "":
		c := router.NewRouterLightClassifier(cfg)
		if c == nil {
			e.SetIntentClassifier(router.NoopClassifier{})
			slog.Warn("intent classifier enabled but misconfigured, using noop")
			return
		}
		e.SetIntentClassifier(c)
		slog.Info("intent classifier wired",
			"endpoint", cfg.Endpoint,
			"base_model", cfg.BaseModel,
			"adapter", cfg.Adapter,
			"min_confidence", cfg.MinConfidence,
		)
	default:
		e.SetIntentClassifier(router.NoopClassifier{})
		slog.Warn("unknown intent classifier type, using noop", "type", classifierType)
	}
}

// wireHeuristicClassifier wires the in-process sub-ms heuristic intent
// classifier into the router engine when enabled (latency lever for <20ms
// gateway end-to-end overhead, replaces the sync LLM classifier on the code
// path). When disabled it installs nil so the heuristic layer is a no-op and
// routing falls through to the LLM classifier (if enabled) then the rule chain.
func wireHeuristicClassifier(e *router.Engine, cfg config.HeuristicClassifierConfig) {
	if !cfg.Enabled {
		e.SetHeuristicClassifier(nil)
		slog.Info("heuristic classifier disabled, falling through to classifier/rule chain")
		return
	}
	c := router.NewHeuristicClassifier(cfg)
	e.SetHeuristicClassifier(c)
	slog.Info("heuristic classifier wired",
		"code_adapter", cfg.CodeAdapter,
		"min_confidence", cfg.MinConfidence,
		"cache_size", cfg.CacheSize,
	)
}

// fusionMLXBackendCfg returns the BackendConfig for the fusion-mlx backend from
// a snapshot, or a zero value if none is configured/enabled. Used to build the
// LoRA AdapterIndex (Stream D) from the same base_url/api_key/socket_path the
// inference provider uses, so the index fetch rides the same transport.
func fusionMLXBackendCfg(snap *config.ConfigSnapshot) config.BackendConfig {
	if snap == nil {
		return config.BackendConfig{}
	}
	for _, bc := range snap.Config.Backends {
		if bc.Type == "fusion-mlx" && bc.Enabled {
			return bc
		}
	}
	return config.BackendConfig{}
}

// adapterIndexRefresherShim adapts *adapter.AdapterIndex (Refresh(ctx)) to the
// server.adapterIndexRefresher interface (Refresh() error) used by the inbound
// model-hub webhook receiver. The webhook triggers a refresh after responding
// 200, so no request context is propagated; a background context is fine (the
// index's own httpClient Timeout bounds the call).
type adapterIndexRefresherShim struct {
	idx *adapter.AdapterIndex
}

func (s adapterIndexRefresherShim) Refresh() error {
	return s.idx.Refresh(context.Background())
}

// acquireInstanceLock routes to the handover variant (#776) when
// FUSION_GW_HANDOVER=1: the blue-green replacement boots while the old
// process still holds the exclusive flock, so fail-fast would kill the
// replacement before it can bind. All other boots keep the strict lock.
func acquireInstanceLock(dataDir string) (func(), error) {
	if os.Getenv("FUSION_GW_HANDOVER") == "1" {
		return server.AcquireInstanceLockForHandover(dataDir)
	}
	return server.AcquireInstanceLock(dataDir)
}

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	checkConfig := flag.Bool("check-config", false, "validate the config file and exit (0 ok, 78 config-fatal)")
	showVersion := flag.Bool("version", false, "print the binary version and exit (#582: lets deploy scripts assert the running artifact)")
	flag.Parse()

	if *showVersion {
		fmt.Println(versionString(version, commit))
		return
	}

	if *checkConfig {
		// Preflight is deliberately read-only: recovery would replace the active
		// file and report the backup as a valid operator edit.
		if _, err := config.Load(*configPath); err != nil {
			slog.Error("config check failed", "path", *configPath, "error", err)
			os.Exit(config.ExitCodeConfigFatal)
		}
		fmt.Println("config OK")
		return
	}

	if err := run(*configPath); err != nil {
		if errors.Is(err, server.ErrInstanceLockHeld) {
			// #401: the loser of a boot race is an expected outcome now — a
			// manual restart overlaps fusion-supervisor's relaunch, one process
			// wins the lock and serves, this one exits without touching state.
			// Logging it as "fatal error" made every clean restart look like a
			// crash in the log the operator greps first.
			slog.Warn("gateway not started: another instance already owns the data dir (expected when fusion-supervisor relaunches mid-restart; the running instance keeps serving)",
				"error", err, "pid", os.Getpid())
		} else {
			slog.Error("fatal error", "error", err)
		}
		var cfgErr *config.ConfigFatalError
		if errors.As(err, &cfgErr) {
			// ExitCodeConfigFatal lets fusion-supervisor distinguish a
			// config-fatal start from a crash and back off instead of
			// restart-looping a process that can never come up.
			os.Exit(config.ExitCodeConfigFatal)
		}
		if errors.Is(err, server.ErrInstanceLockHeld) {
			// #401: a healthy gateway already owns this data dir and port.
			// Distinct exit code so the supervisor backs off instead of
			// treating the loser process as a crash.
			os.Exit(config.ExitCodeAlreadyRunning)
		}
		os.Exit(1)
	}
}

func run(configPath string) error {
	slog.Info("loading config", "path", configPath)

	// LoadWithRecovery self-heals a corrupt config.yaml: quarantines the
	// broken file, restores the last-good copy, keeps the gateway up.
	snap, err := config.LoadWithRecovery(configPath)
	if err != nil {
		return err
	}

	// G9: daily-rolled file logging in addition to stderr. Disabled or
	// failed setup leaves the previous logger untouched.
	if closer := filelog.Setup(snap.Config.FileLog, snap.Config.Server.LogLevel); closer != nil {
		defer closer()
	}

	slog.Info("config loaded",
		"port", snap.Config.Server.Port,
		"token_threshold", snap.Config.Routing.TokenThreshold,
		"cluster_enabled", snap.Config.Cluster.Enabled,
		"version", snap.Version,
		// #582: the first boot line must identify the BINARY, not just the
		// config — journalctl is then the fastest stale-deploy detector.
		"binary_version", version,
		"commit", commit,
	)

	// #129 Gap 1: advisory shared-port safety warn for local mode without the
	// slot wait-queue. No-op in hybrid/cloud (cloud fallback exists). Advisory
	// only — never blocks startup.
	config.WarnSharedPortSafety(&snap.Config)

	// #401: exactly one process per data dir. fusion-supervisor relaunches the
	// gateway the instant a manual stop reaps it, so a restart can overlap two
	// boots; both then write store.data_dir/shell_manifests.json through the
	// same .tmp path (rename ENOENT) and one loses the port bind. Lock before
	// any subsystem — auto_start included — does work.
	releaseLock, err := acquireInstanceLock(snap.Config.Store.DataDir)
	if err != nil {
		return err
	}
	defer releaseLock()

	// Auto-start local inference backend (fusion-mlx) if configured. #141:
	// skipped when fusion-supervisor is active (it owns the mlx lifecycle);
	// autoStarted tracks whether gateway actually launched it so the
	// matching autoStopLocal only stops what it started.
	as := snap.Config.Server.AutoStart
	if as != nil {
		slog.Info("auto_start config loaded", "enabled", as.Enabled, "command", as.Command, "wait_url", as.WaitURL)
	} else {
		slog.Warn("auto_start config is nil — not configured")
	}
	autoStarted := autoStartLocal(as)

	hwCollector := hardware.NewCollector(&snap.Config.Hardware)
	if err := hwCollector.ConfigureRouteTelemetry(snap.Config.Routing.Telemetry, "", ""); err != nil {
		return fmt.Errorf("configure routing telemetry: %w", err)
	}
	hwCtx, hwCancel := context.WithCancel(context.Background())
	defer hwCancel()
	hwCollector.Start(hwCtx)
	defer hwCollector.Stop()

	// Media data plane (osagent-optim-1226.md §4): when enabled, the gateway
	// bootstraps the anonymous fusion-shm ring and acts as epoch authority.
	// Opt-in via FUSION_MEDIA_SHM=1; the ring is created eagerly so worker
	// descriptors can be distributed over SCM_RIGHTS as soon as workers
	// connect. Library path comes from FUSION_SHM_DYLIB.
	if os.Getenv("FUSION_MEDIA_SHM") == "1" {
		slots := 32
		if v := os.Getenv("FUSION_MEDIA_SLOTS"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				slots = n
			}
		}
		stride := 8 << 20
		if v := os.Getenv("FUSION_MEDIA_STRIDE"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				stride = n
			}
		}
		mediaMgr, mediaErr := media.NewManager(media.ManagerOptions{Slots: slots, Stride: stride})
		if mediaErr != nil {
			return fmt.Errorf("configure media ring: %w", mediaErr)
		}
		if mediaErr := mediaMgr.Start(os.Getenv("FUSION_SHM_DYLIB")); mediaErr != nil {
			return fmt.Errorf("start media ring: %w", mediaErr)
		}
		defer mediaMgr.Close()
		slog.Info("media data plane enabled", "slots", slots, "stride", stride)
	}

	routerEngine := router.NewEngine(snap, hwCollector)

	// D4 semantic intent layer (issue #22): wire the real fusion-router-light
	// classifier when intent_classifier is enabled. Falls back to NoopClassifier
	// (set by NewEngine) when disabled or misconfigured.
	wireIntentClassifier(routerEngine, snap.Config.Routing.IntentClassifier)
	// Heuristic classifier (<20ms latency lever): runs before the LLM
	// classifier on every request; recognizes coding intent and dispatches to
	// LocalBackend + LoRA hot-swap. No-op when disabled (nil install).
	wireHeuristicClassifier(routerEngine, snap.Config.Routing.HeuristicClassifier)

	pool := adapter.NewPool()
	if err := pool.BuildProviders(snap); err != nil {
		return err
	}
	// #1008: one authenticated probe per keyed backend in the background —
	// a key mismatch is raised as a single loud ERROR at startup instead of
	// surfacing later as a per-refresh WARN storm. Transport errors are
	// deliberately silent (upstream may still be warming up).
	safego.Go("startup_auth_probe", func() {
		fails := adapter.ProbeBackendsAuth(context.Background(), snap.Config.Backends, 10*time.Second)
		for _, f := range fails {
			slog.Error("backend authentication failed at startup (401/403) — backend api_key does not match the upstream key",
				"backend", f.Backend,
				"status", f.Status,
				"hint", "update backends."+f.Backend+".api_key (or api_key_env) to the upstream's current key")
		}
	})
	// #750: tell the router whether any cloud backend can serve embeddings /
	// rerank, so capability-less diverts reject with 429 instead of failing
	// inside an anthropic-protocol adapter.
	routerEngine.SetCloudEmbeddingCapable(pool.EmbeddingCapable())

	tokEngine := tokenizer.NewEngine(&snap.Config.Tokenizer, "http://127.0.0.1:11434")

	// N6 (audit): stamp the build-time version onto the OTel package BEFORE
	// server.New (which calls observability.InitTracing) so the tracer
	// instrumentation version and resource service version report the real
	// binary, not the stale "0.4.0" literal. Pairs with R4's main.version.
	observability.SetVersion(version)

	// #130: cross-node browser-session scheduling subsystem. Built only when
	// browser.enabled; nil otherwise (server.New registers no routes + wires
	// nothing for a nil handler). The registry owns the capacity-poll worker
	// (lifecycle.Worker, panic-recover + join-on-stop); its lifecycle is tracked
	// separately via the browserRegistry variable and stopped in shutdown
	// order (mirrors discovery.Stop). The proxy/scheduler/handler are inert
	// without the registry's live capacity snapshots, so Start is the single
	// activation point. Static-seed nodes come from browser.nodes; dial-in
	// nodes self-register at runtime via the capacity frame.
	var browserRegistry *browser.Registry
	var browserHandler *browser.Handler
	if snap.Config.Browser.Enabled {
		browserClient := browser.NewNodeClient(
			snap.Config.Browser.DialTimeout,
			snap.Config.Browser.FrameMaxBytes,
			snap.Config.Browser.FrameTimeout,
		)
		reg, err := browser.NewRegistry(
			browserClient,
			snap.Config.Browser.PollInterval,
			snap.Config.Browser.FailureThreshold,
			snap.Config.Browser.RecoveryInterval,
			snap.Config.Browser.Nodes,
		)
		if err != nil {
			slog.Error("browser registry init failed, disabling browser subsystem", "error", err)
		} else {
			browserRegistry = reg
			sched := browser.NewScheduler(reg,
				snap.Config.Browser.GlobalMaxSessions,
				snap.Config.Browser.MinFreeMBPerSession)
			proxy := browser.NewProxy(reg, browserClient, sched)
			browserHandler = browser.NewHandler(proxy)
			// Launch the capacity poll worker. Context is cancelled on shutdown
			// via registry.Stop (lifecycle.Worker join, EI10). Started before
			// server.New so the first poll can populate snapshots before the
			// first create arrives.
			reg.Start(context.Background())
			slog.Info("browser scheduling subsystem enabled",
				"nodes", len(snap.Config.Browser.Nodes),
				"poll_interval", snap.Config.Browser.PollInterval.String(),
				"global_max_sessions", snap.Config.Browser.GlobalMaxSessions)
		}
	}

	srv := server.New(snap, hwCollector, routerEngine, pool, tokEngine, configPath, browserHandler)

    // #951: dual-layer interrupt classifier. Opt-in via interrupt.enabled;
    // default-off leaves the classify endpoint answering 404. Sessions are
    // registered by executors via registry.Put; the endpoint classifies
    // utterances and pushes deduped decisions onto them. recorder_dir is
    // passed through for per-session JSONL recording when set.
    if snap.Config.Interrupt.Enabled {
        reg := interrupt.NewRegistry()
        cls := interrupt.New(interrupt.Config{})
        srv.SetInterruptRegistry(reg, cls)
        slog.Info("interrupt classifier enabled",
            "recorder_dir", snap.Config.Interrupt.RecorderDir)
    }
	// R4 (audit): stamp build-time version/commit onto the server so /v1/status
	// reports the running binary, not just config_version.
	srv.SetVersion(version, commit)

	var persistSink *pg.Sink
	var insightsSvc *insights.Service
	var anomalyDetector *insights.Detector
	var rulesEngine *insights.RulesEngine
	var reportsWorker *insights.ReportsWorker
	// #326: usage cost alerting worker. Opt-in via usage_alerts.enabled +
	// webhook_url; reads the live store's usage aggregation each tick and
	// POSTs a breach alert to the webhook. Static at startup (a config
	// change needs a restart to re-arm thresholds).
	var usageAlertsWorker *usagealerts.Worker
	usageAlertsWorker = usagealerts.Start(context.Background(), snap.Config.UsageAlerts, srv.GetStore())

	// Plan §4.2: PostgreSQL request persistence. Opt-in via
	// persistence.enabled + DSN env; failure to connect is FATAL by design —
	// the operator asked for durable logs, and serving with silent
	// non-persistence would defeat the compliance goal (fail visibly, not
	// silently). The DSN is read from the configured env var (never the
	// config file).
	if snap.Config.Persistence.Enabled {
		dsn := os.Getenv(snap.Config.Persistence.Postgres.DsnEnv)
		if dsn == "" {
			return fmt.Errorf("persistence.enabled=true but env %s (postgres DSN) is empty",
				snap.Config.Persistence.Postgres.DsnEnv)
		}
		sink, err := pg.New(snap.Config.Persistence, dsn)
		if err != nil {
			return fmt.Errorf("persistence sink init failed: %w", err)
		}
		sink.Start(context.Background())
		srv.SetPersistSink(sink)
		persistSink = sink
		// P3 read layer: dedicated pool with a 10s statement_timeout so admin
		// analytics queries can never wedge; 503 when persistence is off.
		insightsSvc, err = insights.New(snap.Config.Persistence, dsn)
		if err != nil {
			return fmt.Errorf("insights service init failed: %w", err)
		}
		srv.SetInsightsService(insightsSvc)
		insightsSvc.SetBuildInfo(version, commit)
		insightsSvc.SetPersistenceStats(newSinkPersistenceStats(sink))
		// #564: read-time pricing for the insights aggregations, hot-reload
		// aware (557 lesson: startup-built config features need a reload path).
		insightsSvc.SetPricing(mergedPricingTable(snap.Config.Pricing))
		insightsSvc.SetSLOConfig(insightsSLOConfig(snap.Config.Insights.SLO))
		// P3b (plan §15.4): 30s hardware snapshots into fg_hw_samples, and
		// the gateway lifecycle stamp into fg_gateway_events.
		sink.StartHWSampler(context.Background(), hwCollector.Latest)
		// #421: 30s cumulative-counter snapshots of the gateway caches
		// (response + semantic) into fg_cache_stats — the Dashboard derives
		// hit rates that survive restarts from them.
		sink.StartCacheSampler(context.Background(), cacheCounterSources(srv))
		sink.RecordEvent("info", "gateway_started", map[string]any{
			"version": version, "commit": commit,
		})
		// P3b-2 (plan §15.1/§15.5): breaker trips become structured events (the
		// breaker-storm detector consumes them), the anomaly detector runs the
		// 5-minute pass, and ack/mute mutations audit through the same sink.
		routerEngine.SetEventRecorder(func(level, event string, detail map[string]any) {
			sink.RecordEvent(level, event, detail)
		})
		srv.SetEventRecorder(sink)
		anomalyDetector = insightsSvc.StartDetector(context.Background(), sink)
		// P3b-3 (plan §14.2/§15.5): hourly optimization rules pass into
		// fg_optimization_findings; apply/dismiss audit through the same sink.
		rulesEngine = insightsSvc.StartRulesEngine(context.Background(), sink)
		// P3b-3c (plan §15.3): daily 08:00 / weekly Mon 08:00 Markdown
		// reports into fg_reports + a file copy under ~/.fusion-gateway/reports/.
		reportsWorker = insightsSvc.StartReportsWorker(context.Background(), sink,
			config.ExpandPath("~/.fusion-gateway/reports"))
		slog.Info("request persistence enabled",
			"dsn_env", snap.Config.Persistence.Postgres.DsnEnv,
			"queue_capacity", snap.Config.Persistence.Queue.Capacity)
	}

	// #689 (flywheel Loop A): ops event emitter into fusion_ops.ops_events.
	// Opt-in via ops.enabled + DSN env. NOT fatal on empty DSN (analytics
	// tier, unlike persistence compliance logs) — but fail visibly: one loud
	// warning per process, then continue with emission disabled.
	var opsEmitter *ops.Emitter
	if snap.Config.Ops.Enabled {
		opsDsn := os.Getenv(snap.Config.Ops.DsnEnv)
		if opsDsn == "" {
			slog.Warn("ops.enabled=true but env is empty — ops event emission disabled",
				"dsn_env", snap.Config.Ops.DsnEnv)
		} else {
			opsEmitter = ops.New(snap.Config.Ops.MaxQueue, snap.Config.Ops.BatchSize,
				snap.Config.Ops.FlushIntervalMS, opsDsn)
			opsEmitter.Start(context.Background())
			srv.SetOpsEmitter(opsEmitter)
			slog.Info("ops event emission enabled",
				"dsn_env", snap.Config.Ops.DsnEnv,
				"max_queue", snap.Config.Ops.MaxQueue,
				"batch_size", snap.Config.Ops.BatchSize)
		}
	}
	// fusion-site#215: in-site feedback ingest shares the fusion_ops DSN
	// (ops.dsn_env). Independent of ops.enabled — feedback is a user-facing
	// write path, not analytics; without a DSN the endpoint answers 503.
	if fbDsn := os.Getenv(snap.Config.Ops.DsnEnv); fbDsn != "" {
		fbStore := server.NewFeedbackStore(fbDsn)
		srv.SetFeedbackStore(fbStore)
		slog.Info("feedback ingest enabled", "dsn_env", snap.Config.Ops.DsnEnv)
		defer fbStore.Close()
	}

	// EI10: track long-lived background workers so Server.Shutdown can Stop
	// (cancel + join) each before returning — prior safeGo-with-defer-cancel
	// pattern raced a mid-write stop. These are stopped in shutdown order below.
	var bgWorkers []*lifecycle.Worker

	// #832: routing-decision events to the fusion-event UDS bus. Opt-in via
	// routing_events.enabled + socket_path (validated at load). Fire-and-
	// forget: a full queue or unreachable socket drops + counts, routing
	// never blocks. Flushing stops with the lifecycle bgWorker shutdown.
	if snap.Config.RoutingEvents.Enabled {
		feClient := fusevent.New(snap.Config.RoutingEvents.SocketPath, snap.Config.RoutingEvents.MaxQueue)
		feClient.Start(context.Background())
		routerEngine.SetRoutingEventSink(feClient)
		bgWorkers = append(bgWorkers, feClient.Worker())
		slog.Info("routing event emission enabled",
			"socket_path", snap.Config.RoutingEvents.SocketPath,
			"max_queue", snap.Config.RoutingEvents.MaxQueue)
	}

	// #755 (flywheel correlation layer): opt-in transport-side request
	// metadata logging keyed by correlation id. Default off = no store, no
	// header echo, no schema touch. On: PG-backed when the persistence DSN
	// resolves, otherwise a bounded in-memory ring (advisory tier — never
	// fatal, unlike the persistence compliance plane).
	var correlationStore correlation.Store
	if snap.Config.Correlation.Enabled {
		dsn := os.Getenv(snap.Config.Persistence.Postgres.DsnEnv)
		if dsn != "" {
			st, err := pg.NewCorrelationStore(dsn, 1024)
			if err != nil {
				slog.Warn("correlation PG store init failed — falling back to in-memory ring",
					"error", err)
			} else {
				correlationStore = st
			}
		} else {
			slog.Warn("correlation.enabled=true without a PG DSN — using bounded in-memory ring",
				"dsn_env", snap.Config.Persistence.Postgres.DsnEnv)
		}
		if correlationStore == nil {
			correlationStore = correlation.NewMemory(snap.Config.Correlation.MaxMemoryRecords)
		}
		srv.SetCorrelationStore(correlationStore)
		// Retention purge: hourly pass deleting rows older than
		// correlation.retention_days (default 30d).
		retention := time.Duration(snap.Config.Correlation.RetentionDays) * 24 * time.Hour
		purgeWorker := lifecycle.Start(context.Background(), "correlation_purge", func(ctx context.Context) {
			ticker := time.NewTicker(time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					n, err := correlationStore.Purge(time.Now().Add(-retention))
					if err != nil {
						slog.Warn("correlation retention purge failed", "error", err)
					} else if n > 0 {
						slog.Info("correlation retention purge", "deleted", n,
							"retention_days", snap.Config.Correlation.RetentionDays)
					}
				case <-ctx.Done():
					return
				}
			}
		})
		bgWorkers = append(bgWorkers, purgeWorker)
		slog.Info("correlation layer enabled",
			"retention_days", snap.Config.Correlation.RetentionDays,
			"backend", "pg_or_memory")
	}

	stopCh := make(chan struct{})

	// Wire local provider to router
	routerEngine.SetLocalProviderAvailable(pool.GetFusionMLX() != nil)
	if mlxProvider := pool.GetFusionMLX(); mlxProvider != nil {
		routerEngine.SetLocalInFlight(mlxProvider.InFlight)
		routerEngine.SetLocalModels(mlxProvider.ModelSet)
		routerEngine.SetLocalReady(true)
		wireRouteModelReload(pool.GetFusionMLX, hwCollector)
		slog.Info("wired local provider to router engine")

		// EI10: model-set refresh is a tracked lifecycle.Worker (joined on shutdown).
		// #210: re-fetch the engine role from the pool on every tick — a config
		// reload rebuilds providers (new FusionMLXProvider or shadow instance),
		// and a worker holding the startup instance would keep refreshing a
		// provider nobody reads, freezing the router's model set at the reload.
		// #343: until the FIRST successful refresh the router runs with a nil
		// local model set (P0.2 local-exclusive hoist + P6 availability guard
		// are no-ops), so retry every 5s until success — a fusion-mlx that is
		// still warming up at gateway start would otherwise leave the window
		// open for a full 60s tick. After the first success, settle into the
		// historical 60s cadence; a later failed refresh keeps the last good
		// set (RefreshModelSet contract).
		modelWorker := lifecycle.Start(context.Background(), "refresh_model_set", func(ctx context.Context) {
			refresh := func() bool {
				if mlx := pool.GetFusionMLX(); mlx != nil {
					return mlx.RefreshModelSet(ctx)
				}
				return false
			}
			bootstrapped := refresh()
			bootstrapTicker := time.NewTicker(5 * time.Second)
			ticker := time.NewTicker(60 * time.Second)
			defer bootstrapTicker.Stop()
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					refresh()
				case <-bootstrapTicker.C:
					if !bootstrapped {
						bootstrapped = refresh()
					}
				case <-ctx.Done():
					return
				}
			}
		})
		bgWorkers = append(bgWorkers, modelWorker)

		mlxProvider.StartIdleGCTimer(stopCh)
	}

	// Stream D: LoRA adapter index. Build from the fusion-mlx backend config,
	// wire it into the router for best-effort code_adapter validation, and
	// refresh on a 60s cadence (mirrors the refresh_model_set safeGo pattern).
	// Only construct when a fusion-mlx backend is configured; absent or disabled
	// means the heuristic code path runs without adapter validation (log-only).
	// Declared in run() scope so OnReload can rebuild it when the backend config
	// changes (the index pins base_url/api_key at construction).
	var adapterIndex *adapter.AdapterIndex
	if mlxBackendCfg := fusionMLXBackendCfg(snap); mlxBackendCfg.BaseURL != "" {
		adapterIndex = adapter.NewAdapterIndex(mlxBackendCfg)
		adapterIndex.SetRouteHeader(snap.Config.Routing.Negotiation.RouteHeader, snap.Config.Routing.Negotiation.RouteHeaderValue)
		routerEngine.SetAdapterLookup(adapterIndex)
		// Wire the index as the webhook receiver's refresh callback so an
		// inbound adapter.* event from fusion-model-hub triggers an immediate
		// refresh (no request context is propagated — the webhook handler has
		// already returned 200 by the time this runs on the hot path; use a
		// background context with the same timeout as the index's own refresh).
		srv.SetAdapterIndexRefresher(adapterIndexRefresherShim{idx: adapterIndex})
		slog.Info("wired adapter index to router engine", "base_url", mlxBackendCfg.BaseURL)

		// EI10: adapter-index refresh is a tracked lifecycle.Worker (joined on shutdown).
		indexWorker := lifecycle.Start(context.Background(), "lora_index_refresh", func(ctx context.Context) {
			// Initial fetch so validation has data before the first ticker tick.
			if err := adapterIndex.Refresh(ctx); err != nil {
				slog.Warn("adapter index initial refresh failed", "error", err)
			}
			ticker := time.NewTicker(60 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if err := adapterIndex.Refresh(ctx); err != nil {
						slog.Warn("adapter index refresh failed", "error", err)
					}
				case <-ctx.Done():
					return
				}
			}
		})
		bgWorkers = append(bgWorkers, indexWorker)
	} else {
		slog.Info("fusion-mlx backend not configured, adapter index disabled")
	}

	// #952: MemoryGovernor. Opt-in via governor.enabled (default off): a
	// 500ms four-tier hysteresis loop over memory pressure; on tier entry
	// it unloads the configured fusion-mlx models (opt-in unload lists)
	// and publishes the tier on /metrics. Zero behavior change when off.
	if snap.Config.Governor.Enabled {
		var unloader governor.Unloader
		if cfg := fusionMLXBackendCfg(snap); cfg.BaseURL != "" && len(snap.Config.Governor.UnloadModelSL2)+len(snap.Config.Governor.UnloadModelSL3) > 0 {
			unloader = &governor.MlxUnloader{BaseURL: cfg.BaseURL, APIKey: cfg.APIKey}
		}
		gov := governor.New(&snap.Config.Governor, hwCollector, unloader, nil, nil)
		govWorker := lifecycle.Start(context.Background(), "memory_governor", gov.Run)
		bgWorkers = append(bgWorkers, govWorker)
		slog.Info("memory governor enabled",
			"sample_interval_ms", snap.Config.Governor.SampleIntervalMS,
			"unload_l2", snap.Config.Governor.UnloadModelSL2,
			"unload_l3", snap.Config.Governor.UnloadModelSL3)

		// #952: LAN GPU offload. Opt-in via governor.lan_gpu (default off):
		// a circuit breaker gates diverting planner/tts workloads at tier
		// L2+ and grounding at tier L3 to the LAN Ubuntu GPU node. The
		// breaker probes the node's /metrics at probe_interval_ms; 3
		// consecutive unhealthy observations open the circuit (exp backoff),
		// half-open canary + 2 healthy observations close it again.
		lg := &snap.Config.Governor.LanGPU
		if lg.Enabled {
			probe := func(ctx context.Context) governor.LanProbeResult {
				q, kv, err := governor.LanProbeMetrics(ctx, lg.MetricsURL)
				return governor.LanProbeResult{QueueReqs: q, KVCacheUsage: kv, Err: err}
			}
			lanBreaker := governor.NewLanCircuitBreaker(lg, nil, probe)
			lanWorker := lifecycle.Start(context.Background(), "lan_gpu_probe", func(ctx context.Context) {
				interval := time.Duration(lg.ProbeIntervalMS) * time.Millisecond
				if interval <= 0 {
					interval = 2 * time.Second
				}
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				for {
					select {
					case <-ticker.C:
						lanBreaker.ProbeTick(ctx)
					case <-ctx.Done():
						return
					}
				}
			})
			bgWorkers = append(bgWorkers, lanWorker)
			backendName := lg.BackendName
			routerEngine.SetGovernorOffload(func(req *router.RouteRequest) *router.RouteDecision {
				if req.Workload == "" || req.Workload == "asr" {
					return nil
				}
				tier := gov.Tier()
				l2Divert := tier >= governor.TierL2 && (req.Workload == "planner" || req.Workload == "tts")
				l3Divert := tier >= governor.TierL3 && req.Workload == "grounding"
				if !l2Divert && !l3Divert {
					return nil
				}
				if !lanBreaker.Allowed() {
					slog.Info("lan_gpu offload suppressed: breaker not closed",
						"workload", req.Workload, "tier", tier.String(), "state", lanBreaker.State().String())
					return nil
				}
				reason := "governor_lan_offload_l3"
				if l2Divert {
					reason = "governor_lan_offload_l2"
				}
				return &router.RouteDecision{Backend: router.Backend(backendName), Reason: reason}
			})
			slog.Info("lan_gpu offload enabled",
				"backend", backendName,
				"probe_interval_ms", lg.ProbeIntervalMS,
				"max_queue_reqs", lg.MaxQueueReqs,
				"max_kv_cache_usage", lg.MaxKVCacheUsage)
		}
	}

	// #953: fusion-shm anchor. Opt-in via shm.enabled (default off): create
	// the POSIX shm slot arena and serve the SCM_RIGHTS distributor over a
	// Unix socket for local worker processes (Rust core + Python binding
	// attach through the handed-out fd). Zero behavior change when off.
	if snap.Config.Shm.Enabled {
		geoms := []shm.RingGeometry{
			{NumSlots: 32, SlotBytes: 8 * 1024 * 1024}, // video pool
			{NumSlots: 128, SlotBytes: 64 * 1024},      // audio pool
		}
		arena, err := shm.Create(0, uint64(snap.Config.Shm.LeaseTTLMS), geoms...)
		if err != nil {
			slog.Error("fusion-shm arena create failed, shm disabled for this run", "error", err)
		} else {
			dist, err := shm.StartDistributor(snap.Config.Shm.SocketPath, arena)
			if err != nil {
				slog.Error("fusion-shm distributor start failed, shm disabled for this run", "error", err)
				arena.Close()
			} else {
				shmWorker := lifecycle.Start(context.Background(), "fusion_shm", func(ctx context.Context) {
					<-ctx.Done()
					dist.Stop()
				})
				bgWorkers = append(bgWorkers, shmWorker)
				slog.Info("fusion-shm anchor enabled",
					"socket_path", snap.Config.Shm.SocketPath,
					"lease_ttl_ms", snap.Config.Shm.LeaseTTLMS)
			}
		}
	}

	// Wire cluster discovery to router
	var discovery *cluster.Discovery
	if snap.Config.Cluster.Enabled {
		discovery = cluster.NewDiscovery(snap.Config.Cluster)
		clusterCtx, clusterCancel := context.WithCancel(context.Background())
		defer clusterCancel()
		discovery.Start(clusterCtx)

		clusterSelector := cluster.NewClusterSelectorAdapter(discovery)
		routerEngine.SetClusterSelector(clusterSelector)
		slog.Info("wired cluster discovery to router engine",
			"node_count", len(snap.Config.Cluster.Nodes),
			"load_balancer", snap.Config.Cluster.LoadBalancer,
		)

		// #163: expose the gateway-owned per-node concurrency budget and the
		// router's aggregated per-node breaker state to clients via Status()
		// (→ /v1/status cluster[] + /gateway/v1/cluster/health). DI callback
		// avoids a cluster→router import cycle.
		discovery.SetAdmissionView(
			snap.Config.Routing.LocalPriority.MaxConcurrent,
			func(nodeID string) string {
				return routerEngine.NodeBreakerState(nodeID).String()
			},
		)

		srv.SetClusterDiscovery(discovery)
	}

	// Metrics sync loop (#96): publish live state to Prometheus gauges that were
	// declared but never set — circuit_breaker_state (catches lazy half_open
	// transitions after Timeout, missed by per-transition publishes) and
	// in_flight_requests for the local backend. Cluster-node in_flight is
	// published at Incr/Decr time; hw* at collector.collect() time. This loop
	// runs on a 5s cadence so a missed transition is corrected within one tick.
	// EI10: metrics sync loop is a tracked lifecycle.Worker (joined on shutdown).
	metricsWorker := lifecycle.Start(context.Background(), "metrics_sync", func(ctx context.Context) {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				routerEngine.PublishBreakerStates()
				observability.UpdateInFlight("local", routerEngine.LocalInFlight())
			case <-ctx.Done():
				return
			}
		}
	})
	bgWorkers = append(bgWorkers, metricsWorker)

	config.OnReload(func(old, newSnap *config.ConfigSnapshot) {
		routerEngine.DrainAndApply(newSnap)
		observability.UpdateConfigVersion(newSnap.Version)
		// #1008: hardware.mlx_metrics url/api_key are consumed by the
		// hardware collect loop from package-level state — re-wire on reload
		// so a rotated engine key takes effect without a gateway restart.
		hardware.UpdateMLXMetricsConfig(newSnap.Config.Hardware.MLXMetrics.URL, newSnap.Config.Hardware.MLXMetrics.APIKey)
		// D4: re-wire intent classifier on hot reload so enabling/disabling the
		// semantic layer takes effect without a restart (issue #22).
		wireIntentClassifier(routerEngine, newSnap.Config.Routing.IntentClassifier)
		// Re-wire the heuristic classifier too so the <20ms code path can be
		// toggled via config without a restart.
		wireHeuristicClassifier(routerEngine, newSnap.Config.Routing.HeuristicClassifier)
		if err := pool.BuildProviders(newSnap); err != nil {
			slog.Error("failed to rebuild providers after reload", "error", err)
		}
		routerEngine.SetLocalProviderAvailable(pool.GetFusionMLX() != nil)
		if mlxProvider := pool.GetFusionMLX(); mlxProvider != nil {
			routerEngine.SetLocalInFlight(mlxProvider.InFlight)
			routerEngine.SetLocalModels(mlxProvider.ModelSet)
			routerEngine.SetLocalReady(true)
			wireRouteModelReload(pool.GetFusionMLX, hwCollector)
		}
		routerEngine.SetCloudEmbeddingCapable(pool.EmbeddingCapable())
		// Stream D: rebuild the adapter index if the fusion-mlx backend config
		// changed (base_url/api_key/socket_path are pinned at construction), and
		// trigger an immediate refresh so newly published LoRA adapters are
		// picked up without waiting for the next 60s tick.
		if newCfg := fusionMLXBackendCfg(newSnap); newCfg.BaseURL != "" {
			if adapterIndex == nil {
				adapterIndex = adapter.NewAdapterIndex(newCfg)
				adapterIndex.SetRouteHeader(newSnap.Config.Routing.Negotiation.RouteHeader, newSnap.Config.Routing.Negotiation.RouteHeaderValue)
				routerEngine.SetAdapterLookup(adapterIndex)
				slog.Info("adapter index wired on reload", "base_url", newCfg.BaseURL)
			} else {
				// Header/value may have changed on reload; refresh the credential.
				adapterIndex.SetRouteHeader(newSnap.Config.Routing.Negotiation.RouteHeader, newSnap.Config.Routing.Negotiation.RouteHeaderValue)
			}
			if err := adapterIndex.Refresh(context.Background()); err != nil {
				slog.Warn("adapter index refresh on reload failed", "error", err)
			}
		} else if adapterIndex != nil {
			// fusion-mlx backend removed on reload: drop the lookup.
			routerEngine.SetAdapterLookup(nil)
			adapterIndex = nil
			slog.Info("adapter index disabled on reload (fusion-mlx backend removed)")
		}
		if discovery != nil && newSnap.Config.Cluster.Enabled {
			discovery.UpdateConfig(newSnap.Config.Cluster)
		}
		// 硬伤2 fix: update cache config on reload
		if srv.Cache() != nil {
			srv.Cache().UpdateConfig(newSnap.Config.Cache)
		}
		// M1 fix: rebuild middleware chain on reload
		srv.RebuildMiddlewareChain(newSnap)
		// #564: re-apply insights pricing so price edits take effect on reload.
		if insightsSvc != nil {
			insightsSvc.SetPricing(mergedPricingTable(newSnap.Config.Pricing))
			insightsSvc.SetSLOConfig(insightsSLOConfig(newSnap.Config.Insights.SLO))
		}
		// #453: converge the shell manifest registry's static fallback list —
		// without this a module added to web_shell.manifests at runtime was
		// proxy-reachable but absent from the sidebar until a restart.
		srv.RefreshShellStaticManifests(newSnap.Config.Shell.Manifests)
	})

	safeGo("config_watch_reload", func() { config.WatchAndReload(configPath) })

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	// M2 fix: use safeGo for server goroutine
	safeGo("server_start", func() {
		if err := srv.Start(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server error", "error", err)
			quit <- syscall.SIGTERM
		}
	})

	sig := <-quit
	slog.Info("shutting down", "signal", sig.String())
	// #449: flip the drain flag FIRST so /healthz and /readyz answer 503 for
	// the whole drain window — before this, a draining process kept answering
	// 200 and start.sh start printed "already running" instead of starting a
	// replacement, turning a plain restart into a full port outage (the
	// 2026-11-01 22:50 incident: 6.4 min of ECONNREFUSED while the port was
	// free from second 10).
	srv.SetDraining()
	close(stopCh)

	// F7 fix: shutdown order must be (1) stop accepting new connections +
	// drain in-flight requests, (2) THEN kill the local inference backend,
	// (3) THEN stop cluster discovery. The prior order killed fusion-mlx
	// (autoStopLocal) and discovery BEFORE srv.Shutdown drained in-flight
	// traffic, so any local in-flight request lost its upstream mid-drain
	// and 502'd for up to the 30s drain window on every restart/upgrade.
	// #401 follow-up: server.graceful_shutdown_timeout was dead config — the
	// window was hardcoded at 30s, so the admin/API knob (and config.yaml)
	// changed nothing while long streams were still cut at 30s. Honor it; a
	// non-positive value keeps the historical 30s.
	drainTimeout := shutdownDrainTimeout(snap.Config.Server.GracefulShutdownTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	slog.Info("draining in-flight requests", "timeout", drainTimeout.String())

	if err := srv.Shutdown(ctx); err != nil {
		// #208: a drain timeout (in-flight requests not idle within the 30s
		// window) is a degraded shutdown, NOT a process-fatal error. The
		// prior `return err` propagated to main() which logged "fatal error"
		// and os.Exit(1) — one slow request turned every restart into a
		// crash-loop-looking exit and skipped the cleanup below (fusion-mlx
		// auto-stop, discovery, browser registry). Log it, run the remaining
		// cleanup, and exit cleanly: the process is going down regardless,
		// and the affected in-flight requests already got their deadline.
		slog.Error("server shutdown drain timeout, forcing exit",
			"error", err,
			"timeout", drainTimeout.String(),
			"note", "in-flight requests exceeded the drain window; their connections close at process exit")
		// Name what exceeded the window: without this the operator only learns
		// that a stream died, never which route (or whether any handler at all)
		// was responsible.
		srv.LogActiveRequests("shutdown drain timeout")
	}

	// Local backend + discovery only stop after in-flight requests have drained.
	// autoStarted (#141) gates the stop to what gateway actually started.
	autoStopLocal(snap.Config.Server.AutoStart, autoStarted)

	if discovery != nil {
		discovery.Stop()
	}

	// #130: stop the browser capacity-poll worker (lifecycle.Worker join).
	// After discovery so a dial-in register race does not write into a torn-
	// down registry; the poll loop observes the context cancel and exits.
	if browserRegistry != nil {
		browserRegistry.Stop()
	}

	// B9: stop engine-owned background workers (session affinity evict loop).
	routerEngine.Shutdown()

	// EI10: join the long-lived background workers (model-set refresh, lora
	// index refresh, metrics sync) so shutdown does not return while a goroutine
	// is still mid-write. Each Worker.Stop cancels its context then waits for
	// exit. Ordered after the engine/discovery stops so a worker that publishes
	// engine/cluster state observes those teardowns rather than racing them.
	for _, w := range bgWorkers {
		w.Stop()
	}
	// hwCollector.Stop() is deferred at the top of run(); joining it here too
	// would double-Stop (Worker.Stop is idempotent so that is safe, but the
	// defer already covers it — leave the collector to its deferred Stop).

	// Plan §4.2: drain the persistence sink LAST — after the HTTP drain so no
	// in-flight request can still Enqueue, and after the workers. Close
	// flushes the queued batch best-effort (10s cap) so a graceful restart
	// loses nothing.
	// P3b-2: stop the anomaly detector before the sink/pool — its 5-minute
	// pass queries via the insights pool and emits events via the sink.
	if anomalyDetector != nil {
		anomalyDetector.Stop()
	}
	// P3b-3: stop the rules engine with the detector, before the sink/pool —
	// same ordering rationale.
	if rulesEngine != nil {
		rulesEngine.Stop()
	}
	// P3b-3c: stop the reports worker with the other insights workers, before
	// the sink/pool — its generation pass queries the pool and writes files.
	if reportsWorker != nil {
		reportsWorker.Stop()
	}
	// #326: stop the usage-alerts worker with the other periodic workers —
	// it reads the store, which stays alive past this point, but a mid-tick
	// webhook POST must not outlive shutdown.
	if usageAlertsWorker != nil {
		usageAlertsWorker.Stop()
	}
	if opsEmitter != nil {
		// #689: drain remaining ops events (max latency = flush interval),
		// then close the pool.
		opsEmitter.Stop(5 * time.Second)
	}
	if correlationStore != nil {
		// #755: drain queued correlation records (bounded 5s), stop the
		// writer, release the pool.
		correlationStore.Close()
	}
	if persistSink != nil {
		// Sync variant: the async RecordEvent races the pool Close below and
		// would lose the event.
		stopEvtCtx, stopEvtCancel := context.WithTimeout(context.Background(), 3*time.Second)
		persistSink.RecordEventSync(stopEvtCtx, "info", "gateway_stopped", nil)
		stopEvtCancel()
		persistCtx, persistCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := persistSink.Close(persistCtx); err != nil {
			slog.Error("persistence sink close error", "error", err)
		}
		persistCancel()
	}
	// Insights read pool: closed after the sink (queries must stop before the
	// DB goes away).
	if insightsSvc != nil {
		insightsSvc.Close()
	}

	slog.Info("server stopped")
	return nil
}
