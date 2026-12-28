package governor

import (
    "context"
    "fmt"
    "log/slog"
    "net/http"
    "strings"
    "time"
)

// MlxUnloader unloads one model from the local fusion-mlx engine via its
// admin API (POST /v1/models/{id}/unload, server.py). Auth uses the same
// backend api_key configured for the fusion-mlx provider.
type MlxUnloader struct {
    BaseURL string
    APIKey  string
    Client  *http.Client
}

// UnloadModel issues the unload call. Errors are logged by the caller
// (tier entry must not be blocked by a single unload failure).
func (u *MlxUnloader) UnloadModel(model string) error {
    if u.BaseURL == "" {
        return fmt.Errorf("mlx unloader: empty base_url")
    }
    client := u.Client
    if client == nil {
        client = &http.Client{Timeout: 30 * time.Second}
    }
    url := strings.TrimRight(u.BaseURL, "/") + "/v1/models/" + model + "/unload"
    req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, nil)
    if err != nil {
        return err
    }
    if u.APIKey != "" {
        req.Header.Set("Authorization", "Bearer "+u.APIKey)
    }
    resp, err := client.Do(req)
    if err != nil {
        return fmt.Errorf("unload %s: %w", model, err)
    }
    defer resp.Body.Close()
    if resp.StatusCode >= 300 {
        return fmt.Errorf("unload %s: status %d", model, resp.StatusCode)
    }
    slog.Info("governor mlx unload accepted", "model", model)
    return nil
}
