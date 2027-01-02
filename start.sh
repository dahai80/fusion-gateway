#!/bin/bash
# Fusion-Gateway — start/stop/restart/status/log
#
# Issue #344: fusion-supervisor manages every fusion-* service through
# `bash <repo>/start.sh <cmd>`; the gateway had no start.sh, so the
# supervisor's crash-recovery loop failed with "脚本不存在" and the gateway
# stayed down until manually restarted.
#
# Secrets (FUSION_GW_PG_DSN etc.) load from a .env file next to this script
# (KEY=VALUE lines, never committed — .gitignore covers it).

set -u

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR" || exit 1

# fusion-supervisor invokes this script from launchd, whose PATH has no
# homebrew — `go build` in ensure_binary died with "go: command not found"
# and crash recovery looped on RestartFailed while the gateway stayed down
# (2026-10-30 incident, same class as fusion-supervisor #77 pg_dump_bin).
export PATH="$PATH:/opt/homebrew/bin:/usr/local/bin"

PID_FILE="$SCRIPT_DIR/.fusion-gateway.pid"
LOG_DIR="$SCRIPT_DIR/logs"
STDOUT_LOG="$LOG_DIR/gateway.stdout.log"
# stdout log rotation: the gateway is appended to indefinitely (fd 1+2 both
# O_APPEND the same file), so an unattended instance grew the log to 1.6GB
# over ~2 months. Rotate past ROTATE_MAX_BYTES, keep the newest ROTATE_KEEP
# gzipped archives. Both overridable via env for testing.
ROTATE_MAX_BYTES="${FUSION_GW_LOG_MAX_BYTES:-104857600}"
ROTATE_KEEP="${FUSION_GW_LOG_KEEP:-5}"
BINARY="$SCRIPT_DIR/fusion-gateway"
CONFIG="${FUSION_GW_CONFIG:-$SCRIPT_DIR/config.yaml}"
HEALTH_URL="${FUSION_GW_HEALTH_URL:-http://127.0.0.1:11432/healthz}"

mkdir -p "$LOG_DIR"

# Load .env (FUSION_GW_PG_DSN etc.). Real env wins over the file.
# fusion-supervisor strips the stale inherited MLX credential before invoking
# this script (fusion-supervisor#208), allowing the current service file to
# supply the rotated value without weakening config conflict validation.
if [ -f "$SCRIPT_DIR/.env" ]; then
    while IFS='=' read -r key value; do
        case "$key" in
            ''|\#*) continue ;;
        esac
        if [ -z "${!key:-}" ]; then
            export "$key=$value"
        fi
    done < "$SCRIPT_DIR/.env"
    echo "Loaded env from $SCRIPT_DIR/.env"
fi

get_pid() {
    if [ -f "$PID_FILE" ]; then
        local pid
        pid="$(cat "$PID_FILE" 2>/dev/null)"
        if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
            echo "$pid"
            return 0
        fi
        rm -f "$PID_FILE"
    fi
    return 1
}

# Preflight: persistence.enabled=true needs the DSN env, otherwise the
# gateway exits fatally at startup (by design — fail visibly). Refuse to
# start here with a loud message instead of a start/die crash loop.
check_persistence_dsn() {
    if [ ! -f "$CONFIG" ]; then
        echo "ERROR: config not found: $CONFIG" >&2
        exit 1
    fi
    local enabled
    enabled="$(awk '/^persistence:/{f=1;next} /^[^ ]/{f=0} f && /enabled:/{print $2; exit}' "$CONFIG")"
    if [ "$enabled" = "true" ] && [ -z "${FUSION_GW_PG_DSN:-}" ]; then
        echo "ERROR: persistence.enabled=true in $CONFIG but FUSION_GW_PG_DSN is empty." >&2
        echo "       Set it in $SCRIPT_DIR/.env (never committed) or export it before start." >&2
        exit 1
    fi
}

ensure_binary() {
    # #401: also rebuild when the source is newer than the binary. Without
    # this, `start.sh restart` after a `git pull` kept running the previous
    # binary while reporting a successful restart.
    # Versioned release artifacts are immutable. Rebuilding one from this
    # checkout could silently replace reviewed code with unrelated dirty files.
    if [ -x "$BINARY" ]; then
        case "$("$BINARY" --version 2>/dev/null)" in
            "fusion-gateway dev "*) ;;
            "fusion-gateway "*) return 0 ;;
        esac
    fi
    # Only this checkout's packages determine staleness. Other worktrees and
    # runtime evidence may contain newer Go files but are never build inputs.
    if [ ! -x "$BINARY" ]; then
        echo "Binary missing, building..."
    elif find "$SCRIPT_DIR/cmd" "$SCRIPT_DIR/internal" -name '*.go' -newer "$BINARY" -print -quit | grep -q .; then
        echo "Source newer than binary, rebuilding..."
    else
        return 0
    fi
    # R4: stamp the binary identity from this checkout's git state so
    # --version and the startup log report what is running, not "dev".
    # Outside a git checkout (tarball deploy) fall back to plain build.
    local_ldflags=""
    if git -C "$SCRIPT_DIR" rev-parse --git-dir >/dev/null 2>&1; then
        stamp_ver="$(git -C "$SCRIPT_DIR" describe --tags --always --match 'v*' 2>/dev/null || echo dev)"
        stamp_commit="$(git -C "$SCRIPT_DIR" rev-parse --short HEAD 2>/dev/null || echo unknown)"
        local_ldflags="-X main.version=$stamp_ver -X main.commit=$stamp_commit"
    fi
    if ! go build -ldflags "$local_ldflags" -o "$BINARY" ./cmd/gateway; then
        echo "ERROR: build failed" >&2
        exit 1
    fi
}

# Preflight strictly validates the active file without changing it or its
# last-good backup. Recovery belongs to the normal service boot path only.
# Exit 78 (EX_CONFIG) lets fusion-supervisor distinguish config-fatal from a
# crash and avoids launching a blue-green handover from a discarded edit.
check_config() {
    # #1030: pass the selected file via --config, not positionally — the
    # boolean --check-config flag ignores positional args and would
    # validate the default config.yaml instead of the FUSION_GW_CONFIG
    # override (normal launch and blue-green handover both use --config).
    if ! "$BINARY" --check-config --config "$CONFIG"; then
        echo "ERROR: config check failed for $CONFIG" >&2
        echo "       Fix the active file; preflight does not restore or quarantine it." >&2
        echo "       Inspect existing config.yaml.corrupt-* copies for earlier recovery events." >&2
        exit 78
    fi
}

# Port the gateway serves on, derived from HEALTH_URL (default 11432).
gw_port() {
    echo "$HEALTH_URL" | sed -n 's|.*:\([0-9][0-9]*\)/.*|\1|p'
}

# PID currently listening on the port. -sTCP:LISTEN is mandatory — bare
# `lsof -ti :PORT` also matches outbound sockets and returns the wrong PID.
listener_pid() {
    lsof -ti ":$(gw_port)" -sTCP:LISTEN 2>/dev/null | head -1
}

# #401 follow-up: the stop wait must outlast the gateway's own drain window
# (server.graceful_shutdown_timeout, 30s when unset) plus the ~10s
# persistence-sink flush that runs after it. A flat 35s SIGKILLed a healthy
# drain mid-flight and cut exactly the streams the drain exists to save.
stop_wait_seconds() {
    local drain
    drain="$(awk '/^server:/{f=1;next} /^[^ ]/{f=0} f && /graceful_shutdown_timeout:/{gsub(/[^0-9]/,"",$2); print $2; exit}' "$CONFIG" 2>/dev/null)"
    [ -n "$drain" ] || drain=30
    echo $((drain + 15))
}

# #401: adopt a gateway that is already serving on the port but was not
# started by this script (fusion-supervisor relaunch). Writes the pidfile so
# stop/status keep governing the real process. Only our own binary is adopted:
# anything else stays a foreign listener and is reported as such.
adopt_listener() {
    local pid cmd
    pid="$(listener_pid 2>/dev/null)" || return 1
    [ -n "$pid" ] || return 1
    cmd="$(ps -p "$pid" -o command= 2>/dev/null)" || return 1
    case "$cmd" in
        "$BINARY"*) ;;
        *) return 1 ;;
    esac
    echo "$pid" > "$PID_FILE"
    echo "Adopted running Fusion-Gateway (PID $pid, relaunched outside start.sh)"
    return 0
}

# #409: registry self-check. architecture/port-registry.yaml is the single
# source of truth for service ports (CI enforces it via check-ports.py, but a
# hand-edited config bypassing CI could point the gateway at a port that
# belongs to another fusion-* service). Refuse to start unless this service's
# port is registered under its own name. A missing registry file only warns —
# a standalone checkout (not the monorepo) must still start.
check_port_registry() {
    local service registry
    service="fusion-gateway"
    registry="${FUSION_REGISTRY:-$HOME/fusion/architecture/port-registry.yaml}"
    if [ ! -f "$registry" ]; then
        echo "WARNING: port-registry.yaml not found at $registry — registry self-check skipped" >&2
        return 0
    fi
    # Extract the service's own block (2-space service key until the next
    # 2-space key) — a flat grep -A window would also see the NEXT service's
    # port line and accept a port that belongs to a sibling.
    if ! awk -v svc="  ${service}:" -v port="$(gw_port)" '
        $0 == svc { inblk = 1; next }
        inblk && /^  [^ ]/ { inblk = 0 }
        inblk && $0 ~ "^    port: " port "$" { found = 1; exit }
        END { exit found ? 0 : 1 }
    ' "$registry"; then
        if [ "${FUSION_SKIP_REGISTRY_CHECK:-}" != "1" ]; then
            echo "ERROR: port $(gw_port) is not registered for ${service} in $registry." >&2
            echo "       Fix the HEALTH_URL port or register it in port-registry.yaml" >&2
            echo "       (FUSION_SKIP_REGISTRY_CHECK=1 bypasses — use only for local tests)." >&2
            exit 1
        fi
        echo "WARNING: registry check bypassed (FUSION_SKIP_REGISTRY_CHECK=1)" >&2
    fi
}

# Rotate stdout log when it exceeds ROTATE_MAX_BYTES. Archives are
# gzipped and pruned to the newest ROTATE_KEEP. Safe to call any time:
# with a live gateway the child holds an O_APPEND fd, so mv would only
# rename the inode it keeps writing to — copytruncate instead (lines
# written between cp and truncate are lost; acceptable for stdout logs).
rotate_log() {
    local size stamp
    size="$(stat -f %z "$STDOUT_LOG" 2>/dev/null)" || size=0
    size="${size:-0}"
    if [ "$size" -lt "$ROTATE_MAX_BYTES" ]; then
        return 0
    fi
    stamp="$(date +%Y%m%d-%H%M%S)"
    if get_pid > /dev/null 2>&1; then
        echo "Rotating stdout log (live, copytruncate): $size bytes"
        cp -p "$STDOUT_LOG" "$STDOUT_LOG.$stamp" || return 1
        : > "$STDOUT_LOG"
    else
        echo "Rotating stdout log: $size bytes"
        mv "$STDOUT_LOG" "$STDOUT_LOG.$stamp" || return 1
        touch "$STDOUT_LOG"
    fi
    # Gzip in the background — a multi-GB archive takes a while and must
    # not block start()/rotate. Prune runs inside the same subshell AFTER
    # gzip finishes, so the archive count always includes the new one
    # (pruning before it renames to .gz leaves ROTATE_KEEP+1 behind).
    # #1031: prune via glob, not `ls | xargs rm` — each expanded name is a
    # separate quoted word, so spaces in paths cannot split arguments. The
    # zero-padded stamp makes lexical glob order equal chronological order
    # (oldest first), so the first count-ROTATE_KEEP entries are the ones
    # to drop.
    (
        gzip -f "$STDOUT_LOG.$stamp" || exit 1
        set -- "$STDOUT_LOG".*.gz
        [ -e "$1" ] || exit 0
        count=$#
        keep=$((count - ROTATE_KEEP))
        [ "$keep" -le 0 ] && exit 0
        i=0
        for f in "$@"; do
            i=$((i + 1))
            [ "$i" -le "$keep" ] || continue
            rm -f -- "$f"
        done
    ) &
    return 0
}

start() {
    rotate_log
    if pid="$(get_pid)"; then
        if curl -sf -m 2 "$HEALTH_URL" > /dev/null 2>&1; then
            echo "Fusion-Gateway already running (PID $pid)"
            return 0
        fi
        # #449: PID alive but /healthz not serving. Two cases, both previously
        # mis-handled as "already running" (return 0, start nothing):
        #   1. draining after SIGTERM — the graceful drain keeps the process
        #      alive up to graceful_shutdown_timeout while the port may already
        #      be free, so no replacement ever started and the outage lasted
        #      the whole drain window (2026-11-01 22:50 incident).
        #   2. a concurrent start.sh still bringing the server up.
        # Wait for the process to exit (then start a replacement), to turn
        # healthy (concurrent start won — treat as already running), or to
        # outlive the bound (fail loudly rather than duplicate).
        local wait_s
        wait_s="$(stop_wait_seconds)"
        echo "PID $pid alive but $HEALTH_URL not serving — draining or starting; waiting up to ${wait_s}s..."
        for _ in $(seq 1 "$wait_s"); do
            if ! kill -0 "$pid" 2>/dev/null; then
                break
            fi
            if curl -sf -m 2 "$HEALTH_URL" > /dev/null 2>&1; then
                echo "Fusion-Gateway already running (PID $pid)"
                return 0
            fi
            sleep 1
        done
        if kill -0 "$pid" 2>/dev/null; then
            echo "ERROR: PID $pid still alive after ${wait_s}s and not serving." >&2
            echo "       Refusing to start a duplicate. Investigate (kill $pid, or fix $HEALTH_URL) and retry." >&2
            exit 1
        fi
        echo "Drained process exited; starting replacement."
        rm -f "$PID_FILE"
    fi
    # #401: fusion-supervisor relaunches the gateway the instant it exits, so
    # `restart` (stop; start) can reach here while the replacement is still
    # coming up. Adopt it before treating the port as foreign-owned.
    if adopt_listener; then
        return 0
    fi
    # #356: a foreign process on the port makes the health probe lie — the
    # spawned child dies on bind failure while the foreign process answers
    # /healthz, so start() used to report "healthy" for a dead PID. Refuse
    # to start instead, naming the PID to kill.
    if foreign="$(listener_pid)" && [ -n "$foreign" ]; then
        echo "ERROR: port $(gw_port) is already held by PID $foreign (not started via start.sh)." >&2
        echo "       Stop it first: kill $foreign" >&2
        exit 1
    fi
    check_port_registry
    check_persistence_dsn
    ensure_binary
    check_config
    echo "Starting Fusion-Gateway (config: $CONFIG)..."
    nohup "$BINARY" --config "$CONFIG" >> "$STDOUT_LOG" 2>&1 &
    echo $! > "$PID_FILE"
    # Wait for /healthz up to 60s (auto_start of fusion-mlx can take a while)
    for _ in $(seq 1 60); do
        if ! kill -0 "$(cat "$PID_FILE")" 2>/dev/null; then
            # #401: our child lost the startup race (fusion-supervisor got
            # there first and now holds the instance lock, so the loser exits
            # with EX_TEMPFAIL). The winner is the gateway on the port — adopt
            # it rather than reporting a failure and leaving no pidfile, which
            # made `status` claim "not running" for a serving gateway.
            for _ in $(seq 1 10); do
                adopt_listener && return 0
                sleep 1
            done
            echo "ERROR: process died during startup. Last log lines:" >&2
            tail -10 "$STDOUT_LOG" >&2
            rm -f "$PID_FILE"
            exit 1
        fi
        if curl -sf "$HEALTH_URL" > /dev/null 2>&1; then
            # #356: health answered — confirm OUR child is the listener, not
            # a process that grabbed the port between preflight and bind.
            local child listener
            child="$(cat "$PID_FILE")"
            listener="$(listener_pid)"
            if [ "$listener" != "$child" ]; then
                # #401: the preflight adoption ran before the spawn, so a
                # supervisor relaunch landing between the preflight and the
                # bind still leaves us with a loser child and no pidfile —
                # while a healthy gateway serves the port. Adopt it when the
                # listener is our own binary; a foreign one stays an error.
                if adopt_listener; then
                    return 0
                fi
                echo "ERROR: $HEALTH_URL answered but the listener is PID ${listener:-?}, not the spawned PID $child." >&2
                echo "       The child likely failed to bind. Kill ${listener:-the foreign PID} and retry." >&2
                exit 1
            fi
            echo "Started (PID $child) — healthy at $HEALTH_URL"
            return 0
        fi
        sleep 1
    done
    echo "WARNING: process alive but $HEALTH_URL not healthy after 60s — check $STDOUT_LOG"
    return 0
}

stop() {
    local pid
    if ! pid="$(get_pid)"; then
        echo "Fusion-Gateway is not running"
        return 0
    fi
    local wait_s
    wait_s="$(stop_wait_seconds)"
    echo "Stopping Fusion-Gateway (PID $pid, waiting up to ${wait_s}s for in-flight requests)..."
    kill -TERM "$pid" 2>/dev/null || true
    for _ in $(seq 1 "$wait_s"); do
        if ! kill -0 "$pid" 2>/dev/null; then
            rm -f "$PID_FILE"
            echo "Stopped (graceful)"
            warn_foreign_listener
            return 0
        fi
        sleep 1
    done
    echo "Force stopping..."
    kill -9 "$pid" 2>/dev/null || true
    rm -f "$PID_FILE"
    echo "Stopped (forced)"
    warn_foreign_listener
}

# #356: after stop, the port may still be held by an externally started
# process the pidfile never governed — surface it so the next start()'s
# preflight failure is not a surprise.
warn_foreign_listener() {
    local foreign
    if foreign="$(listener_pid)" && [ -n "$foreign" ]; then
        echo "WARNING: port $(gw_port) is still held by PID $foreign (not started via start.sh)." >&2
        echo "         Stop it first: kill $foreign" >&2
    fi
}

status() {
    local pid
    if pid="$(get_pid)"; then
        echo "Fusion-Gateway running (PID $pid)"
        if curl -sf "$HEALTH_URL" > /dev/null 2>&1; then
            echo "Health: OK ($HEALTH_URL)"
        else
            echo "Health: FAIL ($HEALTH_URL)"
            echo "Note: alive but not serving — draining after SIGTERM, or wedged."
        fi
        return 0
    fi
    # #401: a serving gateway with no pidfile is "running", not "not running".
    if adopt_listener > /dev/null; then
        echo "Fusion-Gateway running (PID $(cat "$PID_FILE"), adopted: not started via start.sh)"
        if curl -sf "$HEALTH_URL" > /dev/null 2>&1; then
            echo "Health: OK ($HEALTH_URL)"
        else
            echo "Health: FAIL ($HEALTH_URL)"
            echo "Note: alive but not serving — draining after SIGTERM, or wedged."
        fi
        return 0
    fi
    echo "Fusion-Gateway is not running"
    return 1
}

log() {
    tail -n "${1:-50}" -f "$STDOUT_LOG"
}

# server.reuse_port from config.yaml — gates the blue-green restart path
# (#776). Same awk block-parse shape as stop_wait_seconds.
reuse_port_enabled() {
    [ "$(awk '/^server:/{f=1;next} /^[^ ]/{f=0} f && /reuse_port:/{gsub(/[^a-z]/,"",$2); print $2; exit}' "$CONFIG" 2>/dev/null)" = "true" ]
}

# Blue-green restart (#776): boot the replacement while the old process still
# serves (requires server.reuse_port: true — both processes hold the port via
# SO_REUSEPORT), wait until the new pid owns a listener and /healthz answers,
# then TERM the old pid so its graceful drain completes in-flight requests.
# Any handover failure falls back to the classic stop;start flow — degraded to
# the historical outage, never to a dead gateway.
restart_bluegreen() {
    ensure_binary || { echo "ERROR: build failed, no restart" >&2; exit 78; }
    check_config
    local old_pid new_pid i
    old_pid="$(get_pid 2>/dev/null)" || old_pid=""
    if [ -z "$old_pid" ]; then
        echo "No running gateway to hand over from; plain start."
        start
        return
    fi
    echo "Blue-green restart: spawning handover instance (old PID $old_pid keeps serving)..."
    FUSION_GW_HANDOVER=1 nohup "$BINARY" --config "$CONFIG" >> "$STDOUT_LOG" 2>&1 &
    new_pid=$!
    # Wait for the new process to bind (lsof lists it alongside the old one)
    # and for the health endpoint to answer. 120s covers persistence-sink
    # init + discovery register on a cold boot.
    for _ in $(seq 1 120); do
        if ! kill -0 "$new_pid" 2>/dev/null; then
            echo "WARNING: handover instance died during boot (PID $new_pid); falling back to stop;start" >&2
            stop
            start
            return
        fi
        if lsof -ti ":$(gw_port)" -sTCP:LISTEN 2>/dev/null | grep -q "^${new_pid}$" \
           && curl -sf -m 2 "$HEALTH_URL" > /dev/null 2>&1; then
            break
        fi
        sleep 1
    done
    if ! lsof -ti ":$(gw_port)" -sTCP:LISTEN 2>/dev/null | grep -q "^${new_pid}$"; then
        echo "WARNING: handover instance not serving after 120s; falling back to stop;start" >&2
        kill "$new_pid" 2>/dev/null || true
        stop
        start
        return
    fi
    echo "Handover instance serving (PID $new_pid); draining old (PID $old_pid)..."
    kill -TERM "$old_pid" 2>/dev/null || true
    local wait_s
    wait_s="$(stop_wait_seconds)"
    for _ in $(seq 1 "$wait_s"); do
        kill -0 "$old_pid" 2>/dev/null || break
        sleep 1
    done
    if kill -0 "$old_pid" 2>/dev/null; then
        echo "WARNING: old gateway (PID $old_pid) still alive after ${wait_s}s; killing" >&2
        kill -9 "$old_pid" 2>/dev/null || true
    fi
    echo "$new_pid" > "$PID_FILE"
    echo "Blue-green restart complete (new PID $new_pid, zero-listener-gap)"
}

case "${1:-start}" in
    start)   start ;;
    stop)    stop ;;
    # Build before stopping: fusion-supervisor relaunches the moment the
    # process exits, so stopping first would let it resurrect the old binary.
    # #776: with server.reuse_port the restart goes blue-green instead —
    # the replacement binds alongside the old process and the old one drains
    # only after the new instance is healthy.
    restart)
        if reuse_port_enabled; then
            restart_bluegreen
        else
            ensure_binary; stop; start
        fi
        ;;
    status)  status ;;
    log)     shift; log "$@" ;;
    rotate)  rotate_log ;;
    *)
        echo "Usage: $0 {start|stop|restart|status|log [N]|rotate}" >&2
        exit 1
        ;;
esac
