#!/usr/bin/env bash

# shellcheck source=openshift-hack/lib/init.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/init.sh"

ARTIFACTS="${ARTIFACTS:-/tmp/artifacts}"
mkdir -p "${ARTIFACTS}"

export KUBERNETES_SERVICE_HOST=
export KUBE_JUNIT_REPORT_DIR="${ARTIFACTS}"
export KUBE_KEEP_VERBOSE_TEST_OUTPUT=y
export KUBE_RACE=-race
export KUBE_TEST_ARGS='-p 8'
export KUBE_TIMEOUT='--timeout=360s'

# --- DEBUG ONLY (do not merge): log how full the unit job's TMPDIR gets ---
# Logging only; job behavior is unchanged (go's work dir stays on the 12Gi
# memory-backed TMPDIR). Writes /tmp/volume usage and the size of go's
# go-build work dirs every 15s to the job artifacts.
( while true; do
    echo "$(date -u +%T) tmpvolume_kb=$(df -k /tmp/volume 2>/dev/null | awk 'NR==2{print $3}') gobuild_kb=$(du -sk /tmp/volume/go-build* 2>/dev/null | awk '{s+=$1} END{print s+0}')"
    sleep 15
  done ) > "${ARTIFACTS}/disk-usage.log" 2>&1 &
# --- END DEBUG ---

make test
