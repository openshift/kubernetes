#!/usr/bin/env bash

# Diagnostic-only telemetry for the integration job: an allowlisted settings
# dump plus a bounded background sampler of cgroup CPU/pressure and the
# existing loopback etcd metrics, written under ${ARTIFACTS}/integration-diag.
# Nothing here changes the tests, their flags or the job's exit status, and no
# environment beyond the explicit allowlist is printed. The etcd families are a
# filtered subset of what kube::etcd::start_scraping already saves every 30 s;
# sampling them every few seconds lets them line up with individual subtests
# that last only 3-6 s. Sourced directly by openshift-hack/test-integration.sh
# (not from openshift-hack/lib) so the diagnostic patch stays self-contained.
#
# Knobs (all optional):
#   INTEGRATION_DIAG=0                     disable settings dump and sampler
#                                          (the etcd pin below is independent)
#   INTEGRATION_DIAG_INTERVAL=5            seconds between samples (>= 1)
#   INTEGRATION_DIAG_MAX_SAMPLES=2000      hard cap on samples (bounds file size)
#   INTEGRATION_DIAG_ETCD_VERSION=3.7.3    common etcd pin for A/B runs when
#                                          ETCD_VERSION is unset; "tree-default"
#                                          keeps hack/lib/etcd.sh's default

INTEGRATION_DIAG_PID=""
INTEGRATION_DIAG_OUT=""
INTEGRATION_DIAG_ETCD_FAMILIES='etcd_server_request_duration_seconds|etcd_disk_wal_fsync_duration_seconds|etcd_disk_backend_commit_duration_seconds|etcd_server_proposals_committed_total|etcd_server_proposals_failed_total|etcd_server_slow_apply_total|etcd_server_slow_read_indexes_total|etcd_mvcc_db_total_size_in_bytes|etcd_debugging_mvcc_keys_total|grpc_server_handled_total|process_cpu_seconds_total|process_resident_memory_bytes'

function integration_diag::enabled() {
	[[ "${INTEGRATION_DIAG:-1}" != "0" ]]
}

# Must run before hack/install-etcd.sh so install, the minimum-version check and
# the run all see the same version.
function integration_diag::pin_etcd() {
	local pin="${INTEGRATION_DIAG_ETCD_VERSION:-3.7.3}"
	if [[ -n "${ETCD_VERSION:-}" ]]; then
		echo "integration-diag: ETCD_VERSION=${ETCD_VERSION} (set by caller)"
	elif [[ "${pin}" == "tree-default" ]]; then
		echo "integration-diag: ETCD_VERSION unset, using hack/lib/etcd.sh default"
	else
		export ETCD_VERSION="${pin}"
		echo "integration-diag: ETCD_VERSION=${ETCD_VERSION} (common A/B pin; INTEGRATION_DIAG_ETCD_VERSION=tree-default to disable)"
	fi
}

# Resolves this process's own cgroup v2 directory. With a private cgroup
# namespace /proc/self/cgroup reads "0::/"; without one it holds the full path,
# and /sys/fs/cgroup itself would be the whole node.
function integration_diag::cgroup_dir() {
	local rel
	[[ -r /sys/fs/cgroup/cgroup.controllers ]] || return 0
	rel="$(sed -n 's/^0:://p' /proc/self/cgroup 2>/dev/null)"
	if [[ -n "${rel}" && -r "/sys/fs/cgroup${rel%/}/cpu.stat" ]]; then
		echo "/sys/fs/cgroup${rel%/}"
	fi
}

function integration_diag::settings() {
	local cg v f
	cg="$(integration_diag::cgroup_dir)"
	echo "date_utc=$(date -u +%FT%TZ)"
	echo "kernel=$(uname -r)"
	echo "nproc=$(nproc)"
	echo "cpu_model=$(grep -m1 'model name' /proc/cpuinfo | cut -d: -f2- | sed 's/^ *//')"
	echo "mem_total_kib=$(awk '/MemTotal/{print $2}' /proc/meminfo)"
	for v in GOMAXPROCS GOTOOLCHAIN GOFLAGS FORCE_HOST_GO KUBE_TEST_ARGS KUBE_TIMEOUT KUBE_RACE KUBE_INTEGRATION_TEST_MAX_CONCURRENCY ETCD_VERSION LOG_LEVEL; do
		echo "env.${v}=${!v-<unset>}"
	done
	echo "repo.go_version_file=$(cat "${OS_ROOT}/.go-version" 2>/dev/null || echo none)"
	echo "repo.go_mod_go=$(awk '/^go /{print $2; exit}' "${OS_ROOT}/go.mod")"
	# shellcheck disable=SC2016 # the sed pattern matches a literal ${ETCD_VERSION:-...}
	echo "repo.etcd_default=$(sed -n 's/^ETCD_VERSION=\${ETCD_VERSION:-\(.*\)}$/\1/p' "${OS_ROOT}/hack/lib/etcd.sh")"
	# hack/lib/golang.sh keeps a caller-set GOTOOLCHAIN other than "auto";
	# otherwise openshift-hack/lib/init.sh's FORCE_HOST_GO=1 makes it use the
	# builder Go (GOTOOLCHAIN=local). Running from / avoids a go.mod-driven
	# toolchain switch while printing it.
	local toolchain="${GOTOOLCHAIN:-auto}"
	[[ "${toolchain}" == "auto" ]] && toolchain=local
	echo "effective_go=$( (cd / && GOTOOLCHAIN="${toolchain}" go version) 2>/dev/null || echo unavailable) (GOTOOLCHAIN=${toolchain})"
	echo "etcd_path=$(command -v etcd || echo none)"
	echo "etcd_version=$(etcd --version 2>/dev/null | awk '/etcd Version/{print $3}')"
	if [[ -n "${cg}" ]]; then
		# Not the path itself: nested paths embed pod and container IDs, and
		# these settings end up in public CI artifacts.
		echo "cgroup=v2 scope=$([[ "${cg}" == /sys/fs/cgroup ]] && echo namespace-root || echo nested)"
		for f in cpu.max cpu.weight cpuset.cpus.effective memory.max memory.high; do
			[[ -r "${cg}/${f}" ]] && echo "cgroup.${f}=$(cat "${cg}/${f}")"
		done
	else
		echo "cgroup=unavailable-or-v1"
		for f in /sys/fs/cgroup/cpu/cpu.cfs_quota_us /sys/fs/cgroup/cpu/cpu.cfs_period_us /sys/fs/cgroup/memory/memory.limit_in_bytes; do
			[[ -r "${f}" ]] && echo "cgroupv1.${f##*/}=$(cat "${f}")"
		done
	fi
	# The caller runs with errexit and pipefail; a missing optional file above must not fail the job.
	return 0
}

function integration_diag::sample() {
	local cg="$1" f
	echo "@ts=$(date +%s.%N)"
	if [[ -n "${cg}" ]]; then
		for f in cpu.stat cpu.pressure memory.pressure io.pressure memory.current; do
			[[ -r "${cg}/${f}" ]] && sed "s/^/cg.${f}: /" "${cg}/${f}"
		done
	fi
	for f in cpu memory io; do
		[[ -r "/proc/pressure/${f}" ]] && sed "s/^/host.pressure.${f}: /" "/proc/pressure/${f}"
	done
	echo "host.loadavg: $(cat /proc/loadavg)"
	# The etcd started by hack/make-rules/test-integration.sh listens on loopback only.
	curl -s --max-time 2 "http://${ETCD_HOST:-127.0.0.1}:${ETCD_PORT:-2379}/metrics" 2>/dev/null | integration_diag::filter_etcd
	return 0
}

# Keeps the allowlisted families (histograms via their _bucket/_sum/_count
# series) and drops zero-valued series (most gRPC method/code pairs, empty
# buckets) to bound the file; counters and cumulative buckets lose nothing.
function integration_diag::filter_etcd() {
	grep -E "^(${INTEGRATION_DIAG_ETCD_FAMILIES})(_bucket|_sum|_count)?[{ ]" | grep -v ' 0$' | sed 's/^/etcd: /'
}

function integration_diag::start() {
	integration_diag::enabled || return 0
	local interval="${INTEGRATION_DIAG_INTERVAL:-5}" max="${INTEGRATION_DIAG_MAX_SAMPLES:-2000}" cg
	[[ "${interval}" =~ ^[1-9][0-9]*$ ]] || interval=5
	[[ "${max}" =~ ^[1-9][0-9]*$ ]] || max=2000
	INTEGRATION_DIAG_OUT="${ARTIFACTS}/integration-diag"
	mkdir -p "${INTEGRATION_DIAG_OUT}"
	integration_diag::settings | tee "${INTEGRATION_DIAG_OUT}/settings.txt" | sed 's/^/integration-diag: /'
	echo "integration-diag: sampling every ${interval}s (max ${max}) into ${INTEGRATION_DIAG_OUT}/samples.txt"
	cg="$(integration_diag::cgroup_dir)"
	local parent=$$
	(
		# A failed probe must neither stop sampling nor trigger the
		# stack-trace ERR trap installed by openshift-hack/lib/init.sh.
		trap - ERR
		set +o errexit +o errtrace +o pipefail
		sleep_pid=""
		trap 'kill "${sleep_pid}" 2>/dev/null; exit 0' TERM
		n=0
		# No EXIT trap is installed in the caller, so stop on our own if it dies.
		while ((n < max)) && kill -0 "${parent}" 2>/dev/null; do
			integration_diag::sample "${cg}" >>"${INTEGRATION_DIAG_OUT}/samples.txt"
			n=$((n + 1))
			sleep "${interval}" &
			sleep_pid=$!
			wait "${sleep_pid}"
			sleep_pid=""
		done
	) &
	INTEGRATION_DIAG_PID=$!
}

# Idempotent; called once after the tests finish.
function integration_diag::stop() {
	[[ -n "${INTEGRATION_DIAG_PID}" ]] || return 0
	kill "${INTEGRATION_DIAG_PID}" 2>/dev/null || true
	wait "${INTEGRATION_DIAG_PID}" 2>/dev/null || true
	INTEGRATION_DIAG_PID=""
	integration_diag::sample "$(integration_diag::cgroup_dir)" >>"${INTEGRATION_DIAG_OUT}/samples.txt" || true
	gzip -f "${INTEGRATION_DIAG_OUT}/samples.txt" || true
	echo "integration-diag: sampler stopped; ${INTEGRATION_DIAG_OUT}/samples.txt.gz"
}
