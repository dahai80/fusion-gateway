#!/bin/sh
# Thin wrapper: delegates to the shared ohos lifecycle script.
exec "$(dirname "$0")/start.sh" status
