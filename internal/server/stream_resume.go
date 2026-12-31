package server

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "io"
    "log/slog"
    "net/http"
    "strconv"
    "strings"
    "time"

    "github.com/fusion-gateway/fusion-gateway/internal/adapter"
    "github.com/fusion-gateway/fusion-gateway/internal/middleware"
    "github.com/fusion-gateway/fusion-gateway/internal/observability"
    "github.com/fusion-gateway/fusion-gateway/internal/router"
    "github.com/fusion-gateway/fusion-gateway/internal/tokenizer"
)

// handleStreamChatResumable is the #116 local-MLX resumable variant of
// handleStreamChat, engaged when routing.stream.resume_enabled and the route
// decision picked the local backend. Differences from the plain path:
//
//  1. The upstream pump runs on a ctx DECOUPLED from the client request ctx
//     (liveCtx). A client disconnect no longer kills the pump — the buffer
//     keeps growing so a reconnect (Last-Event-ID) can resume. The local slot
//     is held for the whole generation (the pump goroutine's sole release),
//     which is the cost of true mid-stream resumability.
//  2. Every SSE event is written with an `id: <sid>:<seq>` line and appended
//     to the stream's rolling buffer (stream_id = the X-Request-ID).
//  3. On a client write failure the loop STOPS writing the client but keeps
//     draining the channel into the buffer until the pump closes — so the
//     buffered tail survives the disconnect.
//
// The idle watchdog still guards the pump via liveCtx (a stalled upstream is
// canceled so the buffer finalizes and the slot frees). Cloud/first-party
// paths never reach here — only LocalBackend.
func (s *Server) handleStreamChatResumable(ctx context.Context, w http.ResponseWriter, provider adapter.Provider, req *adapter.ChatRequest, decision *router.RouteDecision, budget tokenizer.TokenBudget, start time.Time) {
    sid := taskIDFromContext(ctx)
    if sid == "" || s.streamBuffers == nil {
        // No stream_id (RequestID middleware absent) or resume disabled at
        // runtime — fall back to the non-resumable path rather than losing
        // the stream. This should not happen given the New() gate, but guard.
        slog.Warn("resumable stream: no stream_id or buffer store, falling back to plain stream", "sid", sid)
        s.handleStreamChat(ctx, w, provider, req, decision, budget, start)
        return
    }

    // liveCtx is decoupled from the client ctx: the pump survives a client
    // disconnect. The idle watchdog cancels liveCtx (not ctx) on a stalled
    // upstream so the pump unblocks and the buffer finalizes. liveCancel is
    // called on pump-close below. liveCtx copies the inbound fusion-headers
    // map + X-Request-ID from ctx so the pump's outbound upstream request still
    // propagates X-Request-ID / auth headers as in the plain path.
    //
    // R6: liveCtx is a CHILD of the server-wide shutdownCtx so a graceful
    // Shutdown cancels this pump (releasing the local slot) instead of letting
    // it keep reading a torn-down fusion-mlx. context.Background() here would
    // ignore Shutdown — slots leak until the 5-min idle watchdog or a read
    // error, contending the next process on a fast restart.
    liveCtx := s.shutdownCtx
    if liveCtx == nil {
        // B19 (audit): the fallback must stay cancellable — a plain
        // context.Background() root survived Shutdown, keeping pumps reading
        // a torn-down fusion-mlx. Once-created cancellable root instead.
        s.liveFallbackOnce.Do(func() {
            s.liveFallbackCtx, s.liveFallbackCancel = context.WithCancel(context.Background())
        })
        liveCtx = s.liveFallbackCtx
    }
    if rid := middleware.RequestIDFromContext(ctx); rid != "" {
        liveCtx = middleware.InjectRequestID(liveCtx, rid)
    }
    if fh := adapter.FusionHeadersFromContext(ctx); fh != nil {
        liveCtx = adapter.WithFusionHeadersMap(liveCtx, fh)
    }
    if canaryAdapter, canaryGroup := adapter.CanarySelectionFromContext(ctx); canaryAdapter != "" || canaryGroup != "" {
        liveCtx = adapter.WithCanarySelection(liveCtx, canaryAdapter, canaryGroup)
    }
    // #157: carry the gateway-authoritative tenant + identity lease signals
    // onto the decoupled liveCtx so the outbound upstream request still gets
    // X-Fusion-Tenant + X-Fusion-Priority/Max-Tokens (InjectFusionHeaders
    // reads them off the ctx passed to StreamChat, which is liveCtx here).
    // Without this, a resumable stream's upstream call would lose the tenant
    // tag + VRAM priority signal mid-stream.
    if t := adapter.TenantFromContext(ctx); t != "" {
        liveCtx = adapter.WithTenant(liveCtx, t)
    }
    if sig := adapter.LeaseSignalsFromContext(ctx); sig.Priority > 0 {
        liveCtx = adapter.WithLeaseSignals(liveCtx, sig)
    }
    liveCtx, liveCancel := context.WithCancel(liveCtx)
    defer liveCancel()

    // GW-005: the request-ctx decoupling that buys client-disconnect
    // tolerance also swallowed the two ADMINISTRATIVE termination signals —
    // the R9 per-request duration ceiling and the agent-task cancel func
    // (both cancel the request ctx, which liveCtx ignores by design). Relay
    // only those into liveCtx: a clock-based ceiling keeps the pump bounded,
    // and re-registering the task id against liveCancel lets the cancel
    // endpoint abort a resumable generation. Client disconnects still do not
    // reach liveCtx — the pump keeps buffering for resume.
    deadlineCtx, cancelDeadline := s.streamDeadline(liveCtx)
    defer cancelDeadline()
    liveCtx = deadlineCtx
    if taskID := taskIDFromContext(ctx); taskID != "" && s.taskRegistry != nil {
        taskOwner := ""
        if kc := middleware.GetAuthKeyConfig(ctx); kc != nil {
            taskOwner = kc.Name
        }
        // Overwrites the dispatch-time entry (registered against the request
        // ctx child): from here on, the cancel endpoint must abort the
        // decoupled pump, not the HTTP handler. The dispatch defer's
        // Release(taskID) stays idempotent over this entry.
        s.taskRegistry.Register(taskID, taskOwner, liveCancel)
    }

    // A1 (audit): record the authenticated principal as the buffer owner so
    // the replay endpoint can enforce same-principal replay.
    owner := ""
    if p := middleware.PrincipalFromContext(ctx); p != nil {
        owner = p.Subject()
    }
    buf := s.streamBuffers.Open(sid, owner)
    streamCfg := s.snapshot().Config.Routing.Stream
    _, isBridge := w.(*anthropicSSEBridge)
    wantUsage := isBridge || streamCfg.TerminatorUsageEnabled() || (req.StreamOptions != nil && req.StreamOptions.IncludeUsage)
    ch, err := streamChatWithUsage(liveCtx, provider, req, wantUsage, decision.Backend == router.LocalBackend)
    if err != nil {
        emitError := func() {
            abort := ctx.Err() != nil
            errorClass := "upstream_error"
            if abort {
                errorClass = "client_canceled"
            }
            s.emitHarnessPost(ctx, provider.Name(), req.Model, budget.InputTokens, 0, abort, errorClass)
        }
        if ctx.Err() != nil {
            s.recordCanaryTerminal(decision, req, false, ctx.Err(), "incomplete")
            s.streamBuffers.Release(sid)
            emitError()
            return
        }
        // RR4 slot-full diversion mirrors the plain path.
        if errors.Is(err, adapter.ErrLocalSlotFull) && decision.Backend == router.LocalBackend {
            if req.LocalPin != "" {
                s.router.ReleaseProbe(string(chatBreaker(req, decision)))
                s.streamBuffers.Release(sid)
                s.stampRouteInfo(ctx, req, decision, req.LocalPin)
                writeTypedGatewayError(w, http.StatusServiceUnavailable, "local_slot_full", "pinned local backend is busy")
                emitError()
                return
            }
            slog.Info("RR4 local slot full, diverting resumable stream to cloud",
                "model", req.Model, "reason", "max_concurrent reached")
            // #568: diverted probe neither succeeds nor fails — release the slot.
            s.router.ReleaseProbe(string(chatBreaker(req, decision)))
            s.streamBuffers.Release(sid)
            cloudDecision := &router.RouteDecision{Backend: router.CloudBackend, Reason: "rr4_slot_full_redirect"}
            cloudProvider := s.resolveCloudProvider(cloudDecision, req, nil)
            if cloudProvider != nil {
                // Cloud path is NOT resumable — plain stream.
                s.handleStreamChat(ctx, w, cloudProvider, req, cloudDecision, budget, start)
                return
            }
            slog.Error("RR4 resumable cloud diversion failed: no cloud provider", "model", req.Model)
            s.stampRouteInfo(ctx, req, decision, provider.Name())
            writeChatFailedError(ctx, w, "Stream chat failed", err)
            emitError()
            return
        }
        s.recordCanaryTerminal(decision, req, true, err, "upstream_error")
        slog.Error("resumable stream chat failed", "provider", provider.Name(), "error", err)
        s.streamBuffers.Release(sid)
        observability.RecordRequest(string(decision.Backend), req.Model, "error")
        s.recordOutcome(chatBreaker(req, decision), decision.NodeID, false)
        s.stampRouteInfo(ctx, req, decision, provider.Name())
        writeChatFailedError(ctx, w, "Stream chat failed", err)
        emitError()
        return
    }

    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("Connection", "keep-alive")
    w.Header().Set("X-Route-Decision", fmt.Sprintf("%s:%s", decision.Backend, decision.Reason))
    w.Header().Set("X-Token-Budget", fmt.Sprintf("%d", budget.TotalBudget))
    w.Header().Set("X-Fusion-Degraded", "false")
    // Announce the resume cursor namespace so the client knows where to send
    // Last-Event-ID. The per-event id lines carry <sid>:<seq>.
    w.Header().Set("X-Fusion-Stream-ID", sid)
    // #139: self-describing replay path. A client that breaks mid-stream
    // reconnects here with Last-Event-ID (or ?last_event_id=) to replay the
    // buffered tail without duplicating deltas. Namespace-neutral so an
    // OpenAI-wire client (/v1/chat/completions) resumes without crossing into
    // the Anthropic /v1/messages/ namespace. Relative path — the client
    // resolves it against the original request host.
    w.Header().Set("X-Fusion-Stream-Resume-URL", "/v1/stream/"+sid+"/events")
    flusher, canFlush := w.(http.Flusher)

    streamStart := time.Now()
    var firstChunkAt time.Time
    var lastChunkAt time.Time
    chunkCount := 0
    outputTokens, reportedPromptTokens, cachedTokens := 0, 0, 0
    var terminalUsage streamTerminalUsage
    // #915: local MLX delivers authoritative usage inline on the finish chunk.
    terminalUsage.allowInlineFinal = isInlineFinalUsageProvider(provider, decision.Backend == router.LocalBackend)
    endReason := "ch_closed_no_done"
    clientGone := false
    // #847: track finish_reason like the plain stream path so settleFairOutput
    // uses the same streamUsageComplete predicate — finish_reason seen but
    // channel closed before [DONE] is still a complete generation.
    sawFinishReason := false

    // R6: the watchdog, keepalive, and chunk consumer run in ONE select loop on
    // this goroutine — mirroring the plain handleStreamChat forward loop. The
    // prior split (watchdog in its own safeGo goroutine, keepalivePing as a dead
    // closure) had three defects: (1) the watchdog read chunkCount/lastChunkAt
    // written here with no synchronization → `go test -race` data race, torn
    // lastChunkAt read → false synth message_stop or a never-tripping stale
    // value; (2) keepalivePing was defined but only referenced via
    // `_ = keepalivePing` → dead code, resumed streams got zero keepalive, a
    // slow-but-live MLX cold start let the client proxy time out; (3) no
    // shutdown signal (fixed by the liveCtx parent below). Folding into one loop
    // closes all three: lastChunkAt is read and written on this goroutine only,
    // keepalive fires on every tick the watchdog does not trip, and Shutdown
    // cancels liveCtx which the loop observes via ch closing.
    watchdogTripped := false

    // writeFrameClient writes one buffered frame to the client, flushing. The
    // frame already carries the `id: <sid>:<seq>` line (built by Append).
    // Returns false (and sets clientGone) on write failure — the caller keeps
    // buffering but stops calling this.
    writeFrameClient := func(frame []byte) bool {
        if clientGone {
            return false
        }
        if _, err := w.Write(frame); err != nil {
            slog.Warn("resumable stream client write failed", "sid", sid, "error", err)
            clientGone = true
            return false
        }
        if canFlush {
            flusher.Flush()
        }
        return true
    }

    // writeKeepalive emits an SSE comment keepalive — the client ignores it, but
    // the bytes keep flowing so a slow-but-live upstream is not timed out by an
    // intermediate proxy. SSE comments do not advance Last-Event-ID (no id line).
    writeKeepalive := func() bool {
        if clientGone {
            return true
        }
        if _, err := fmt.Fprintf(w, ": keepalive\n\n"); err != nil {
            slog.Warn("resumable stream keepalive write failed", "sid", sid, "error", err)
            clientGone = true
            return false
        }
        if canFlush {
            flusher.Flush()
        }
        return true
    }

    // tickInterval drives both keepalive and the idle watchdog — same as the
    // plain path (chat_handlers.go). Disabled (<=0) → pure blocking forward
    // loop, no keepalive, no watchdog (backward-compat).
    tickInterval := streamCfg.KeepaliveInterval
    if streamCfg.IdleTimeout > 0 && tickInterval <= 0 {
        tickInterval = 5 * time.Second
    }

    // Consumer loop: single reader of ch. Buffers every event (Append builds the
    // frame + assigns seq), then writes the same frame to the client. On a
    // client write failure the loop STOPS writing the client but keeps draining
    // the channel into the buffer until the pump closes — the buffered tail
    // survives the disconnect. Channel close finalizes the buffer. The keepalive
    // + watchdog tick share this loop so lastChunkAt/chunkCount are touched on
    // this goroutine only (no race).
    consumeChunk := func(chunk adapter.StreamChunk) bool {
        if string(chunk.Raw) == "[DONE]" {
            endReason = "done"
            terminalUsage.ambiguous = terminalUsage.ambiguous || chunk.UsageUnreliable
            return false
        }
        lastChunkAt = time.Now()
        if chunk.Usage != nil {
            outputTokens = max(outputTokens, chunk.Usage.CompletionTokens)
            reportedPromptTokens = max(reportedPromptTokens, chunk.Usage.PromptTokens)
            cachedTokens = max(cachedTokens, chunk.Usage.CachedTokenCount())
        }
        if !sawFinishReason {
            for _, c := range chunk.Choices {
                if c.FinishReason != nil {
                    sawFinishReason = true
                    break
                }
            }
        }
        if !isBridge && terminalUsage.observe(chunk) {
            return true
        }
        chunkCount++
        if firstChunkAt.IsZero() {
            firstChunkAt = lastChunkAt
        }
        if !isBridge {
            chunk = withoutInlineStreamUsage(chunk)
        }
        data := chunk.Raw
        if len(data) == 0 {
            var err error
            data, err = json.Marshal(chunk)
            if err != nil {
                slog.Error("resumable stream marshal chunk failed", "sid", sid, "error", err)
                data = []byte(`{"error":"marshal_failed"}`)
            }
        }
        _, frame := buf.Append(data)
        writeFrameClient(frame)
        return true
    }
    if tickInterval <= 0 {
        for chunk := range ch {
            if !consumeChunk(chunk) {
                break
            }
        }
    } else {
        ticker := time.NewTicker(tickInterval)
        defer ticker.Stop()
        if lastChunkAt.IsZero() {
            lastChunkAt = streamStart
        }
        done := false
        for !done {
            select {
            case chunk, ok := <-ch:
                if !ok {
                    done = true
                    break
                }
                done = !consumeChunk(chunk)
            case <-ticker.C:
                if !watchdogTripped {
                    idle := time.Since(lastChunkAt)
                    if streamCfg.IdleTimeout > 0 && idle >= streamCfg.IdleTimeout {
                        slog.Warn("resumable stream idle watchdog tripped",
                            "sid", sid, "model", req.Model, "idle", idle, "threshold", streamCfg.IdleTimeout)
                        watchdogTripped = true
                        endReason = "watchdog_tripped"
                        liveCancel()
                        done = true
                        break
                    }
                    // Keepalive: bytes keep flowing so a slow-but-live upstream
                    // is not timed out by an intermediate proxy (restores #69's
                    // 15s keepalive the prior dead keepalivePing dropped).
                    if !writeKeepalive() {
                        // writeKeepalive already set clientGone; keep draining to
                        // buffer — a reconnect replays the tail.
                    }
                }
            }
        }
    }

    liveCancel()
    // Commit terminal frames before waking replay waiters as finalized, even
    // when the original client no longer has a writable connection.
    var usageFrame []byte
    if wantUsage && !isBridge {
        if data := terminalUsage.frame(endReason == "done"); len(data) != 0 {
            _, usageFrame = buf.Append(data)
        }
    }
    _, doneFrame := buf.Append([]byte("[DONE]"))
    buf.MarkFinalized()
    if ctx.Err() == nil {
        if len(usageFrame) != 0 {
            writeFrameClient(usageFrame)
        }
        writeFrameClient(doneFrame)
    }

    // Summary + metrics (mirrors plain handleStreamChat). watchdog_tripped is a
    // stall (RecordFailure nudges breaker); otherwise success. A client_gone
    // exit is NOT recorded as a failure — the generation completed for the
    // buffer, the client just left.
    func() {
        dur := time.Since(streamStart)
        firstTTFB := time.Duration(0)
        if !firstChunkAt.IsZero() {
            firstTTFB = firstChunkAt.Sub(streamStart)
        }
        lastIdle := time.Duration(0)
        if !lastChunkAt.IsZero() {
            lastIdle = time.Since(lastChunkAt)
        }
        slog.Info("resumable stream summary",
            "sid", sid, "model", req.Model, "provider", provider.Name(),
            "duration", dur, "chunks", chunkCount, "first_event_ttfb", firstTTFB,
            "last_event_idle", lastIdle, "end_reason", endReason, "client_gone", clientGone)
    }()
    if endReason == "watchdog_tripped" {
        observability.RecordRequest(string(decision.Backend), req.Model, "stall")
        s.recordOutcome(chatBreaker(req, decision), decision.NodeID, false)
    } else if endReason == "done" {
        observability.RecordRequest(string(decision.Backend), req.Model, "success")
        s.recordOutcome(chatBreaker(req, decision), decision.NodeID, true)
    } else {
        observability.RecordRequest(string(decision.Backend), req.Model, "error")
        s.recordOutcome(chatBreaker(req, decision), decision.NodeID, false)
    }
    switch endReason {
    case "done":
        s.recordCanaryTerminal(decision, req, true, nil, "")
    case "watchdog_tripped":
        s.recordCanaryTerminal(decision, req, true, context.DeadlineExceeded, "watchdog_tripped")
    default:
        s.recordCanaryTerminal(decision, req, true, errors.New("upstream closed without terminal marker"), "incomplete")
    }
    duration := time.Since(start).Seconds()
    observability.RecordDuration(string(decision.Backend), req.Model, duration)
    observability.RecordTokens("input", string(decision.Backend), budget.InputTokens)
    observability.RecordGenAITokens(observability.GenAISystemForBackend(string(decision.Backend)), req.Model, "input", budget.InputTokens)
    promptTokens := taskStreamPromptTokens(ctx, budget.InputTokens, reportedPromptTokens)
    if logEntry := middleware.GetRequestLog(ctx); logEntry != nil {
        s.stampRouteInfo(ctx, req, decision, provider.Name())
        logEntry.InputTokens = promptTokens
        logEntry.OutputTokens = outputTokens
        logEntry.TotalTokens = promptTokens + outputTokens
        if taskContextFromCtx(ctx).versioned {
            logEntry.CachedTokens = cachedTokens
        }
    }
    if s.latencyTracker != nil {
        s.latencyTracker.Record(provider.Name(), time.Duration(duration*float64(time.Second)))
    }
    // #847: settle the fair lease with the shared completion predicate —
    // finish_reason observed before the channel closed is a complete
    // generation even without [DONE] (#844 semantics). Must run on every
    // terminal path, including the non-done early return below.
    complete := streamUsageComplete(sawFinishReason, endReason)
    observeFairOutput(ctx, outputTokens)
    settleFairOutput(ctx, complete)
    // The resumable buffer owns delivery after a disconnect. Only the upstream
    // terminal markers, not the synthesized buffer trailer, prove completion.
    settlementBackend := taskSettlementProvider(ctx, string(decision.Backend), provider.Name())
    ctx = deferIncompleteTaskSettlement(ctx, complete || endReason == "done")
    if endReason != "done" {
        if endReason == "ch_closed_no_done" {
            endReason = "incomplete"
        }
        errorClass := endReason
        s.recordLLMOutcome(ctx, settlementBackend, req.Model, promptTokens, outputTokens, false, errorClass)
        return
    }
    // Cost tracking (#159: record + charge quota in one sink)
    s.recordLLMAndCharge(ctx, settlementBackend, req.Model, promptTokens, outputTokens)
    // Buffer is retained for the TTL reconnect window — NOT released here.
    // reapExpiredStreamBuffers evicts past-TTL entries.
}

// handleStreamResume is the GET /v1/messages/{stream_id}/events replay endpoint
// (issue #116). Honors Last-Event-ID (header) or ?last_event_id= (query) as the
// cursor "<sid>:<seq>"; replays buffered frames after the cursor, then drains
// new frames live until the stream finalizes. 404 when resume disabled or the
// stream is unknown/evicted. Auth + rate-limit via withMiddleware (same as
// /v1/messages). The replayed frames carry their original id lines so a further
// reconnect re-cites the latest cursor.
func (s *Server) handleStreamResume(w http.ResponseWriter, r *http.Request) {
    ctx := r.Context()
    // #770: Anthropic clients POST /v1/messages/count_tokens, which this
    // gateway does not implement — the request lands on the /v1/messages/
    // prefix route and 404s below, leaving model empty on the request-log
    // and correlation rows. Stamp the model from the body (best-effort)
    // before the 404 so those rows stay groupable. Response is unchanged.
    s.stampModelFromCountTokensBody(r)
    if s.streamBuffers == nil {
        http.NotFound(w, r)
        return
    }
    // Path: /v1/messages/{sid}/events (Anthropic namespace) OR
    // /v1/stream/{sid}/events (namespace-neutral, #139). Both map to the same
    // replay — the buffer key (sid) is protocol-independent (X-Request-ID).
    path := strings.TrimPrefix(r.URL.Path, "/v1/messages/")
    path = strings.TrimPrefix(path, "/v1/stream/")
    parts := strings.Split(path, "/")
    if len(parts) != 2 || parts[1] != "events" || parts[0] == "" {
        slog.Debug("stream resume: malformed path", "path", r.URL.Path)
        http.NotFound(w, r)
        return
    }
    sid := parts[0]
    buf := s.streamBuffers.Get(sid)
    if buf == nil {
        slog.Info("stream resume: unknown or evicted stream_id", "sid", sid)
        http.NotFound(w, r)
        return
    }

    // A1 (audit): only the principal that opened the stream may replay it. A
    // mismatch returns 403 (not 404) so the owner can tell eviction apart from
    // a permission problem; existence is not disclosed since Get() already
    // 404s unknown sids to everyone.
    requester := ""
    if p := middleware.PrincipalFromContext(ctx); p != nil {
        requester = p.Subject()
    }
    if owner := buf.Owner(); owner == "" || requester == "" || owner != requester {
        slog.Warn("stream resume: principal mismatch, refusing replay",
            "sid", sid, "owner", owner, "requester", requester)
        http.Error(w, `{"error":{"type":"permission_error","message":"stream belongs to another principal"}}`, http.StatusForbidden)
        return
    }

    // Cursor: Last-Event-ID header takes precedence; ?last_event_id= fallback;
    // empty = replay from the start.
    cursor := r.Header.Get("Last-Event-ID")
    if cursor == "" {
        cursor = r.URL.Query().Get("last_event_id")
    }
    afterSeq := 0
    if cursor != "" {
        if seq, cursorSID, ok := parseStreamCursor(cursor); ok && cursorSID == sid {
            afterSeq = seq
        } else if ok {
            // Cursor cites a different stream — replaying from start would
            // interleave foreign frames; refuse instead of guessing.
            slog.Warn("stream resume: cursor sid mismatch", "sid", sid, "cursor", cursor)
            http.Error(w, `{"error":{"type":"invalid_request_error","message":"Last-Event-ID cites a different stream"}}`, http.StatusBadRequest)
            return
        } else {
            slog.Warn("stream resume: unparseable Last-Event-ID, replaying from start", "sid", sid, "cursor", cursor)
        }
    }

    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("Connection", "keep-alive")
    w.Header().Set("X-Accel-Buffering", "no")
    w.Header().Set("X-Fusion-Stream-ID", sid)
    w.Header().Set("X-Fusion-Stream-Resume-URL", "/v1/stream/"+sid+"/events")
    flusher, canFlush := w.(http.Flusher)

    slog.Info("stream resume: replaying", "sid", sid, "after_seq", afterSeq, "finalized", buf.IsFinalized())

    // Phase 1: emit the buffered frames after the cursor immediately.
    frames := buf.FramesAfter(afterSeq)
    clientGone := false
    writeFrame := func(f streamEventFrame) bool {
        if _, err := w.Write(f.frame); err != nil {
            slog.Warn("stream resume: client write failed", "sid", sid, "seq", f.seq, "error", err)
            clientGone = true
            return false
        }
        if canFlush {
            flusher.Flush()
        }
        return true
    }
    for _, f := range frames {
        if !writeFrame(f) {
            break
        }
        afterSeq = f.seq
    }

    // Phase 2: live drain — wait for new frames until finalized, replaying each
    // batch. A finalized stream ends after the last buffered frame. Poll timeout
    // per round keeps the connection responsive to client disconnect (ctx).
    pollTimeout := 5 * time.Second
    for !clientGone && ctx.Err() == nil {
        newFrames, finalized := buf.WaitForNew(afterSeq, pollTimeout)
        for _, f := range newFrames {
            if !writeFrame(f) {
                clientGone = true
                break
            }
            afterSeq = f.seq
        }
        if finalized && len(newFrames) == 0 {
            break
        }
        if finalized {
            // Drain any straggler frames already captured, then end.
            continue
        }
    }
    slog.Info("stream resume: ended", "sid", sid, "last_seq", afterSeq, "client_gone", clientGone, "ctx_err", ctx.Err())
}

// parseStreamCursor parses "<sid>:<seq>" and returns the seq and the sid the
// cursor cites. Returns ok=false if the format is wrong (caller replays from
// start); ok=true with a sid that does not match the path sid is refused by
// the caller (audit A1).
func parseStreamCursor(cursor string) (int, string, bool) {
    idx := strings.LastIndex(cursor, ":")
    if idx < 0 {
        return 0, "", false
    }
    seq, err := strconv.Atoi(cursor[idx+1:])
    if err != nil || seq < 0 {
        return 0, "", false
    }
    return seq, cursor[:idx], true
}

// stampModelFromCountTokensBody (#770): a POST /v1/messages/count_tokens
// request falls through to the resume handler and 404s — the gateway has no
// count_tokens endpoint. Parse the body's model field (best-effort, capped
// read) and stamp it on the request-log entry so the request-log and
// correlation rows are not blank. No-op for any other path and for requests
// without a usable JSON body.
func (s *Server) stampModelFromCountTokensBody(r *http.Request) {
    if !strings.HasSuffix(r.URL.Path, "/count_tokens") {
        return
    }
    entry := middleware.GetRequestLog(r.Context())
    if entry == nil || r.Body == nil {
        return
    }
    body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
    if err != nil {
        slog.Debug("count_tokens model stamp: body read failed", "error", err)
        return
    }
    var probe struct {
        Model string `json:"model"`
    }
    if err := json.Unmarshal(body, &probe); err != nil || probe.Model == "" {
        slog.Debug("count_tokens model stamp: no model in body")
        return
    }
    entry.Model = probe.Model
    slog.Debug("count_tokens model stamped on log entry", "model", probe.Model)
}
