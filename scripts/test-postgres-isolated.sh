#!/usr/bin/env bash
set -euo pipefail

if [[ $# -eq 0 ]]; then
    printf 'usage: %s [go test arguments...]\n' "$0" >&2
    exit 64
fi

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
log_dir="$repo_root/.superpowers/sdd/2026-12-21-trustworthy-analytics/postgres"
mkdir -p "$log_dir"
run_id="$(date -u +%Y%m%dT%H%M%SZ)-$$"
log_file="$log_dir/$run_id.log"

if [[ -n "${FUSION_GW_TEST_PG_BIN:-}" ]]; then
    pg_bin="$FUSION_GW_TEST_PG_BIN"
elif command -v pg_config >/dev/null 2>&1; then
    pg_bin="$(pg_config --bindir)"
else
    pg_bin=""
fi

for binary in initdb postgres pg_ctl; do
    if [[ -z "$pg_bin" || ! -x "$pg_bin/$binary" ]]; then
        pg_bin="$(dirname "$(command -v "$binary" || true)")"
    fi
    if [[ -z "$pg_bin" || ! -x "$pg_bin/$binary" ]]; then
        printf 'required PostgreSQL binary not found: %s\n' "$binary" | tee -a "$log_file" >&2
        exit 69
    fi
done

work_dir="$(mktemp -d "${TMPDIR:-/tmp}/fusion-gateway-pgtest.XXXXXXXX")"
cluster="$work_dir/cluster"
socket_dir="$work_dir/socket"
mkdir -p "$socket_dir"
chmod 700 "$work_dir" "$socket_dir"
port="$(python3 -I "$repo_root/scripts/test-postgres-port.py")"

cleanup() {
    status=$?
    trap - EXIT INT TERM
    if [[ -d "$cluster" ]]; then
        "$pg_bin/pg_ctl" -D "$cluster" -m immediate -w stop >>"$log_file" 2>&1 || true
    fi
    rm -rf "$work_dir"
    printf '%s\n' "--- isolated PostgreSQL log ---"
    command tail -n 80 "$log_file"
    printf 'isolated PostgreSQL log: %s\n' "$log_file"
    exit "$status"
}
trap cleanup EXIT INT TERM

{
    printf 'starting disposable loopback-only PostgreSQL on port %s\n' "$port"
    "$pg_bin/initdb" -D "$cluster" --auth=trust --no-sync --encoding=UTF8
    # Equivalent postgresql.conf setting: listen_addresses = '127.0.0.1'
    "$pg_bin/pg_ctl" -D "$cluster" -l "$log_dir/$run_id-server.log" -w -o "-p $port -k $socket_dir -c listen_addresses=127.0.0.1" start
} >>"$log_file" 2>&1

export FUSION_GW_TEST_POSTGRES_DSN="host=127.0.0.1 port=$port user=$(id -un) dbname=postgres sslmode=disable"
"$@" >>"$log_file" 2>&1
status=$?
set +e
printf '%s\n' "--- test output ---"
command tail -n 80 "$log_file"
exit "$status"
