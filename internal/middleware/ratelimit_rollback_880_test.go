package middleware

import (
    "fmt"
    "net/http"
    "net/http/httptest"
    "testing"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/config"
)

func Test880_NewStateCannotBeDeletedBeforeFirstReservation(t *testing.T) {
    limiter := NewRateLimiter()
    t.Cleanup(limiter.Close)
    key := "new-state:rpm"
    cleanupNow := time.Now()
    state := &keyState{lastAccess: cleanupNow.Add(-11 * time.Minute)}
    actual, loaded := limiter.counters.LoadOrStore(key, state)
    if loaded || actual != state {
        t.Fatal("test did not publish the new state")
    }
    state.lastAccess = cleanupNow
    if idle := cleanupNow.Sub(state.lastAccess) > 10*time.Minute; idle {
        t.Fatal("published state remains idle after winner refresh")
    }
    if !limiter.AllowRPM("new-state", 1) {
        t.Fatal("first reservation was rejected")
    }
    if remaining := limiter.RemainingRPM("new-state", 1); remaining != 0 {
        t.Fatalf("new state reservation is unreachable: remaining=%d, want 0", remaining)
    }
}

func Test880_StaleReservationCannotRollbackRecreatedState(t *testing.T) {
    limiter := NewRateLimiter()
    t.Cleanup(limiter.Close)
    reservation := admissionReservation{}
    if !limiter.reserveRPM(&reservation, "recreated", 10) {
        t.Fatal("initial reservation rejected")
    }
    if reservation.rpmState == nil || reservation.rpmID == 0 {
        t.Fatal("initial reservation rejected")
    }
    limiter.counters.Delete("recreated:rpm")
    replacementReservation := admissionReservation{}
    if !limiter.reserveRPM(&replacementReservation, "recreated", 10) {
        t.Fatal("replacement reservation rejected")
    }
    secondID := replacementReservation.rpmID
    limiter.rollbackReservation(reservation)
    replacement := limiter.getOrCreate("recreated:rpm")
    replacement.mu.Lock()
    defer replacement.mu.Unlock()
    if len(replacement.sw.reservationIDs) != 1 || replacement.sw.reservationIDs[0] != secondID {
        t.Fatalf("stale reservation removed replacement state: %+v", replacement.sw)
    }
}

func Test880_PublicReservationRollbackRemovesOwnEntry(t *testing.T) {
    limiter := NewRateLimiter()
    t.Cleanup(limiter.Close)
    rejected := NewAdmissionReservation()
    if !limiter.ReserveRPM(rejected, "shell:user", 2) {
        t.Fatal("first shell reservation rejected")
    }
    accepted := NewAdmissionReservation()
    if !limiter.ReserveRPM(accepted, "shell:user", 2) {
        t.Fatal("concurrent shell reservation rejected")
    }
    limiter.RollbackReservation(rejected)
    if remaining := limiter.RemainingRPM("shell:user", 2); remaining != 1 {
        t.Fatalf("rejected shell reservation removed another entry: remaining=%d, want 1", remaining)
    }
}

func Test880_ConcurrentKeyRPMRejectionRollsBackOwnGlobalReservation(t *testing.T) {
    limiter := NewRateLimiter()
    t.Cleanup(limiter.Close)
    cfg := &config.RateLimitConfig{Enabled: true, GlobalRPM: 10}
    handler := RateLimit(cfg, limiter, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    serve := func(keyName string) *httptest.ResponseRecorder {
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
        req = req.WithContext(ContextWithPrincipal(req.Context(), &Principal{
            KeyConfig: &config.AuthKeyConfig{Name: keyName, RPM: 1},
        }))
        rec := httptest.NewRecorder()
        handler.ServeHTTP(rec, req)
        return rec
    }
    if rec := serve("rejecting"); rec.Code != http.StatusOK {
        t.Fatalf("first request returned %d, want 200", rec.Code)
    }
    keyState := limiter.getOrCreate("rejecting:rpm")
    keyState.mu.Lock()
    first := make(chan *httptest.ResponseRecorder, 1)
    go func() {
        first <- serve("rejecting")
    }()
    globalState := limiter.getOrCreate(globalRPMKey + ":rpm")
    reserved := false
    deadline := time.Now().Add(5 * time.Second)
    for time.Now().Before(deadline) {
        globalState.mu.Lock()
        reserved = len(globalState.sw.timestamps) == 2
        globalState.mu.Unlock()
        if reserved {
            break
        }
        time.Sleep(time.Millisecond)
    }
    if !reserved {
        keyState.mu.Unlock()
        t.Fatal("rejected request did not reach global RPM reservation")
    }
    second := serve("accepted")
    globalState.mu.Lock()
    acceptedID := globalState.sw.reservationIDs[len(globalState.sw.reservationIDs)-1]
    globalState.mu.Unlock()
    keyState.mu.Unlock()
    rejected := <-first
    if rejected.Code != http.StatusTooManyRequests || second.Code != http.StatusOK {
        t.Fatalf("rejection=%d accepted=%d, want 429 and 200", rejected.Code, second.Code)
    }
    if got := limiter.RemainingRPM(globalRPMKey, cfg.GlobalRPM); got != 8 {
        t.Fatalf("remaining global RPM=%d, want 8", got)
    }
    globalState.mu.Lock()
    reservationIDs := append([]uint64(nil), globalState.sw.reservationIDs...)
    globalState.mu.Unlock()
    if len(reservationIDs) != 2 || reservationIDs[1] != acceptedID || reservationIDs[0] == acceptedID {
        t.Fatalf("rejected request removed the accepted reservation: IDs=%v acceptedID=%d", reservationIDs, acceptedID)
    }
    if rec := serve("after-rejection"); rec.Code != http.StatusOK {
        t.Fatalf("capacity unavailable after exact rollback: %d", rec.Code)
    }
}

func Test880_LegacyRollbackKeepsReservationIDsAligned(t *testing.T) {
    limiter := NewRateLimiter()
    t.Cleanup(limiter.Close)

    if !limiter.AllowRPM("legacy", 10) || !limiter.AllowRPM("legacy", 10) {
        t.Fatal("legacy RPM admission rejected below cap")
    }
    limiter.RollbackRPM("legacy", 10)
    if !limiter.AllowRPM("legacy", 10) {
        t.Fatal("RPM admission after legacy rollback rejected below cap")
    }
    rpmState := limiter.getOrCreate("legacy:rpm")
    rpmState.mu.Lock()
    if len(rpmState.sw.timestamps) != 2 || len(rpmState.sw.reservationIDs) != 2 {
        t.Fatalf("legacy RPM rollback desynchronized window: %+v", rpmState.sw)
    }
    rpmState.mu.Unlock()

    if !limiter.AllowTPM("legacy", 100, 20) || !limiter.AllowTPM("legacy", 100, 30) {
        t.Fatal("legacy TPM admission rejected below cap")
    }
    limiter.RollbackTPM("legacy", 100, 30)
    if !limiter.AllowTPM("legacy", 100, 40) {
        t.Fatal("TPM admission after legacy rollback rejected below cap")
    }
    tpmState := limiter.getOrCreate("legacy:tpm")
    tpmState.mu.Lock()
    defer tpmState.mu.Unlock()
    if len(tpmState.sw.timestamps) != 2 || len(tpmState.sw.tokens) != 2 || len(tpmState.sw.reservationIDs) != 2 {
        t.Fatalf("legacy TPM rollback desynchronized window: %+v", tpmState.sw)
    }
    if fmt.Sprint(tpmState.sw.tokens) != "[20 40]" || tpmState.sw.totalTokens != 60 {
        t.Fatalf("legacy TPM rollback desynchronized token accounting: %+v", tpmState.sw)
    }
}

func Test880_AnonymousGlobalTPMRejectionReleasesGlobalReservations(t *testing.T) {
    for _, anonymousRPM := range []int{0, 100} {
        t.Run(fmt.Sprintf("anonymous_rpm_%d", anonymousRPM), func(t *testing.T) {
            limiter := NewRateLimiter()
            t.Cleanup(limiter.Close)
            cfg := &config.RateLimitConfig{Enabled: true, GlobalRPM: 2, GlobalTPM: 100, AnonymousRPM: anonymousRPM}
            handler := RateLimit(cfg, limiter, func(r *http.Request) int { return 60 })(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
                w.WriteHeader(http.StatusOK)
            }))
            serve := func() *httptest.ResponseRecorder {
                rec := httptest.NewRecorder()
                handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
                return rec
            }
            if rec := serve(); rec.Code != http.StatusOK {
                t.Fatalf("first request status=%d, want 200", rec.Code)
            }
            if rec := serve(); rec.Code != http.StatusTooManyRequests {
                t.Fatalf("global TPM rejection status=%d, want 429", rec.Code)
            }
            if got := limiter.RemainingRPM(globalRPMKey, cfg.GlobalRPM); got != 1 {
                t.Fatalf("global RPM remaining=%d after rejected request, want 1", got)
            }
            globalTPMState := limiter.getOrCreate(globalTPMKey + ":tpm")
            globalTPMState.mu.Lock()
            defer globalTPMState.mu.Unlock()
            if globalTPMState.sw.totalTokens != 60 || fmt.Sprint(globalTPMState.sw.tokens) != "[60]" {
                t.Fatalf("global TPM rejection left reservation residue: %+v", globalTPMState.sw)
            }
        })
    }
}

func Test880_RollbackRemovesOwnReservationAfterWindowCompaction(t *testing.T) {
    cutoff := time.Now().Add(-time.Minute)
    state := &keyState{nextReservationID: 100}
    state.sw.timestamps = []time.Time{cutoff.Add(-time.Second), cutoff.Add(time.Minute)}
    state.sw.tokens = []int{10, 20}
    state.sw.totalTokens = 30
    state.sw.reservationIDs = []uint64{1, 2}
    if !allowTPMLocked(state, 100, 30) {
        t.Fatal("TPM window rejected below cap")
    }
    if fmt.Sprint(state.sw.reservationIDs) != "[2 101]" {
        t.Fatalf("compaction desynchronized reservation IDs: %v", state.sw.reservationIDs)
    }
    rollbackReservationLocked(state, 2)
    if len(state.sw.tokens) != 1 || state.sw.tokens[0] != 30 || state.sw.totalTokens != 30 || state.sw.reservationIDs[0] != 101 {
        t.Fatalf("rollback did not retain the newer reservation: %+v", state.sw)
    }
}

func Test880_ConcurrentKeyTPMRejectionRollsBackOwnGlobalReservation(t *testing.T) {
    limiter := NewRateLimiter()
    t.Cleanup(limiter.Close)
    cfg := &config.RateLimitConfig{Enabled: true, GlobalRPM: 100, GlobalTPM: 100}
    handler := RateLimit(cfg, limiter, func(r *http.Request) int {
        if r.Header.Get("X-Test-Reject-Key-TPM") == "true" {
            return 60
        }
        return 30
    })(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        w.WriteHeader(http.StatusOK)
    }))
    serve := func(keyName string, rejectKeyTPM bool) *httptest.ResponseRecorder {
        req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
        if rejectKeyTPM {
            req.Header.Set("X-Test-Reject-Key-TPM", "true")
        }
        keyTPM := 100
        if rejectKeyTPM {
            keyTPM = 50
        }
        req = req.WithContext(ContextWithPrincipal(req.Context(), &Principal{
            KeyConfig: &config.AuthKeyConfig{Name: keyName, RPM: 100, TPM: keyTPM},
        }))
        rec := httptest.NewRecorder()
        handler.ServeHTTP(rec, req)
        return rec
    }

    keyState := limiter.getOrCreate("rejecting:tpm")
    keyState.mu.Lock()
    first := make(chan *httptest.ResponseRecorder, 1)
    go func() {
        first <- serve("rejecting", true)
    }()
    globalState := limiter.getOrCreate(globalTPMKey + ":tpm")
    reserved := false
    deadline := time.Now().Add(5 * time.Second)
    for time.Now().Before(deadline) {
        globalState.mu.Lock()
        reserved = len(globalState.sw.tokens) == 1 && globalState.sw.totalTokens == 60
        globalState.mu.Unlock()
        if reserved {
            break
        }
        time.Sleep(time.Millisecond)
    }
    if !reserved {
        keyState.mu.Unlock()
        t.Fatal("first request did not reach global TPM reservation")
    }
    second := serve("accepted", false)
    keyState.mu.Unlock()
    rejected := <-first

    if rejected.Code != http.StatusTooManyRequests {
        t.Fatalf("per-key TPM rejection returned %d, want 429", rejected.Code)
    }
    if second.Code != http.StatusOK {
        t.Fatalf("concurrent request returned %d, want 200", second.Code)
    }
    globalState.mu.Lock()
    totalTokens := globalState.sw.totalTokens
    tokens := append([]int(nil), globalState.sw.tokens...)
    globalState.mu.Unlock()
    if totalTokens != 30 || len(tokens) != 1 || tokens[0] != 30 {
        t.Fatalf("rejected request removed another reservation: totalTokens=%d tokens=%v, want [30]", totalTokens, tokens)
    }
    if rec := serve("after-rejection", false); rec.Code != http.StatusOK {
        t.Fatalf("remaining global capacity unavailable after rollback: status=%d body=%s", rec.Code, rec.Body.String())
    }
}
