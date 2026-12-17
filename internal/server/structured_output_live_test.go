package server

import (
    "bytes"
    "encoding/json"
    "fmt"
    "net/http"
    "os"
    "strconv"
    "strings"
    "testing"
    "time"
)

type liveStructuredCase struct {
    Prompt string `json:"prompt"`
    Schema json.RawMessage `json:"schema"`
}

func TestLiveStructuredOutputGoldenCorpus(t *testing.T) {
    baseURL := strings.TrimRight(os.Getenv("FUSION_GATEWAY_LIVE_BASE_URL"), "/")
    corpusPath := os.Getenv("FUSION_GATEWAY_LIVE_CORPUS")
    if baseURL == "" || corpusPath == "" {
        t.Skip("set FUSION_GATEWAY_LIVE_BASE_URL and FUSION_GATEWAY_LIVE_CORPUS for real model acceptance")
    }
    model := os.Getenv("FUSION_GATEWAY_LIVE_MODEL")
    if model == "" {
        t.Fatal("FUSION_GATEWAY_LIVE_MODEL is required")
    }
    runs := 1000
    if raw := os.Getenv("FUSION_GATEWAY_LIVE_RUNS"); raw != "" {
        parsed, err := strconv.Atoi(raw)
        if err != nil || parsed <= 0 {
            t.Fatalf("invalid FUSION_GATEWAY_LIVE_RUNS: %q", raw)
        }
        runs = parsed
    }
    corpusData, err := os.ReadFile(corpusPath)
    if err != nil {
        t.Fatal(err)
    }
    var corpus []liveStructuredCase
    if err := json.Unmarshal(corpusData, &corpus); err != nil || len(corpus) == 0 {
        t.Fatalf("golden corpus must be a non-empty JSON array: %v", err)
    }
    client := &http.Client{Timeout: 5 * time.Minute}
    requireLiveModelLoaded(t, client, baseURL)
    successes := 0
    for index := 0; index < runs; index++ {
        if err := runLiveStructuredCase(client, baseURL, model, corpus[index%len(corpus)]); err == nil {
            successes++
        } else {
            t.Logf("structured acceptance case %d failed: %v", index, err)
        }
    }
    rate := float64(successes) / float64(runs)
    t.Logf("structured acceptance model=%s successes=%d runs=%d rate=%.4f", model, successes, runs, rate)
    if runs == 1000 && rate < 0.99 {
        t.Fatalf("structured acceptance below 99%%: successes=%d runs=%d", successes, runs)
    }
}

func requireLiveModelLoaded(t *testing.T, client *http.Client, baseURL string) {
    t.Helper()
    req, err := http.NewRequest(http.MethodGet, baseURL+"/health", nil)
    if err != nil {
        t.Fatal(err)
    }
    resp, err := client.Do(req)
    if err != nil {
        t.Fatalf("live gateway health failed: %v", err)
    }
    defer resp.Body.Close()
    var health struct {
        ModelLoaded bool `json:"model_loaded"`
    }
    if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&health) != nil || !health.ModelLoaded {
        t.Fatalf("live acceptance requires a genuinely loaded model: status=%d health=%+v", resp.StatusCode, health)
    }
}

func runLiveStructuredCase(client *http.Client, baseURL, model string, testCase liveStructuredCase) error {
    if testCase.Prompt == "" || len(testCase.Schema) == 0 {
        return fmt.Errorf("corpus case has an empty prompt or schema")
    }
    requestBody := map[string]any{
        "model": model,
        "messages": []map[string]string{{"role": "user", "content": testCase.Prompt}},
        "response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "golden", "schema": testCase.Schema}},
    }
    encoded, err := json.Marshal(requestBody)
    if err != nil {
        return err
    }
    req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(encoded))
    if err != nil {
        return err
    }
    req.Header.Set("Content-Type", "application/json")
    if token := os.Getenv("FUSION_GATEWAY_LIVE_API_KEY"); token != "" {
        req.Header.Set("Authorization", "Bearer "+token)
    }
    resp, err := client.Do(req)
    if err != nil {
        return err
    }
    defer resp.Body.Close()
    var envelope struct {
        Choices []struct {
            Message struct {
                Content string `json:"content"`
            } `json:"message"`
        } `json:"choices"`
        Error any `json:"error"`
    }
    if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
        return fmt.Errorf("decode response status=%d: %w", resp.StatusCode, err)
    }
    if resp.StatusCode != http.StatusOK {
        return fmt.Errorf("status=%d error=%v", resp.StatusCode, envelope.Error)
    }
    if len(envelope.Choices) != 1 {
        return fmt.Errorf("expected one choice, got %d", len(envelope.Choices))
    }
    return validateStructuredContent(testCase.Schema, envelope.Choices[0].Message.Content)
}
