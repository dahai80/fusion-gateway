package hardware

import (
    "context"
    "fmt"
    "io"
    "log/slog"
    "net/http"
    "strconv"
    "sync"
    "strings"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/httpx"
)

var mlxMetricsURL = "http://127.0.0.1:11434/metrics"

// mlxMetricsAPIKey is the optional Bearer token sent on /metrics fetches.
// Empty means no Authorization header (older fusion-mlx without auth).
var mlxMetricsAPIKey = ""

// mlxMetricsMu guards both vars: the collect loop reads them every tick
// while config hot-reload may rewrite them (issue #1008 — a rotated engine
// key used to require a gateway restart because the wiring happened only at
// NewCollector time).
var mlxMetricsMu sync.RWMutex

// UpdateMLXMetricsConfig re-wires the /metrics fetch target and credential.
// Called by NewCollector at startup and by the config OnReload hook. An
// empty url keeps the current one (DefaultConfig always seeds a url); an
// empty apiKey clears the Authorization header.
func UpdateMLXMetricsConfig(url, apiKey string) {
    mlxMetricsMu.Lock()
    defer mlxMetricsMu.Unlock()
    if url != "" {
        mlxMetricsURL = url
    }
    mlxMetricsAPIKey = apiKey
}

func currentMLXMetricsTarget() (string, string) {
    mlxMetricsMu.RLock()
    defer mlxMetricsMu.RUnlock()
    return mlxMetricsURL, mlxMetricsAPIKey
}

var mlxHTTPDoFn func(req *http.Request) (*http.Response, error)

func init() {
    mlxHTTPDoFn = defaultMLXHTTPDo
}

func defaultMLXHTTPDo(req *http.Request) (*http.Response, error) {
    client := &http.Client{Timeout: 2 * time.Second}
    return client.Do(req)
}

// collectMLXMetrics fetches Prometheus metrics from fusion-mlx /metrics endpoint
func collectMLXMetrics(m *HardwareMetrics) error {
    url, apiKey := currentMLXMetricsTarget()

    req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
    if err != nil {
        return fmt.Errorf("create mlx metrics request: %w", err)
    }

    if apiKey != "" {
        req.Header.Set("Authorization", "Bearer "+apiKey)
    }

    resp, err := mlxHTTPDoFn(req)
    if err != nil {
        return fmt.Errorf("fetch mlx metrics: %w", err)
    }
    defer resp.Body.Close()

    if resp.StatusCode != http.StatusOK {
        return fmt.Errorf("mlx metrics returned status %d", resp.StatusCode)
    }

    // RR9 (audit P0): bound success-path read (10 MiB) — see LimitResponseReader.
    body, err := io.ReadAll(httpx.LimitResponseReader(resp.Body))
    if err != nil {
        return fmt.Errorf("read mlx metrics body: %w", err)
    }

    parsePrometheusMetrics(string(body), m)
    return nil
}

func parsePrometheusMetrics(data string, m *HardwareMetrics) {
    lines := strings.Split(data, "\n")
    // C9 (audit): the old HasPrefix match was last-wins per line group — with
    // multiple series (per-model memory, per-worker queue depth) the final
    // line clobbered the earlier ones, and a longer metric name sharing the
    // prefix was misattributed. Now: exact metric-name boundary (next char is
    // '{' or whitespace) and SUM across series for these additive gauges.
    for _, line := range lines {
        if line == "" || strings.HasPrefix(line, "#") {
            continue
        }
        idx := strings.IndexAny(line, "{ ")
        if idx <= 0 {
            continue
        }
        name := line[:idx]
        // extractMetricValue takes the full line (it reads the last
        // whitespace-separated token, which is the value).
        val, err := extractMetricValue(line)
        if err != nil {
            continue
        }
        switch name {
        case "fusion_mlx_model_memory_bytes":
            m.MLXActiveMemory += val
        case "fusion_mlx_models_loaded":
            m.MLXModelsLoaded += int(val)
        case "fusion_mlx_requests_total":
            m.MLXRequestsTotal += val
        case "fusion_mlx_inference_queue_depth":
            m.MLXInferenceQueueDepth += int(val)
        case "fusion_mlx_requests_waiting":
            // #805 stage 3: scheduler waiting depth, additive across models.
            m.MLXRequestsWaiting += int(val)
        case "fusion_mlx_training_active":
            // fusion-mlx#1943: 1 while a trainer job holds the engine.
            m.MLXTrainingActive = val > 0
        case "fusion_mlx_ttft_p95_seconds":
            // #805 stage 3: worst TTFT p95 across model series (float value
            // — extractMetricValue parses uint64, so read the token here).
            if parts := strings.Fields(line); len(parts) >= 2 {
                if f, err := strconv.ParseFloat(parts[len(parts)-1], 64); err == nil && f > m.MLXTTFTP95Seconds {
                    m.MLXTTFTP95Seconds = f
                }
            }
        case "fusion_mlx_prefix_cache_hit_rate":
            // #825: affinity signal — max hit rate across engine series
            // (float 0-1; parse the token directly, extractMetricValue
            // would truncate to 0).
            if f, ok := extractFloatToken(line); ok && f > m.MLXPrefixHitRate {
                m.MLXPrefixHitRate = f
            }
        case "fusion_mlx_metal_peak_bytes":
            // #825/#826: Metal residency — single-series gauges, max wins.
            if val > m.MLXMetalPeakBytes {
                m.MLXMetalPeakBytes = val
            }
        case "fusion_mlx_metal_wired_bytes":
            if val > m.MLXMetalWiredBytes {
                m.MLXMetalWiredBytes = val
            }
        case "fusion_mlx_queued_prompt_tokens":
            // #825: queue pressure — mlx sums waiting + prefilling; additive
            // across any per-model series like queue depth.
            m.MLXQueuedPromptTokens += val
        case "fusion_mlx_kv_hot_blocks_free":
            // #825/#826: free hot KV blocks — min across series (the
            // tightest engine bounds admission); 0 after the loop means
            // absent OR exhausted (documented on the field).
            if m.MLXKVHotBlocksFree == 0 || val < m.MLXKVHotBlocksFree {
                m.MLXKVHotBlocksFree = val
            }
        case "fusion_mlx_head_of_line_wait_ms":
            // #825: worst head-of-line wait across series (float ms).
            if f, ok := extractFloatToken(line); ok && f > m.MLXHeadOfLineWaitMS {
                m.MLXHeadOfLineWaitMS = f
            }
        case "fusion_mlx_memory_pressure_level":
            // #825: engine's own pressure verdict, one-hot per level label
            // (normal/elevated/critical, 1.0 on the active level). Keep the
            // highest active level seen.
            if val >= 1 {
                switch {
                case strings.Contains(line, `level="critical"`):
                    if m.MLXMemoryPressureLevel < 2 {
                        m.MLXMemoryPressureLevel = 2
                    }
                case strings.Contains(line, `level="elevated"`):
                    if m.MLXMemoryPressureLevel < 1 {
                        m.MLXMemoryPressureLevel = 1
                    }
                }
            }
        default:
            // #752 R3: speculative-decode telemetry (dspark_serve /
            // inkling2_serve series — per-request accept counts, cycles).
            // Summed across label sets and kept as a name->value map so a
            // new series shows up in insights without a gateway change.
            if strings.HasPrefix(name, "dspark_serve_") || strings.HasPrefix(name, "inkling2_serve_") {
                if m.SpecMetrics == nil {
                    m.SpecMetrics = make(map[string]float64)
                }
                m.SpecMetrics[name] += float64(val)
            }
        }
    }

    slog.Debug("mlx metrics parsed",
        "active_memory", m.MLXActiveMemory,
        "models_loaded", m.MLXModelsLoaded,
        "requests_total", m.MLXRequestsTotal,
        "queue_depth", m.MLXInferenceQueueDepth)
}
func extractMetricValue(line string) (uint64, error) {
    parts := strings.Fields(line)
    if len(parts) < 2 {
        return 0, fmt.Errorf("invalid metric line: %s", line)
    }

    valStr := parts[len(parts)-1]
    // Handle float values
    if strings.Contains(valStr, ".") {
        f, err := strconv.ParseFloat(valStr, 64)
        if err != nil {
            return 0, err
        }
        return uint64(f), nil
    }

    return strconv.ParseUint(valStr, 10, 64)
}

// extractFloatToken parses the trailing value token of a metric line as a
// float64 without the uint64 truncation extractMetricValue applies — for
// the fractional gauges (hit rates, wait ms) added by #825.
func extractFloatToken(line string) (float64, bool) {
    parts := strings.Fields(line)
    if len(parts) < 2 {
        return 0, false
    }
    f, err := strconv.ParseFloat(parts[len(parts)-1], 64)
    if err != nil {
        return 0, false
    }
    return f, true
}
