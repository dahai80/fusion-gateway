#!/bin/sh
# Fusion-Gateway lifecycle for HarmonyOS NEXT (鸿蒙) devices.
#
# Device shells are mksh/toybox — POSIX sh only, no bashisms, no /proc-based
# pid checks (use kill -0). The gateway binary is the GOOS=linux static build
# produced by scripts/build-ohos.sh; push the dist/ohos/ tree to the device,
# chmod +x, then run these scripts from that directory.
#
# Health check targets the registered fusion-gateway port 11432 (fixed=true in
# architecture/port-registry.yaml — do not change).

set -u

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# start.sh lives in <deploy>/scripts/ohos/ — the deploy root is two levels up.
BASE_DIR="$(dirname "$(dirname "$SCRIPT_DIR")")"
cd "$BASE_DIR"

# Device shells (hdc shell) run with HOME=/root, which the shell uid cannot
# write. The gateway derives several default paths from HOME (filelog mirror
# dir, harness WAL); redirect HOME to the deploy dir so every default lands
# somewhere writable. Config keys (store.data_dir, observability.log_file)
# are already relative to the deploy dir.
export HOME="$BASE_DIR"

PID_FILE="$BASE_DIR/.gateway.pid"
LOG_DIR="$BASE_DIR/logs"
LOG_FILE="$LOG_DIR/gateway.stdout.log"
BINARY="$BASE_DIR/gateway"
CONFIG="${FUSION_GW_CONFIG:-$BASE_DIR/config.ohos.yaml}"
HEALTH_URL="${FUSION_GW_HEALTH_URL:-http://127.0.0.1:11432/healthz}"

mkdir -p "$LOG_DIR"

get_pid() {
    if [ -f "$PID_FILE" ]; then
        pid=$(cat "$PID_FILE" 2>/dev/null)
        if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
            echo "$pid"
            return 0
        fi
        rm -f "$PID_FILE"
    fi
    return 1
}

# HarmonyOS NEXT device images ship toybox without curl/wget/nc, so the
# on-device probe degrades to a process-liveness wait; the authoritative
# health check is done from the host over `hdc fport tcp:<hostport> tcp:11432`
# (docs/ohos.md smoke test).
wait_healthy() {
    i=0
    while [ "$i" -lt 30 ]; do
        if command -v curl >/dev/null 2>&1; then
            if curl -sf -o /dev/null "$HEALTH_URL" 2>/dev/null; then
                return 0
            fi
        else
            pid=$(get_pid 2>/dev/null) || return 1
        fi
        sleep 1
        i=$((i + 1))
    done
    return 1
}

case "${1:-start}" in
    start)
        if pid=$(get_pid); then
            echo "fusion-gateway already running (pid $pid)"
            exit 0
        fi
        if [ ! -x "$BINARY" ]; then
            echo "ERROR: binary not found or not executable: $BINARY" >&2
            echo "       build it with scripts/build-ohos.sh and push dist/ohos/ to the device" >&2
            exit 1
        fi
        if [ ! -f "$CONFIG" ]; then
            echo "ERROR: config not found: $CONFIG" >&2
            exit 1
        fi
        nohup "$BINARY" --config "$CONFIG" >>"$LOG_FILE" 2>&1 &
        # gateway.log itself is written by the gateway (observability.log_file);
        # this file captures only the launcher's stderr (e.g. nohup failures).
        echo $! >"$PID_FILE"
        echo "fusion-gateway starting (pid $(cat "$PID_FILE"))"
        if wait_healthy; then
            echo "fusion-gateway healthy at $HEALTH_URL"
        else
            echo "WARNING: /healthz not reachable after 30s — check $LOG_FILE" >&2
            exit 1
        fi
        ;;
    stop)
        if pid=$(get_pid); then
            kill -TERM "$pid" 2>/dev/null
            i=0
            while kill -0 "$pid" 2>/dev/null && [ "$i" -lt 15 ]; do
                sleep 1
                i=$((i + 1))
            done
            if kill -0 "$pid" 2>/dev/null; then
                echo "gateway did not exit after SIGTERM, sending SIGKILL" >&2
                kill -KILL "$pid" 2>/dev/null
            fi
            rm -f "$PID_FILE"
            echo "fusion-gateway stopped"
        else
            echo "fusion-gateway not running"
        fi
        ;;
    restart)
        "$0" stop
        "$0" start
        ;;
    status)
        if pid=$(get_pid); then
            if curl -sf -o /dev/null "$HEALTH_URL" 2>/dev/null; then
                echo "fusion-gateway running (pid $pid), healthy"
            else
                echo "fusion-gateway running (pid $pid), health check FAILED"
                exit 1
            fi
        else
            echo "fusion-gateway not running"
            exit 1
        fi
        ;;
    log)
        tail -n "${2:-50}" "$LOG_FILE"
        ;;
    *)
        echo "usage: $0 {start|stop|restart|status|log [lines]}"
        exit 1
        ;;
esac
