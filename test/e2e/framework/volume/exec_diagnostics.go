/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package volume

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/onsi/ginkgo/v2"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
)

const (
	// contentProbeStallReportAfter is how long the tracked read may run before
	// the tracker treats it as stalled. The read retries for a minute before
	// giving up on its own, so the threshold sits above that: high enough that
	// a merely slow read does not trip it, low enough to record something well
	// before a suite-level timeout.
	contentProbeStallReportAfter = 90 * time.Second

	// contentProbeReadTimeout bounds the single pod read the tracker performs.
	// It is short because that read happens either while the spec goroutine is
	// stuck or while a failure is unwinding, and must not become a delay of
	// its own.
	contentProbeReadTimeout = 10 * time.Second

	// maxContentProbeReports bounds how many times one pod can be reported:
	// the stall, and the outcome the read eventually reaches.
	maxContentProbeReports = 2

	// maxReportedConditions bounds how many pod conditions are listed, so an
	// unexpected number of them cannot turn the report into a large dump.
	maxReportedConditions = 8

	// unknownValue is what every renderer below emits for a value that is not
	// one of the fixed values it knows. Nothing read off the pod is ever
	// copied into the output verbatim.
	unknownValue = "other"
)

// contentProbeOutcome is the state of the tracked read.
type contentProbeOutcome string

const (
	// contentProbeNotStarted means the read was never started.
	contentProbeNotStarted contentProbeOutcome = "not-started"
	// contentProbeInFlight means the read was started and has not returned.
	// This is the state a stuck exec leaves behind.
	contentProbeInFlight contentProbeOutcome = "in-flight"
	// contentProbeAborted means the read unwound without returning a value,
	// which is what a ginkgo.Fail inside the exec helpers looks like.
	contentProbeAborted contentProbeOutcome = "aborted"
	// contentProbeFailed means the read returned an error.
	contentProbeFailed contentProbeOutcome = "returned-error"
	// contentProbeSucceeded means the read returned without an error.
	contentProbeSucceeded contentProbeOutcome = "returned-ok"
)

// contentProbeSnapshot is an immutable copy of the tracker state.
type contentProbeSnapshot struct {
	outcome  contentProbeOutcome
	elapsed  time.Duration
	probeSeq uint64
}

// needsReport reports whether the state is one the pod status can help
// explain. A read that succeeded, or that never started, is not a failure
// path and must not trigger an API read.
func (s contentProbeSnapshot) needsReport() bool {
	switch s.outcome {
	case contentProbeInFlight, contentProbeAborted, contentProbeFailed:
		return true
	default:
		return false
	}
}

// execProbeTracker tracks the one in-pod exec that reads the volume content
// from the ephemeral container, and records the state of that pod and that
// container when the read does not succeed.
//
// It exists because that read has no deadline of its own:
// LookForStringInPodExecToContainer bounds only its retry loop, so a single
// exec that never returns blocks the spec goroutine until the suite gives up.
// Ginkgo cannot unwind a blocked goroutine, so the pod-deleting defer in
// testVolumeClient never runs either, and nothing records what the pod and its
// ephemeral container looked like at that point.
//
// The record therefore has to be written from somewhere other than the blocked
// goroutine, and it must not depend on Ginkgo running anything afterwards:
//   - A stuck read is reported by a watchdog goroutine started with it, while
//     the spec is still blocked and the pod is therefore still present.
//   - A read that returns an error, or unwinds through ginkgo.Fail, is
//     reported from track's own defer. That runs before testVolumeClient's
//     pod-deleting defer, which is further up the same stack, so the pod is
//     still present in that case too.
//
// Deliberately not used here: ginkgo.DeferCleanup. testVolumeClient is called
// from non-spec goroutines (VolumeCloneStress runs several clones in
// parallel), and registering a cleanup node from such a goroutine races on
// Ginkgo's current-node state and exits the process outright once the spec
// goroutine has moved on.
//
// This only records state; it changes no assertion, retry or deadline, and it
// does not make a stuck exec return.
//
// A nil *execProbeTracker is usable and records nothing, which is how every
// call site other than the ephemeral-container read keeps its original
// behavior.
type execProbeTracker struct {
	client clientset.Interface

	// namespace and podName address the pod to read. They come off the object
	// the API server returned from Create, so they are used to build the
	// request and are never written to the output.
	namespace string
	podName   string

	// containerName is the literal this fixture gave the ephemeral container,
	// and fixturePrefix is the caller's test prefix. Both are built inside the
	// test binary and never round-trip through the API, so both are safe to
	// print; together they identify which pod a record belongs to when a spec
	// runs several in parallel.
	containerName string
	fixturePrefix string

	// now, stallReportAfter and readTimeout are overridable so tests get
	// deterministic elapsed values and do not have to wait for the real
	// thresholds. All three are set at construction and never written again.
	now              func() time.Time
	stallReportAfter time.Duration
	readTimeout      time.Duration

	mu        sync.Mutex
	outcome   contentProbeOutcome
	startedAt time.Time
	endedAt   time.Time
	// probeSeq identifies the read currently recorded, so a watchdog that
	// wakes up just as its read returns cannot report a later one.
	probeSeq uint64
	// reports counts what has already been logged for this pod.
	reports int
}

func newExecProbeTracker(client clientset.Interface, namespace, podName, containerName, fixturePrefix string) *execProbeTracker {
	return &execProbeTracker{
		client:           client,
		namespace:        namespace,
		podName:          podName,
		containerName:    containerName,
		fixturePrefix:    fixturePrefix,
		now:              time.Now,
		stallReportAfter: contentProbeStallReportAfter,
		readTimeout:      contentProbeReadTimeout,
		outcome:          contentProbeNotStarted,
	}
}

// track runs read, recording how long it takes and how it ends. The error from
// read is returned unchanged and a ginkgo.Fail unwinding out of it is not
// intercepted, so the caller's assertions, retries and deadlines are
// unaffected.
func (t *execProbeTracker) track(read func() error) error {
	if t == nil {
		return read()
	}
	probeSeq := t.begin()

	readReturned := make(chan struct{})
	go t.reportIfStalled(probeSeq, readReturned)

	completed := false
	// Deferred because the helper this wraps can unwind through ginkgo.Fail
	// instead of returning. Without this the read would stay recorded as
	// in-flight, and the report would happen too late to see the pod.
	//
	// Registered before the close below so the watchdog can observe the return
	// before this report begins.
	defer func() {
		if completed {
			return
		}
		t.abort()
		t.report(t.snapshot())
	}()
	defer close(readReturned)

	err := read()
	completed = true
	t.end(err)
	if err != nil {
		t.report(t.snapshot())
	}
	return err
}

// reportIfStalled records the pod state if the read is still running when the
// stall threshold passes. It returns as soon as the read returns, so a healthy
// read leaves nothing behind.
func (t *execProbeTracker) reportIfStalled(probeSeq uint64, readReturned <-chan struct{}) {
	// Turns a bug in this diagnostic into a spec failure rather than bringing
	// the suite process down from a detached goroutine.
	defer ginkgo.GinkgoRecover()

	timer := time.NewTimer(t.stallReportAfter)
	defer timer.Stop()

	select {
	case <-readReturned:
	case <-timer.C:
		snapshot := t.snapshot()
		// Both cases of the select can be ready at once. Report only if this
		// is still the read the watchdog was started for, and it really has
		// not returned.
		if snapshot.probeSeq == probeSeq && snapshot.outcome == contentProbeInFlight {
			t.report(snapshot)
		}
	}
}

func (t *execProbeTracker) begin() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.outcome = contentProbeInFlight
	t.startedAt = t.now()
	t.endedAt = time.Time{}
	t.probeSeq++
	return t.probeSeq
}

func (t *execProbeTracker) end(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		t.outcome = contentProbeFailed
	} else {
		t.outcome = contentProbeSucceeded
	}
	t.endedAt = t.now()
}

func (t *execProbeTracker) abort() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.outcome = contentProbeAborted
	t.endedAt = t.now()
}

// snapshot copies the current state. A read still in flight has its elapsed
// time measured up to now, which is what distinguishes a stuck exec from one
// that returned.
func (t *execProbeTracker) snapshot() contentProbeSnapshot {
	t.mu.Lock()
	snapshot := contentProbeSnapshot{outcome: t.outcome, probeSeq: t.probeSeq}
	startedAt, endedAt := t.startedAt, t.endedAt
	t.mu.Unlock()

	if snapshot.outcome == contentProbeNotStarted {
		return snapshot
	}
	if endedAt.IsZero() {
		endedAt = t.now()
	}
	snapshot.elapsed = endedAt.Sub(startedAt)
	return snapshot
}

// report logs how the read ended and, for a read that did not succeed, the
// state of the pod it was running against. It emits at most
// maxContentProbeReports times per pod.
func (t *execProbeTracker) report(snapshot contentProbeSnapshot) {
	if !snapshot.needsReport() || !t.claimReport() {
		return
	}
	framework.Logf("Volume content read in container %s of the %s client pod did not succeed: outcome=%s elapsed=%v",
		t.containerName, t.fixturePrefix, snapshot.outcome, snapshot.elapsed.Round(time.Second))

	if t.client == nil {
		return
	}
	// The context is deliberately independent of the spec: this runs either
	// while the spec goroutine is stuck or while a failure is unwinding, and
	// in both cases this record is the one thing that still has to happen. It
	// always carries its own short deadline, so the read stays bounded.
	ctx, cancel := context.WithTimeout(context.Background(), t.readTimeout)
	defer cancel()

	pod, err := t.client.CoreV1().Pods(t.namespace).Get(ctx, t.podName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		framework.Logf("Volume content read diagnostics: the %s client pod is already gone, no state to report", t.fixturePrefix)
	case err != nil:
		framework.Logf("Volume content read diagnostics: reading the %s client pod did not succeed, reason %s",
			t.fixturePrefix, readFailureReason(err))
	default:
		framework.Logf("Volume content read diagnostics for the %s client pod:\n%s",
			t.fixturePrefix, summarizePodState(pod, t.containerName))
	}
}

// claimReport reserves one of the allowed reports. It deliberately does not
// hold the lock across the pod read, so a report in progress never delays the
// goroutine running the volume checks.
func (t *execProbeTracker) claimReport() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.reports >= maxContentProbeReports {
		return false
	}
	t.reports++
	return true
}

// readFailureReason classifies a failed pod read into one of a fixed set of
// labels. The error is never logged: client-go errors embed the request URL
// and whatever text the far end returned.
func readFailureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled),
		apierrors.IsTimeout(err), apierrors.IsServerTimeout(err):
		return "timed-out"
	case apierrors.IsUnauthorized(err):
		return "unauthorized"
	case apierrors.IsForbidden(err):
		return "forbidden"
	case apierrors.IsTooManyRequests(err):
		return "throttled"
	case apierrors.IsInternalError(err), apierrors.IsServiceUnavailable(err):
		return "server-error"
	default:
		return "unclassified"
	}
}

// summarizePodState renders the state of the pod and of the tracked ephemeral
// container.
//
// Every token it emits is a fixed literal, a member of a fixed set, a boolean
// or an integer. Nothing written by the kubelet or by any other component -
// condition reasons, container state reasons, messages, container names - is
// copied into the output, so no component can put arbitrary text into a CI
// artifact through this path. The tracked container is located by matching the
// name this fixture chose for it, and its name is not echoed back out of the
// object.
func summarizePodState(pod *v1.Pod, containerName string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  phase=%s deleting=%t", podPhase(pod.Status.Phase), pod.DeletionTimestamp != nil)

	for i, condition := range pod.Status.Conditions {
		if i >= maxReportedConditions {
			fmt.Fprintf(&b, "\n  conditions truncated after %d entries", maxReportedConditions)
			break
		}
		fmt.Fprintf(&b, "\n  condition type=%s status=%s",
			podConditionType(condition.Type), conditionStatus(condition.Status))
	}

	fmt.Fprintf(&b, "\n  trackedEphemeralContainer %s", findContainerStatus(pod.Status.EphemeralContainerStatuses, containerName))
	fmt.Fprintf(&b, "\n  regularContainers %s", countContainerStatuses(pod.Status.ContainerStatuses))
	return b.String()
}

// findContainerStatus locates the tracked container by the name this fixture
// gave it. The name itself is never echoed back out of the object.
func findContainerStatus(statuses []v1.ContainerStatus, name string) string {
	for _, status := range statuses {
		if status.Name != name {
			continue
		}
		return fmt.Sprintf("found=true ready=%t started=%s restarts=%d state=%s",
			status.Ready, optionalBool(status.Started), status.RestartCount, containerState(status.State))
	}
	return "found=false"
}

// countContainerStatuses reports the other containers as counts only. Their
// individual state is not what the tracked read was waiting on, and counts
// cannot carry text.
func countContainerStatuses(statuses []v1.ContainerStatus) string {
	ready := 0
	running := 0
	for _, status := range statuses {
		if status.Ready {
			ready++
		}
		if status.State.Running != nil {
			running++
		}
	}
	return fmt.Sprintf("total=%d ready=%d running=%d", len(statuses), ready, running)
}

// containerState reports which state is set plus the numeric exit status.
// State reasons are component-provided text and are deliberately left out.
func containerState(state v1.ContainerState) string {
	switch {
	case state.Waiting != nil:
		return "waiting"
	case state.Running != nil:
		return "running"
	case state.Terminated != nil:
		return fmt.Sprintf("terminated(exitCode=%d signal=%d)", state.Terminated.ExitCode, state.Terminated.Signal)
	default:
		return "unset"
	}
}

// podPhase maps a pod phase onto the set defined by the API.
func podPhase(phase v1.PodPhase) string {
	switch phase {
	case v1.PodPending, v1.PodRunning, v1.PodSucceeded, v1.PodFailed, v1.PodUnknown:
		return string(phase)
	default:
		return unknownValue
	}
}

// podConditionType maps a condition type onto the set this fixture's pods are
// known to carry. Anything else is reported as unknown rather than echoed.
func podConditionType(conditionType v1.PodConditionType) string {
	switch conditionType {
	case v1.PodScheduled, v1.PodReadyToStartContainers, v1.PodInitialized,
		v1.ContainersReady, v1.PodReady, v1.DisruptionTarget:
		return string(conditionType)
	default:
		return unknownValue
	}
}

// conditionStatus maps a condition status onto the three values the API
// defines.
func conditionStatus(status v1.ConditionStatus) string {
	switch status {
	case v1.ConditionTrue, v1.ConditionFalse, v1.ConditionUnknown:
		return string(status)
	default:
		return unknownValue
	}
}

func optionalBool(value *bool) string {
	if value == nil {
		return "unset"
	}
	return strconv.FormatBool(*value)
}
