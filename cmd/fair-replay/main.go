package main

// fair-replay (#847 Task 4): drives a mixed-cost noisy-neighbor and a
// two-backlogged-tenant workload against one gateway endpoint and reports
// per-tenant served tokens + completions, for fair-dispatch shadow/enforced
// measurement. Run against a dedicated owned gateway process/port — never
// the production listener. Preregistered tolerance for the two-tenant
// backlogged run at weight 3:1: gold:standard served-token ratio must land
// in [2.0, 4.5] in enforced mode; in shadow mode the run only records
// divergence (admission behavior is unchanged FCFS).

import (
    "bytes"
    "encoding/json"
    "flag"
    "fmt"
    "log"
    "net/http"
    "os"
    "sort"
    "strconv"
    "strings"
    "sync"
    "sync/atomic"
    "time"
)

type result struct {
    Tenant       string  `json:"tenant"`
    Requests     int64   `json:"requests"`
    Completions  int64   `json:"completions"`
    OutputTokens int64   `json:"output_tokens"`
    InputTokens  int64   `json:"input_tokens"`
    Rejections   int64   `json:"rejections"`
    P50MS        float64 `json:"p50_ms"`
    P95MS        float64 `json:"p95_ms"`
}

type tenantStat struct {
    latencies []float64
    output    int64
    input     int64
    ok        int64
    rej       int64
}

// completion event for the service-rate-under-backlog timeline
type completions struct {
    at    time.Time
    tokens int64
}

func main() {
    target := flag.String("target", "http://127.0.0.1:18999", "gateway base URL")
    model := flag.String("model", "Qwen3-0.6B-4bit-fused", "model id to drive")
    key := flag.String("key", "", "default bearer key for the gateway")
    tenantKeys := flag.String("tenant_keys", "", "per-tenant bearer keys as name:key,name:key — overrides -key")
    workload := flag.String("workload", "backlog", "backlog | noisy")
    tenantsFlag := flag.String("tenants", "gold:3.0,standard:1.0", "tenant:weight list")
    perTenant := flag.Int("requests", 12, "requests per tenant")
    maxTokens := flag.Int("max_tokens", 128, "max_tokens per request")
    concurrency := flag.Int("concurrency", 4, "per-tenant in-flight cap")
    mode := flag.String("mode", "shadow", "shadow | enforced — tolerance gate only applies to enforced")
    flag.Parse()

    keysByTenant := map[string]string{}
    if *tenantKeys != "" {
        for _, pair := range splitCSV(*tenantKeys) {
            idx := strings.Index(pair, ":")
            if idx <= 0 {
                log.Fatalf("bad tenant key spec %q (want name:key)", pair)
            }
            keysByTenant[pair[:idx]] = pair[idx+1:]
        }
    }
    tenants := map[string]float64{}
    for _, pair := range splitCSV(*tenantsFlag) {
        idx := -1
        for i := 0; i < len(pair); i++ {
            if pair[i] == ':' {
                idx = i
                break
            }
        }
        if idx <= 0 {
            log.Fatalf("bad tenant spec %q (want name:weight)", pair)
        }
        name := pair[:idx]
        weight, err := strconv.ParseFloat(pair[idx+1:], 64)
        if err != nil || weight <= 0 {
            log.Fatalf("bad tenant weight in %q", pair)
        }
        tenants[name] = weight
    }

    stats := map[string]*tenantStat{}
    timeline := map[string][]completions{}
    var mu sync.Mutex
    for name := range tenants {
        stats[name] = &tenantStat{}
    }

    client := &http.Client{Timeout: 120 * time.Second}
    var totalRej int64

    var wg sync.WaitGroup
    sem := make(chan struct{}, *concurrency)
    start := time.Now()
    for name := range tenants {
        for i := 0; i < *perTenant; i++ {
            wg.Add(1)
            go func(tenant string) {
                defer wg.Done()
                sem <- struct{}{}
                defer func() { <-sem }()
                reqStart := time.Now()
                reqKey := *key
                if tk, ok := keysByTenant[tenant]; ok && tk != "" {
                    reqKey = tk
                }
                code, outTokens, inTokens, err := sendChat(client, *target, reqKey, *model, tenant, *maxTokens)
                latMS := float64(time.Since(reqStart).Milliseconds())
                mu.Lock()
                st := stats[tenant]
                st.latencies = append(st.latencies, latMS)
                defer mu.Unlock()
                if err != nil {

                    st.rej++
                    atomic.AddInt64(&totalRej, 1)
                    log.Printf("tenant %s request failed: %v", tenant, err)
                    return
                }
                if code == http.StatusOK {
                    st.ok++
                    st.output += outTokens
                    st.input += inTokens
                    timeline[tenant] = append(timeline[tenant], completions{at: time.Now(), tokens: outTokens})
                    return
                }
                st.rej++
                atomic.AddInt64(&totalRej, 1)
            }(name)
        }
    }
    wg.Wait()
    elapsed := time.Since(start)

    report := map[string]result{}
    var goldOut, stdOut int64
    for name, st := range stats {
        lat := st.latencies
        report[name] = result{
            Tenant: name, Requests: st.ok + st.rej, Completions: st.ok,
            OutputTokens: st.output, InputTokens: st.input, Rejections: st.rej,
            P50MS: percentile(lat, 50), P95MS: percentile(lat, 95),
        }
        if name == "gold" {
            goldOut = st.output
        }
        if name == "standard" {
            stdOut = st.output
        }
    }
    blob, _ := json.MarshalIndent(report, "", "    ")
    fmt.Println(string(blob))
    log.Printf("elapsed=%s total_rejections=%d", elapsed, atomic.LoadInt64(&totalRej))

    // Service-rate-under-backlog: cumulative output tokens per tenant at
    // fixed checkpoints from run start. While BOTH tenants are backlogged,
    // the weight ratio should show up as the served-token slope ratio.
    startRef := start
    checkpoint := 5 * time.Second
    var slopeGold, slopeStd int64
    for i := 1; i <= 12; i++ {
        cutoff := startRef.Add(time.Duration(i) * checkpoint)
        cum := map[string]int64{}
        for tenant, events := range timeline {
            var c int64
            for _, ev := range events {
                if ev.at.Before(cutoff) {
                    c += ev.tokens
                }
            }
            cum[tenant] = c
        }
        fmt.Printf("checkpoint_s=%d gold_tokens=%d standard_tokens=%d\n", i*5, cum["gold"], cum["standard"])
        if i == 4 {
            slopeGold, slopeStd = cum["gold"], cum["standard"]
        }
    }
    if *workload == "backlog" && *mode == "enforced" && slopeGold > 0 && slopeStd > 0 {
        slopeRatio := float64(slopeGold) / float64(slopeStd)
        log.Printf("backlog-window served-token slope ratio (first 20s) = %.2f (preregistered tolerance [2.0, 4.5])", slopeRatio)
        if slopeRatio < 2.0 || slopeRatio > 4.5 {
            fmt.Fprintf(os.Stderr, "fair slope ratio %.2f outside preregistered tolerance [2.0, 4.5]\n", slopeRatio)
            os.Exit(1)
        }
    }
    if goldOut > 0 && stdOut > 0 {
        ratio := float64(goldOut) / float64(stdOut)
        log.Printf("total served-token ratio = %.2f (informational: a fully-drained backlog converges to 1)", ratio)
    }
}

func sendChat(client *http.Client, target, key, model, tenant string, maxTokens int) (int, int64, int64, error) {
    body, _ := json.Marshal(map[string]any{
        "model": model,
        "messages": []map[string]string{
            {"role": "user", "content": "Count from 1 to 30, one number per line, nothing else. Tenant " + tenant + "."},
        },
        "max_tokens": maxTokens,
    })
    req, err := http.NewRequest(http.MethodPost, target+"/v1/chat/completions", bytes.NewReader(body))
    if err != nil {
        return 0, 0, 0, err
    }

    req.Header.Set("Content-Type", "application/json")

    if key != "" {
        req.Header.Set("Authorization", "Bearer "+key)
    }
    req.Header.Set("X-Fusion-Route", "gateway-decision")
    resp, err := client.Do(req)
    if err != nil {
        return 0, 0, 0, err
    }

    defer resp.Body.Close()
    var parsed struct {
        Usage struct {
            PromptTokens     int64 `json:"prompt_tokens"`
            CompletionTokens int64 `json:"completion_tokens"`
        } `json:"usage"`
    }
    if resp.StatusCode == http.StatusOK {
        if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
            return resp.StatusCode, 0, 0, err
        }
    }
    return resp.StatusCode, parsed.Usage.CompletionTokens, parsed.Usage.PromptTokens, nil

}

func percentile(lat []float64, p float64) float64 {
    if len(lat) == 0 {
        return 0
    }
    sorted := append([]float64(nil), lat...)
    sort.Float64s(sorted)
    idx := int(p / 100 * float64(len(sorted)-1))
    return sorted[idx]
}

func splitCSV(s string) []string {
    var out []string
    cur := ""
    for _, r := range s {
        if r == ',' {
            out = append(out, cur)
            cur = ""
            continue
        }
        cur += string(r)
    }
    if cur != "" {
        out = append(out, cur)
    }
    return out
}
