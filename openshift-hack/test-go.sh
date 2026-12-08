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

# CI mounts TMPDIR on a 12Gi memory-backed volume. With a cold build cache,
# go test keeps every compiled package's objdir in its work dir until it exits,
# which no longer fits there. Keep the go command's scratch space on disk.
# The path must stay short: tests create unix sockets under it (108 byte limit).
export GOTMPDIR="${GOTMPDIR:-$(mktemp -d /tmp/gotmp.XXXXXX)}"

make test
