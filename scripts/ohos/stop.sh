#!/bin/sh
# Thin wrapper: delegates to the shared ohos lifecycle script.
# Keeps `sh scripts/ohos/stop.sh` working per docs/ohos.md.
exec "$(dirname "$0")/start.sh" stop
