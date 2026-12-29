#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
log_dir="$repo_root/.superpowers/sdd/2026-12-21-trustworthy-analytics/e2e"
mkdir -p "$log_dir"
run_id="$(date -u +%Y%m%dT%H%M%SZ)-$$"
log_file="$log_dir/$run_id.log"
work_dir="$(mktemp -d /tmp/fusion-gateway-e2e.XXXXXXXX)"
chmod 700 "$work_dir"
cluster="$work_dir/postgres"
socket_dir="$work_dir/socket"
mkdir -p "$socket_dir" "$work_dir/data" "$work_dir/reports"
chmod 700 "$socket_dir" "$work_dir/data"
gateway_pid=""
upstream_pid=""
pg_started=false
python_bin="/Users/dahai/fusion/.venv/bin/python"
if [[ ! -x "$python_bin" ]]; then
    python_bin="$(command -v python3)"
fi
if [[ "$(uname -s)" == "Darwin" ]]; then
    playwright_browsers_path="$HOME/Library/Caches/ms-playwright"
else
    playwright_browsers_path="$HOME/.cache/ms-playwright"
fi

cleanup() {
    status=$?
    trap - EXIT INT TERM
    set +e
    if [[ -n "$gateway_pid" ]]; then
        kill -TERM "$gateway_pid" 2>/dev/null
        for _ in {1..50}; do
            kill -0 "$gateway_pid" 2>/dev/null || break
            sleep 0.1
        done
        kill -KILL "$gateway_pid" 2>/dev/null
        wait "$gateway_pid" 2>/dev/null
    fi
    if [[ -n "$upstream_pid" ]]; then
        kill -TERM "$upstream_pid" 2>/dev/null
        wait "$upstream_pid" 2>/dev/null
    fi
    if [[ "$pg_started" == true ]]; then
        "$pg_bin/pg_ctl" -D "$cluster" -m immediate -w stop >>"$log_file" 2>&1
    fi
    rm -rf "$work_dir"
    printf 'disposable E2E log: %s\n' "$log_file"
    exit "$status"
}
trap cleanup EXIT INT TERM

if [[ -n "${FUSION_GW_TEST_PG_BIN:-}" ]]; then
    pg_bin="$FUSION_GW_TEST_PG_BIN"
elif command -v pg_config >/dev/null 2>&1; then
    pg_bin="$(pg_config --bindir)"
else
    pg_bin=""
fi
for binary in initdb postgres pg_ctl psql; do
    if [[ -z "$pg_bin" || ! -x "$pg_bin/$binary" ]]; then
        candidate="$(command -v "$binary" || true)"
        if [[ -n "$candidate" ]]; then
            pg_bin="$(dirname "$candidate")"
        fi
    fi
    if [[ -z "$pg_bin" || ! -x "$pg_bin/$binary" ]]; then
        printf 'required PostgreSQL binary not found: %s\n' "$binary" | tee -a "$log_file" >&2
        exit 69
    fi
done

postgres_port="$("$python_bin" -I "$repo_root/scripts/test-postgres-port.py")"
gateway_port="$("$python_bin" -I "$repo_root/scripts/test-postgres-port.py")"
upstream_port="$("$python_bin" -I "$repo_root/scripts/test-postgres-port.py")"
while [[ "$gateway_port" == "$postgres_port" ]]; do
    gateway_port="$("$python_bin" -I "$repo_root/scripts/test-postgres-port.py")"
done
while [[ "$upstream_port" == "$postgres_port" || "$upstream_port" == "$gateway_port" ]]; do
    upstream_port="$("$python_bin" -I "$repo_root/scripts/test-postgres-port.py")"
done
admin_password="$("$python_bin" -I -c 'import secrets; print("E2E-" + secrets.token_hex(24))')"
jwt_secret="$("$python_bin" -I -c 'import secrets; print(secrets.token_hex(32))')"
master_key="$("$python_bin" -I -c 'import secrets; print("e2e-" + secrets.token_hex(32))')"
dsn="host=127.0.0.1 port=$postgres_port user=$(id -un) dbname=postgres sslmode=disable"

{
    printf 'starting owned PostgreSQL on loopback port %s\n' "$postgres_port"
    export LC_ALL=C
    "$pg_bin/initdb" -D "$cluster" --auth=trust --no-sync --encoding=UTF8 --locale=C
    "$pg_bin/pg_ctl" -D "$cluster" -l "$log_dir/$run_id-postgres.log" -w -o "-p $postgres_port -k $socket_dir -c listen_addresses=127.0.0.1" start
} >>"$log_file" 2>&1
pg_started=true

cat >"$work_dir/config.yaml" <<EOF
server:
    host: 127.0.0.1
    port: $gateway_port
    log_level: info
    auto_start:
        enabled: false
network:
    tier: local
routing:
    mode: local
    default_model: fixture-model
backends:
    fusion-mlx:
        type: fusion-mlx
        base_url: http://127.0.0.1:$upstream_port
        api_key: ""
        timeout: 15s
        enabled: true
        models:
            - fixture-model
store:
    backend: sqlite
    data_dir: $work_dir/data
auth:
    enabled: true
    passthrough: false
    master_key: $master_key
    api_keys: []
admin:
    enabled: true
    users:
        admin: $admin_password
    jwt_secret: $jwt_secret
    config_mutation_lock: true
hardware:
    enabled: false
hot_reload:
    enabled: false
persistence:
    enabled: true
    postgres:
        dsn_env: FUSION_GW_TEST_E2E_DSN
        max_open_conns: 4
        max_idle_conns: 2
        conn_timeout_secs: 5
    queue:
        capacity: 64
        batch_size: 1
        flush_interval_ms: 20
    capture:
        request_body: true
        response_body: true
        strip_auth_fields: false
        image_placeholder: false
        stream_chunks: false
observability:
    log_format: text
    metrics_enabled: false
    audit_log_enabled: false
    otel_enabled: false
EOF
chmod 600 "$work_dir/config.yaml"

env -i PATH="$PATH" HOME="$work_dir" TMPDIR="${TMPDIR:-/tmp}" PLAYWRIGHT_BROWSERS_PATH="$playwright_browsers_path" \
    "$python_bin" -I "$repo_root/scripts/test-insights-e2e-fixtures.py" serve --port "$upstream_port" \
    >>"$log_dir/$run_id-upstream.log" 2>&1 &
upstream_pid=$!

for _ in {1..100}; do
    if curl --silent --fail --max-time 1 "http://127.0.0.1:$upstream_port/fixture" >/dev/null 2>&1; then
        break
    fi
    if ! kill -0 "$upstream_pid" 2>/dev/null; then
        printf 'fake upstream exited during startup\n' | tee -a "$log_file" >&2
        exit 1
    fi
    sleep 0.1
done

(
    cd "$repo_root"
    go build -o "$work_dir/gateway" ./cmd/gateway
) >>"$log_file" 2>&1

env -i PATH="$PATH" HOME="$work_dir" TMPDIR="${TMPDIR:-/tmp}" PLAYWRIGHT_BROWSERS_PATH="$playwright_browsers_path" \
    FUSION_GW_TEST_E2E_DSN="$dsn" \
    "$work_dir/gateway" -config "$work_dir/config.yaml" \
    >>"$log_dir/$run_id-gateway.log" 2>&1 &
gateway_pid=$!

healthy=false
for _ in {1..300}; do
    if curl --silent --fail --max-time 1 "http://127.0.0.1:$gateway_port/healthz" >/dev/null 2>&1; then
        healthy=true
        break
    fi
    if ! kill -0 "$gateway_pid" 2>/dev/null; then
        printf 'disposable gateway exited during startup\n' | tee -a "$log_file" >&2
        exit 1
    fi
    sleep 0.1
done
if [[ "$healthy" != true ]]; then
    printf 'disposable gateway did not become healthy\n' | tee -a "$log_file" >&2
    exit 1
fi

"$python_bin" -I "$repo_root/scripts/test-insights-e2e-fixtures.py" seed \
    --psql "$pg_bin/psql" --dsn "$dsn" >>"$log_file" 2>&1

printf 'disposable gateway and fake upstream are healthy\n' | tee -a "$log_file"
printf 'playwright specifications: %s\n' "${*:-tests/infrastructure.spec.js tests/09-investigation.spec.js}" >>"$log_file"

status=0
if [[ $# -gt 0 ]]; then
    (
        cd "$repo_root/tests/e2e"
        env -i PATH="$PATH" HOME="$work_dir" TMPDIR="${TMPDIR:-/tmp}" PLAYWRIGHT_BROWSERS_PATH="$playwright_browsers_path" \
            FG_BASE="http://127.0.0.1:$gateway_port" \
            FG_CONFIG="$work_dir/config.yaml" \
            FG_DISPOSABLE_HARNESS="$work_dir" \
            FG_ADMIN_USER=admin \
            FG_ADMIN_PASS="$admin_password" \
            FG_REPLAY_PROBE_URL="http://127.0.0.1:$upstream_port/fixture" \
            ./node_modules/.bin/playwright test "$@"
    ) >>"$log_file" 2>&1 || status=$?
else
    (
        cd "$repo_root/tests/e2e"
        env -i PATH="$PATH" HOME="$work_dir" TMPDIR="${TMPDIR:-/tmp}" PLAYWRIGHT_BROWSERS_PATH="$playwright_browsers_path" \
            FG_BASE="http://127.0.0.1:$gateway_port" \
            FG_CONFIG="$work_dir/config.yaml" \
            FG_DISPOSABLE_HARNESS="$work_dir" \
            FG_ADMIN_USER=admin \
            FG_ADMIN_PASS="$admin_password" \
            FG_REPLAY_PROBE_URL="http://127.0.0.1:$upstream_port/fixture" \
            ./node_modules/.bin/playwright test tests/infrastructure.spec.js tests/09-investigation.spec.js
    ) >>"$log_file" 2>&1 || status=$?
fi
command tail -n 100 "$log_file"
exit "$status"
