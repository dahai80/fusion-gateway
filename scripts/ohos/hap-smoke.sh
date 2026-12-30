#!/bin/sh
# One-shot smoke test for the HAP carrier shell on a real HarmonyOS device.
#
# Prerequisites:
#   - device connected over USB and visible to `hdc list targets`
#   - signed HAP built: hap/fusion-gateway-shell/entry/build/default/outputs/default/entry-default-signed.hap
#
# Usage: sh scripts/ohos/hap-smoke.sh
#
# The script installs the HAP, launches the ability, then polls /healthz for
# up to 120s — during that window the user must tap "Start gateway" in the
# app UI. It never closes the port forward silently on failure (fail-visible).

set -u

HDC="${HDC:-/Applications/DevEco-Studio.app/Contents/sdk/default/openharmony/toolchains/hdc}"
REPO_ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
HAP="$REPO_ROOT/hap/fusion-gateway-shell/entry/build/default/outputs/default/entry-default-signed.hap"
BUNDLE="com.fusion.gateway.harmonyos"
ABILITY="EntryAbility"
# Device-side port is fixed at 11432 (port-registry). The host-side forward port
# defaults to 11632 (registered one-shot experiment range 11600-11699) so a
# local development gateway already listening on host:11432 never produces a
# false-positive healthz 200 (fport would fail to bind and curl would hit the
# local process instead of the device).
DEVICE_PORT=11432
HOST_PORT="${HOST_PORT:-11632}"

fail() {
    echo "SMOKE FAIL: $1" >&2
    exit 1
}

[ -f "$HAP" ] || fail "signed HAP not found at $HAP (run hvigor assembleHap first)"
[ -x "$HDC" ] || [ -f "$HDC" ] || fail "hdc not found at $HDC (override with HDC=...)"

TARGETS=$("$HDC" list targets 2>/dev/null)
case "$TARGETS" in
    *Empty*|"") fail "no hdc target visible — reconnect USB, unlock screen, allow debugging" ;;
esac
echo "targets: $TARGETS"

echo "== install $HAP =="
"$HDC" install -r "$HAP" || fail "hdc install failed"

echo "== launch $BUNDLE/$ABILITY =="
"$HDC" shell "aa start -a $ABILITY -b $BUNDLE" || fail "aa start failed"

echo "== fport tcp:$HOST_PORT -> tcp:$DEVICE_PORT =="
"$HDC" fport tcp:$HOST_PORT tcp:$DEVICE_PORT || fail "hdc fport failed"
trap '"$HDC" fport rm tcp:$HOST_PORT tcp:$DEVICE_PORT >/dev/null 2>&1' EXIT

echo "== poll /healthz (up to 120s) — tap 'Start gateway' in the app now =="
i=0
code=000
while [ $i -lt 60 ]; do
    code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 2 "http://127.0.0.1:$HOST_PORT/healthz" 2>/dev/null)
    [ "$code" = "200" ] && break
    i=$((i + 2))
    sleep 2
done

if [ "$code" = "200" ]; then
    echo "== healthz 200 — fetching body =="
    curl -s --max-time 3 "http://127.0.0.1:$HOST_PORT/healthz"
    echo
    echo "SMOKE PASS"
    exit 0
fi

fail "healthz never reached 200 within 120s (last code $code). Check app logs: hdc shell \"hilog | grep GatewayManager\" and sandbox log files/gateway.stdout.log"
