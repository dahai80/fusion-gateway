package governor

import (
    "bufio"
    "context"
    "fmt"
    "net/http"
    "strconv"
    "strings"
    "time"
)

// lanProbeMetrics (#952): fetch the LAN node's /metrics surface (Prometheus
// text format) and extract num_queue_reqs + kv_cache_usage. Both lines must
// be present for a healthy observation — a partially-scraping node is
// treated as unhealthy (fail-closed: never divert onto a node we cannot
// observe).
func LanProbeMetrics(ctx context.Context, metricsURL string) (int, float64, error) {
    client := &http.Client{Timeout: 5 * time.Second}
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, metricsURL, nil)
    if err != nil {
        return 0, 0, fmt.Errorf("lan probe build request: %w", err)
    }
    resp, err := client.Do(req)
    if err != nil {
        return 0, 0, fmt.Errorf("lan probe fetch: %w", err)
    }
    defer resp.Body.Close()
    if resp.StatusCode != http.StatusOK {
        return 0, 0, fmt.Errorf("lan probe metrics status %d", resp.StatusCode)
    }

    var queue int
    var kv float64
    haveQueue, haveKV := false, false
    sc := bufio.NewScanner(resp.Body)
    sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
    for sc.Scan() {
        line := strings.TrimSpace(sc.Text())
        if line == "" || strings.HasPrefix(line, "#") {
            continue
        }
        fields := strings.Fields(line)
        if len(fields) < 2 {
            continue
        }
        name := strings.TrimPrefix(fields[0], "fusion_mlx_")
        name = strings.TrimPrefix(name, "fusion_gateway_")
        switch name {
        case "num_queue_reqs":
            if v, err := strconv.Atoi(fields[1]); err == nil {
                queue, haveQueue = v, true
            }
        case "kv_cache_usage":
            if v, err := strconv.ParseFloat(fields[1], 64); err == nil {
                kv, haveKV = v, true
            }
        }
    }
    if err := sc.Err(); err != nil {
        return 0, 0, fmt.Errorf("lan probe read body: %w", err)
    }
    if !haveQueue || !haveKV {
        return 0, 0, fmt.Errorf("lan probe metrics incomplete (queue=%v kv=%v)", haveQueue, haveKV)
    }
    return queue, kv, nil
}
