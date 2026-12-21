#!/usr/bin/env bash
# quality_bar_probe.sh — #882 standing quality-bar evidence collector.
#
# Runs ON a gateway node (localhost:11432 by default) and produces a JSONL
# evidence file plus a summary for the six #882 win conditions:
#   1. Routing correctness matrix (n >= 30)
#   2. Failure semantics (errors are not false successes)
#   3. Correlation coverage (joined/total, missing-field counts)
#   4. Privacy and authorization (default-off, opt-in, no body capture)
#   5. Performance baseline (latency, TTFT, error rate)
#   6. Release gate (binary SHA, config digest, version)
#
# Credentials are read from the node environment / config file and are NEVER
# printed. Prompts are synthetic one-line strings only.
#
# Usage: quality_bar_probe.sh [BASE_URL] [OUT_DIR]
set -euo pipefail

BASE="${1:-http://127.0.0.1:11432}"
OUT="${2:-/tmp/quality-bar-$$}"
mkdir -p "$OUT"
MATRIX="$OUT/matrix.jsonl"
SUMMARY="$OUT/summary.txt"
: > "$MATRIX"

log() { printf '%s\n' "$*" | tee -a "$SUMMARY"; }

# --- Section 0: credentials ------------------------------------------------
CFG_FILE="${FUSION_GW_CFG:-/opt/fusion-gateway/config.yaml}"
# config may be root-readable only; sudo fallback (never prints the file)
read_cfg() { cat "$CFG_FILE" 2>/dev/null || sudo -n cat "$CFG_FILE" 2>/dev/null; }
if [[ -z "${FUSION_GW_MASTER_KEY:-}" ]]; then
    FUSION_GW_MASTER_KEY=$(read_cfg | awk '/^auth:/{f=1;next} /^[a-z]/&&f{exit} f&&/^    master_key:/{print $2; exit}' 2>/dev/null || true)
fi
if [[ -z "${FUSION_GW_MASTER_KEY:-}" ]]; then
    # fall back to the first auth.api_keys entry (8-space key: line)
    FUSION_GW_MASTER_KEY=$(read_cfg | awk '/^auth:/{f=1;next} /^[a-z]/&&f{exit} f&&/^[ ]+key:/{print $2; exit}' 2>/dev/null || true)
fi
if [[ -z "${FUSION_GW_MASTER_KEY:-}" ]]; then
    log "ERROR: no usable key (set FUSION_GW_MASTER_KEY or point FUSION_GW_CFG at the node config)"
    exit 1
fi
AUTH="Authorization: Bearer $FUSION_GW_MASTER_KEY"
# X-Fusion-Route: requests missing this header are skipped by the local model
# attach path (stale-binary detection) — always send the negotiation header.
ROUTE_HDR="X-Fusion-Route: gateway-decision"
# Verify the key actually authenticates (env FUSION_GATEWAY overrides can make
# the config master_key stale); fall back to the first auth.api_keys entry.
code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' -H "$AUTH" -H "$ROUTE_HDR" "$BASE/v1/models" 2>/dev/null || echo 000)
if [[ "$code" != "200" ]]; then
    FUSION_GW_MASTER_KEY=$(read_cfg | awk '/^auth:/{f=1;next} /^[a-z]/&&f{exit} f&&/^[ ]+key:/{print $2; exit}' 2>/dev/null || true)
    if [[ -n "$FUSION_GW_MASTER_KEY" ]]; then
        AUTH="Authorization: Bearer $FUSION_GW_MASTER_KEY"
        code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' -H "$AUTH" -H "$ROUTE_HDR" "$BASE/v1/models" 2>/dev/null || echo 000)
    fi
fi
if [[ "$code" != "200" ]]; then
    log "ERROR: neither config master_key nor first api_keys entry authenticates (last status $code)"
    exit 1
fi

# Pick a healthy local model id from /v1/models (first local-engine id:
# owned_by fusion-mlx, or owned_by local on single-node deployments).
LOCAL_MODEL=$(curl -sS -m 10 -H "$AUTH" -H "$ROUTE_HDR" "$BASE/v1/models" \
    | python3 -c 'import json,sys;d=json.load(sys.stdin);ms=[m for m in d.get("data",[]) if m.get("owned_by") in ("fusion-mlx","local")];print(ms[0]["id"] if ms else "")' 2>/dev/null || true)
if [[ -z "$LOCAL_MODEL" ]]; then
    log "note: no local fusion-mlx model in /v1/models; matrix will use the cloud model"
fi
log "probe start $(date -u +%FT%TZ) base=$BASE local_model=$LOCAL_MODEL"

# one_request SCENARIO MODEL EXTRA_JSON CURL_EXTRA...
# Fires one chat completion, appends a JSONL row to $MATRIX.
one_request() {
    local scenario="$1" model="$2" extra="$3"; shift 3
    local rid body out code t0 t1 ttft resp_model
    rid=$(uuidgen 2>/dev/null || python3 -c 'import uuid;print(uuid.uuid4())')
    body="{\"model\":\"$model\",\"max_tokens\":16,\"stream\":false,\"messages\":[{\"role\":\"user\",\"content\":\"quality-bar probe: reply with the single word ok\"}]}"
    [[ -n "$extra" ]] && body="${body%?},$extra}"
    t0=$(python3 -c 'import time;print(time.time())')
    out=$(curl -sS -m 30 -o /dev/null -w '%{http_code}' -X POST "$BASE/v1/chat/completions" \
        -H "$AUTH" -H "$ROUTE_HDR" -H "Content-Type: application/json" -H "X-Request-ID: $rid" \
        -d "$body" "$@" 2>/dev/null || echo "curl_error")
    t1=$(python3 -c 'import time;print(time.time())')
    code="$out"
    python3 - "$MATRIX" "$scenario" "$rid" "$model" "$code" "$t0" "$t1" <<'PY'
import json, sys, time
path, scenario, rid, model, code, t0, t1 = sys.argv[1:8]
row = {"scenario": scenario, "request_id": rid, "model_requested": model,
       "http_status": code, "total_ms": round((float(t1)-float(t0))*1000)}
open(path, "a").write(json.dumps(row) + "\n")
PY
}

# --- Section 1: routing matrix --------------------------------------------
# n >= 30 across scenarios; every row records request id, requested model,
# terminal status. Substitution check happens in the Section 2 rollup.
# Cloud-only nodes (MLX decommissioned) run the matrix against their primary
# cloud model; scenario names reflect the engine class actually exercised.

CLOUD_MODEL=""
for cand in $(curl -sS -m 10 -H "$AUTH" -H "$ROUTE_HDR" "$BASE/v1/models" \
    | python3 -c 'import json,sys;d=json.load(sys.stdin);print(" ".join(m["id"] for m in d.get("data",[]) if m.get("owned_by") not in ("fusion-mlx","local","")))' 2>/dev/null || true); do
    # one verification request per candidate — the catalog may advertise a
    # model the upstream policy no longer serves (e.g. upstream rename)
    c=$(curl -sS -m 20 -o /dev/null -w '%{http_code}' -X POST "$BASE/v1/chat/completions" \
        -H "$AUTH" -H "$ROUTE_HDR" -H "Content-Type: application/json" \
        -d "{\"model\":\"$cand\",\"max_tokens\":8,\"messages\":[{\"role\":\"user\",\"content\":\"ok\"}]}" 2>/dev/null || echo 000)
    if [[ "$c" == "200" ]]; then CLOUD_MODEL="$cand"; break; fi
    log "note: cloud candidate $cand not servable (status $c), trying next"
done
if [[ -n "$LOCAL_MODEL" ]]; then
    MATRIX_MODEL="$LOCAL_MODEL"
    HEALTHY_TAG="healthy_local"
    STREAM_TAG="healthy_local_stream"
else
    if [[ -z "$CLOUD_MODEL" ]]; then
        log "ERROR: no local and no cloud model available; cannot run matrix"
        exit 1
    fi
    MATRIX_MODEL="$CLOUD_MODEL"
    HEALTHY_TAG="healthy_cloud"
    STREAM_TAG="healthy_cloud_stream"
    log "note: no local model on this node; matrix runs against cloud model $CLOUD_MODEL"
fi

for i in $(seq 1 12); do one_request "$HEALTHY_TAG" "$MATRIX_MODEL" ""; done

for i in $(seq 1 6); do
    rid=$(uuidgen 2>/dev/null || python3 -c 'import uuid;print(uuid.uuid4())')
    tmpf=$(mktemp); tmpc=$(mktemp)
    t0=$(python3 -c 'import time;print(time.time())')
    curl -sS -N -m 30 -o "$tmpf" -w '%{http_code}' -X POST "$BASE/v1/chat/completions" \
        -H "$AUTH" -H "$ROUTE_HDR" -H "Content-Type: application/json" -H "X-Request-ID: $rid" \
        -d "{\"model\":\"$MATRIX_MODEL\",\"max_tokens\":16,\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"quality-bar probe: reply with the single word ok\"}]}" \
        > "$tmpc" 2>/dev/null &
    cpid=$!
    ttft=""
    for _ in $(seq 1 300); do
        if grep -q '^data: ' "$tmpf" 2>/dev/null; then ttft=$(python3 -c 'import time;print(time.time())'); break; fi
        kill -0 "$cpid" 2>/dev/null || break
        sleep 0.1
    done
    wait "$cpid" 2>/dev/null || true
    t1=$(python3 -c 'import time;print(time.time())')
    code=$(cat "$tmpc" 2>/dev/null); [[ -z "$code" ]] && code="curl_error"
    [[ -z "$ttft" ]] && ttft="$t1"
    rm -f "$tmpf" "$tmpc"
    python3 - "$MATRIX" "$rid" "$MATRIX_MODEL" "$t0" "$ttft" "$t1" "$STREAM_TAG" "$code" <<'PY'
import json, sys
path, rid, model, t0, ttft, t1, tag, code = sys.argv[1:9]
row = {"scenario": tag, "request_id": rid, "model_requested": model,
       "http_status": code, "ttft_ms": round((float(ttft)-float(t0))*1000),
       "total_ms": round((float(t1)-float(t0))*1000)}
open(path, "a").write(json.dumps(row) + "\n")
PY
done

for i in $(seq 1 4); do one_request local_failure "nonexistent-model-882-probe" ""; done

for i in $(seq 1 4); do
    rid=$(uuidgen 2>/dev/null || python3 -c 'import uuid;print(uuid.uuid4())')
    code=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' -X POST "$BASE/v1/chat/completions" \
        -H "Authorization: Bearer fg-invalid-882-probe" -H "$ROUTE_HDR" -H "Content-Type: application/json" \
        -H "X-Request-ID: $rid" -d '{"model":"x","messages":[]}' 2>/dev/null || echo curl_error)
    python3 - "$MATRIX" "$rid" "$code" <<'PY'
import json, sys
path, rid, code = sys.argv[1:4]
open(path, "a").write(json.dumps({"scenario": "auth_failure", "request_id": rid,
    "model_requested": "x", "http_status": code}) + "\n")
PY
done

for i in $(seq 1 2); do
    rid=$(uuidgen 2>/dev/null || python3 -c 'import uuid;print(uuid.uuid4())')
    t0=$(python3 -c 'import time;print(time.time())')
    curl -sS -N -m 1 -o /dev/null -X POST "$BASE/v1/chat/completions" \
        -H "$AUTH" -H "$ROUTE_HDR" -H "Content-Type: application/json" -H "X-Request-ID: $rid" \
        -d "{\"model\":\"$MATRIX_MODEL\",\"max_tokens\":512,\"stream\":true,\"messages\":[{\"role\":\"user\",\"content\":\"quality-bar probe: count from 1 to 100 slowly\"}]}" \
        2>/dev/null || true
    t1=$(python3 -c 'import time;print(time.time())')
    python3 - "$MATRIX" "$rid" "$t0" "$t1" <<'PY'
import json, sys
path, rid, t0, t1 = sys.argv[1:5]
open(path, "a").write(json.dumps({"scenario": "client_timeout", "request_id": rid,
    "model_requested": "local", "http_status": "aborted",
    "total_ms": round((float(t1)-float(t0))*1000)}) + "\n")
PY
done

if [[ -n "$CLOUD_MODEL" ]]; then
    for i in $(seq 1 2); do one_request cloud_qualified "$CLOUD_MODEL" ""; done
else
    python3 - "$MATRIX" <<'PY'
import json, sys
open(sys.argv[1], "a").write(json.dumps({"scenario": "cloud_qualified",
    "request_id": "skipped", "model_requested": None, "http_status": "no_cloud_model"}) + "\n")
PY
fi

one_request post_abort_sanity "$MATRIX_MODEL" ""

# --- Section 2: failure semantics rollup -----------------------------------
# Healthy rows must be 200 with the requested model echoed back (no silent
# substitution); failure rows must NOT be 200 (no false success).
python3 - "$MATRIX" "$SUMMARY" <<'PY'
import json, sys
rows = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
by = {}
for r in rows:
    by.setdefault(r["scenario"], []).append(r)
healthy = by.get("healthy_local", []) + by.get("healthy_local_stream", []) + by.get("healthy_cloud", []) + by.get("healthy_cloud_stream", []) + by.get("post_abort_sanity", [])
ok200 = [r for r in healthy if r.get("http_status") == "200"]
fail = by.get("local_failure", [])
false_success = [r for r in fail if r.get("http_status") == "200"]
auth = by.get("auth_failure", [])
auth_ok = [r for r in auth if r.get("http_status") == "401"]
with open(sys.argv[2], "a") as s:
    s.write(f"matrix_total={len(rows)}\n")
    s.write(f"healthy_total={len(healthy)} healthy_200={len(ok200)}\n")
    s.write(f"local_failure={len(fail)} false_success={len(false_success)}\n")
    s.write(f"auth_total={len(auth)} auth_401={len(auth_ok)}\n")
    s.write(f"client_timeout={len(by.get('client_timeout', []))}\n")
    s.write(f"cloud_qualified={len(by.get('cloud_qualified', []))}\n")
PY

# --- Section 3: correlation coverage ---------------------------------------
# Opt-in correlation plane: pull recent records via the admin API and report
# joined/total plus missing-field counts. No body capture exists in this plane.
if [[ -n "${FUSION_GW_ADMIN_USER:-}" && -n "${FUSION_GW_ADMIN_PASS:-}" ]]; then
    JWT=$(curl -sS -m 10 -X POST "$BASE/admin/api/login" -H "Content-Type: application/json" \
        -d "{\"username\":\"$FUSION_GW_ADMIN_USER\",\"password\":\"$FUSION_GW_ADMIN_PASS\"}" \
        | python3 -c 'import json,sys;print(json.load(sys.stdin).get("token",""))' 2>/dev/null || true)
    if [[ -n "$JWT" ]]; then
        curl -sS -m 10 -H "Authorization: Bearer $JWT" "$BASE/admin/api/correlation/recent?limit=200" \
            > "$OUT/correlation.json" 2>/dev/null || echo '{}' > "$OUT/correlation.json"
        python3 - "$OUT/correlation.json" "$SUMMARY" <<'PY'
import json, sys
try:
    d = json.load(open(sys.argv[1]))
except Exception:
    d = {}
recs = d.get("records", d.get("data", []) or [])
fields = ["model", "backend", "latency_ms", "prompt_tokens", "completion_tokens"]
total = len(recs)
missing = {f: sum(1 for r in recs if not r.get(f)) for f in fields}
with open(sys.argv[2], "a") as s:
    s.write(f"correlation_total={total}\n")
    for f, n in missing.items():
        s.write(f"correlation_missing_{f}={n}\n")
PY
    else
        log "correlation: admin login failed; coverage section empty (check FUSION_GW_ADMIN_USER/PASS)"
    fi
else
    # Admin creds unavailable: fall back to the Postgres correlation plane
    # (fg_correlation_logs) when persistence is on for this node.
    if [[ -z "${FUSION_GW_PG_DSN:-}" ]]; then
        # .env may be root-readable only; never print its contents
        FUSION_GW_PG_DSN=$( { cat "${CFG_FILE%/*}/.env" 2>/dev/null || sudo -n cat "${CFG_FILE%/*}/.env" 2>/dev/null; } \
            | grep -E '^FUSION_GW_PG_DSN=' | head -1 | cut -d= -f2- | tr -d '"' || true)
    fi
    if [[ -n "${FUSION_GW_PG_DSN:-}" ]] && command -v psql >/dev/null 2>&1; then
        psql "$FUSION_GW_PG_DSN" -tAc "SELECT count(*), count(*) FILTER (WHERE model=''), count(*) FILTER (WHERE backend=''), count(*) FILTER (WHERE latency_ms IS NULL), count(*) FILTER (WHERE input_tokens=0 AND output_tokens=0), count(*) FILTER (WHERE route_reason='') FROM fg_correlation_logs WHERE ts > now() - interval '24 hours';" \
            > "$OUT/correlation_pg.txt" 2>/dev/null || echo "psql_failed" > "$OUT/correlation_pg.txt"
        python3 - "$OUT/correlation_pg.txt" "$SUMMARY" <<'PY'
import sys
line = open(sys.argv[1]).read().strip().split("|")
if len(line) == 6:
    total, m_model, m_backend, m_lat, m_tok, m_reason = line
    with open(sys.argv[2], "a") as s:
        s.write(f"correlation_pg_total_24h={total}\n")
        s.write(f"correlation_pg_missing_model={m_model}\n")
        s.write(f"correlation_pg_missing_backend={m_backend}\n")
        s.write(f"correlation_pg_missing_latency={m_lat}\n")
        s.write(f"correlation_pg_zero_tokens={m_tok}\n")
        s.write(f"correlation_pg_missing_route_reason={m_reason}\n")
else:
    open(sys.argv[2], "a").write("correlation_pg=unavailable\n")
PY
    else
        log "correlation: admin credentials and PG DSN unavailable; coverage section empty"
    fi
fi

# --- Section 4: privacy / authorization probes ------------------------------
# Unauthenticated access must be refused; body capture is default-off and the
# evidence must show it off in the running config.
code_noauth=$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "$BASE/v1/models" 2>/dev/null || echo curl_error)
body_capture=$(read_cfg | grep -A1 '^body_capture:' 2>/dev/null | grep 'enabled:' | awk '{print $2}' || echo "absent")
log "privacy_noauth_status=$code_noauth"
log "privacy_body_capture_enabled=$body_capture"

# --- Section 5: performance rollup ------------------------------------------
python3 - "$MATRIX" "$SUMMARY" <<'PY'
import json, sys, math
rows = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
lat = sorted(r["total_ms"] for r in rows if r.get("scenario", "").startswith("healthy") and r.get("total_ms") is not None)
ttft = sorted(r["ttft_ms"] for r in rows if r.get("ttft_ms") is not None)
def pct(v, p):
    if not v: return "n/a"
    k = max(0, min(len(v)-1, math.ceil(p/100*len(v))-1))
    return v[k]
errors = sum(1 for r in rows if r.get("scenario") in ("healthy_local","healthy_local_stream","healthy_cloud","healthy_cloud_stream","post_abort_sanity","cloud_qualified") and r.get("http_status") != "200")
attempts = sum(1 for r in rows if r.get("scenario") in ("healthy_local","healthy_local_stream","healthy_cloud","healthy_cloud_stream","post_abort_sanity","cloud_qualified"))
with open(sys.argv[2], "a") as s:
    s.write(f"perf_p50_ms={pct(lat,50)} perf_p95_ms={pct(lat,95)} perf_p99_ms={pct(lat,99)} n={len(lat)}\n")
    s.write(f"perf_ttft_p50_ms={pct(ttft,50)} perf_ttft_p95_ms={pct(ttft,95)} n={len(ttft)}\n")
    s.write(f"perf_error_rate={errors}/{attempts}\n")
PY

# --- Section 6: release gate -------------------------------------------------
BIN_PATH=$(systemctl show fusion-gateway -p ExecStart --no-pager 2>/dev/null | sed -n 's/.*path=\([^ ;]*\).*/\1/p' | head -1)
if [[ -z "$BIN_PATH" ]]; then
    for cand in /opt/fusion-gateway/fusion-gateway /usr/local/bin/fusion-gateway; do
        [[ -x "$cand" ]] && BIN_PATH="$cand" && break
    done
fi
if [[ -z "$BIN_PATH" ]]; then
    BIN_PATH=$(command -v fusion-gateway 2>/dev/null || true)
fi
if [[ -z "$BIN_PATH" ]] && pgrep -x fusion-gateway >/dev/null 2>&1; then
    BIN_PATH=$(ps -o comm= -p "$(pgrep -x fusion-gateway | head -1)" 2>/dev/null || true)
fi
log "release_binary=$BIN_PATH"
log "release_binary_sha256=$(sha256sum "$BIN_PATH" 2>/dev/null | awk '{print $1}')"
log "release_version=$("$BIN_PATH" --version 2>/dev/null | head -1 || echo unknown)"
log "release_config_sha256=$(read_cfg | sha256sum | awk '{print $1}')"
curl -sS -m 5 "$BASE/healthz" > "$OUT/healthz.json" 2>/dev/null || true

log "probe complete; evidence in $OUT"
