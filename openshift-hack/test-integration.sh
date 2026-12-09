#!/usr/bin/env bash

# shellcheck source=openshift-hack/lib/init.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/init.sh"
# shellcheck source=openshift-hack/integration-diag.sh
source "${OS_ROOT}/openshift-hack/integration-diag.sh"

integration_diag::pin_etcd || echo "integration-diag: etcd pin failed" >&2
./hack/install-etcd.sh
PATH="${OS_ROOT}/third_party/etcd:${PATH}"

ARTIFACTS="${ARTIFACTS:-/tmp/artifacts}"
mkdir -p "${ARTIFACTS}"

export KUBERNETES_SERVICE_HOST=
export KUBE_JUNIT_REPORT_DIR="${ARTIFACTS}"
export KUBE_KEEP_VERBOSE_TEST_OUTPUT=y
# The KUBE_RACE variable has existed for ~5 years but does not appear to have
# functioned prior to https://github.com/kubernetes/kubernetes/pull/132053
# (about three months before the time of writing). Upstream has marked it as an
# optional test in a separate job due to known failures
# (https://github.com/kubernetes/test-infra/pull/34908), so temporarily disabling
# here as well.
# export KUBE_RACE=-race
export KUBE_TEST_ARGS='-p 8'
export LOG_LEVEL=4
export PATH

# Diagnostics are best effort: their failure must not change the job outcome.
integration_diag::start || echo "integration-diag: sampler start failed" >&2
rc=0
make test-integration || rc=$?
integration_diag::stop || echo "integration-diag: sampler stop failed" >&2
if [[ "${rc}" -ne 0 ]]; then
	echo "make test-integration exited with status ${rc}" >&2
fi
exit "${rc}"
