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
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientset "k8s.io/client-go/kubernetes"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testNamespace = "volume-1234"
	testPodName   = "nfs-client"
	testEphemeral = "volume-ephemeral-container"
	testRegular   = "write-pod"
	testPrefix    = "nfs3"

	// testStallThreshold keeps the watchdog tests fast. They never assert on
	// wall-clock duration, only on what the watchdog did.
	testStallThreshold = 10 * time.Millisecond

	// hostileText stands in for anything a component could put into a
	// free-form field. It must never reach the output.
	hostileText = "free-form-text-that-must-not-be-logged"
)

// fakeClock returns a clock that advances by step on every call, so elapsed
// times are deterministic.
func fakeClock(start time.Time, step time.Duration) func() time.Time {
	var mu sync.Mutex
	current := start
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now := current
		current = current.Add(step)
		return now
	}
}

type testTrackerOption func(*execProbeTracker)

func withClockStep(step time.Duration) testTrackerOption {
	return func(tracker *execProbeTracker) { tracker.now = fakeClock(time.Unix(0, 0), step) }
}

func withStallThreshold(threshold time.Duration) testTrackerOption {
	return func(tracker *execProbeTracker) { tracker.stallReportAfter = threshold }
}

func newTestTracker(t *testing.T, client clientset.Interface, options ...testTrackerOption) *execProbeTracker {
	t.Helper()
	tracker := newExecProbeTracker(client, testNamespace, testPodName, testEphemeral, testPrefix)
	// Long enough that the watchdog never fires unless a test asks for it.
	tracker.stallReportAfter = time.Hour
	tracker.now = fakeClock(time.Unix(0, 0), time.Second)
	for _, option := range options {
		option(tracker)
	}
	return tracker
}

// TestTrackPreservesReadOutcome covers the requirement that wrapping the read
// does not change what the caller observes.
func TestTrackPreservesReadOutcome(t *testing.T) {
	readErr := errors.New("read failed")

	for name, tc := range map[string]struct {
		tracked bool
		err     error
	}{
		"tracked success":   {tracked: true, err: nil},
		"tracked failure":   {tracked: true, err: readErr},
		"untracked success": {tracked: false, err: nil},
		"untracked failure": {tracked: false, err: readErr},
	} {
		t.Run(name, func(t *testing.T) {
			var tracker *execProbeTracker
			if tc.tracked {
				tracker = newTestTracker(t, fakeclientset.NewSimpleClientset(newTestPod()))
			}

			calls := 0
			err := tracker.track(func() error {
				calls++
				return tc.err
			})

			if calls != 1 {
				t.Errorf("read called %d times, want exactly 1", calls)
			}
			// Identity, not errors.Is: the caller must receive the very error
			// the read produced, unwrapped.
			if err != tc.err {
				t.Errorf("track returned %#v, want %#v", err, tc.err)
			}
		})
	}
}

// TestTrackPropagatesPanic covers the ginkgo.Fail path: the helper the tracker
// wraps unwinds instead of returning, and that must reach the caller
// unchanged.
func TestTrackPropagatesPanic(t *testing.T) {
	const panicValue = "simulated ginkgo.Fail"
	tracker := newTestTracker(t, fakeclientset.NewSimpleClientset(newTestPod()))

	func() {
		defer func() {
			if recovered := recover(); recovered != panicValue {
				t.Errorf("recovered %#v, want the read's own panic value %q", recovered, panicValue)
			}
		}()
		_ = tracker.track(func() error { panic(panicValue) })
	}()

	if got := tracker.snapshot().outcome; got != contentProbeAborted {
		t.Errorf("outcome after panic is %q, want %q", got, contentProbeAborted)
	}
}

// TestTrackerSnapshot covers the state that distinguishes a read still in
// flight from one that returned.
func TestTrackerSnapshot(t *testing.T) {
	t.Run("no read started", func(t *testing.T) {
		snapshot := newTestTracker(t, nil).snapshot()
		if snapshot.outcome != contentProbeNotStarted {
			t.Errorf("outcome is %q, want %q", snapshot.outcome, contentProbeNotStarted)
		}
		if snapshot.elapsed != 0 {
			t.Errorf("elapsed is %v, want 0", snapshot.elapsed)
		}
		if snapshot.needsReport() {
			t.Error("needsReport is true for a read that never started")
		}
	})

	t.Run("read returned ok", func(t *testing.T) {
		tracker := newTestTracker(t, nil, withClockStep(3*time.Second))
		if err := tracker.track(func() error { return nil }); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		snapshot := tracker.snapshot()
		if snapshot.outcome != contentProbeSucceeded {
			t.Errorf("outcome is %q, want %q", snapshot.outcome, contentProbeSucceeded)
		}
		if snapshot.elapsed != 3*time.Second {
			t.Errorf("elapsed is %v, want 3s", snapshot.elapsed)
		}
		if snapshot.needsReport() {
			t.Error("needsReport is true for a read that succeeded")
		}
	})

	t.Run("read returned error", func(t *testing.T) {
		tracker := newTestTracker(t, nil)
		if err := tracker.track(func() error { return errors.New("boom") }); err == nil {
			t.Fatal("expected an error")
		}
		snapshot := tracker.snapshot()
		if snapshot.outcome != contentProbeFailed {
			t.Errorf("outcome is %q, want %q", snapshot.outcome, contentProbeFailed)
		}
		if !snapshot.needsReport() {
			t.Error("needsReport is false for a read that returned an error")
		}
	})

	// The read goroutine is still blocked in the exec when the state is read
	// from another goroutine.
	t.Run("read still in flight", func(t *testing.T) {
		tracker := newTestTracker(t, nil, withClockStep(30*time.Second))
		read := newBlockingRead()
		defer read.release()

		go func() { _ = tracker.track(read.run) }()
		read.waitUntilRunning()

		snapshot := tracker.snapshot()
		if snapshot.outcome != contentProbeInFlight {
			t.Errorf("outcome is %q, want %q", snapshot.outcome, contentProbeInFlight)
		}
		if snapshot.elapsed != 30*time.Second {
			t.Errorf("elapsed is %v, want 30s", snapshot.elapsed)
		}
		if !snapshot.needsReport() {
			t.Error("needsReport is false for a read that is still in flight")
		}
	})
}

// TestReportOnStall covers the case the tracker exists for: the read never
// returns, so the record has to be written while the goroutine is still
// blocked and the pod still exists.
func TestReportOnStall(t *testing.T) {
	client := fakeclientset.NewSimpleClientset(newTestPod())
	tracker := newTestTracker(t, client, withStallThreshold(testStallThreshold))
	read := newBlockingRead()
	defer read.release()

	buffer := captureDiagnosticOutput(t)
	go func() { _ = tracker.track(read.run) }()
	read.waitUntilRunning()
	waitForOutput(t, buffer, "phase=Running")
	output := buffer.String()

	if !read.stillRunning() {
		t.Error("the read returned before the record was written; this no longer covers the stuck case")
	}
	if !strings.Contains(output, "outcome=in-flight") {
		t.Errorf("output does not report the stuck read:\n%s", output)
	}
	if !strings.Contains(output, "trackedEphemeralContainer found=true ready=false started=true restarts=0 state=running") {
		t.Errorf("output does not report the ephemeral container state:\n%s", output)
	}
	if !strings.Contains(output, "container "+testEphemeral+" of the "+testPrefix+" client pod") {
		t.Errorf("output does not identify the tracked container and fixture:\n%s", output)
	}
	// The pod name and namespace come off the object the API server returned,
	// so they address the read but must not be written out.
	for _, unwanted := range []string{testPodName, testNamespace} {
		if strings.Contains(output, unwanted) {
			t.Errorf("output echoed the server-returned identity %q:\n%s", unwanted, output)
		}
	}
}

// TestNoReportOnSuccess covers that a healthy read costs nothing: no API read,
// no output, and no watchdog left behind.
func TestNoReportOnSuccess(t *testing.T) {
	client := fakeclientset.NewSimpleClientset(newTestPod())
	tracker := newTestTracker(t, client, withStallThreshold(testStallThreshold))

	buffer := captureDiagnosticOutput(t)
	if err := tracker.track(func() error { return nil }); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Well past the stall threshold, so a watchdog that outlived its read has
	// had its chance to wake up and report.
	time.Sleep(20 * testStallThreshold)
	output := buffer.String()

	if got := countPodGets(t, client); got != 0 {
		t.Errorf("pod read %d times after a successful read, want 0", got)
	}
	if output != "" {
		t.Errorf("a successful read produced output:\n%s", output)
	}
}

// TestReportHappensBeforePodDeletion covers the ordering requirement. It
// reproduces the nesting in testVolumeClient: the pod-deleting defer sits
// outside track, so track's own report has to see the pod first.
func TestReportHappensBeforePodDeletion(t *testing.T) {
	for name, tc := range map[string]struct {
		read func() error
	}{
		"read returns an error": {read: func() error { return errors.New("boom") }},
		"read aborts":           {read: func() error { panic("simulated ginkgo.Fail") }},
	} {
		t.Run(name, func(t *testing.T) {
			client, podDeleted := newPodClientWithDeletion()
			tracker := newTestTracker(t, client)

			buffer := captureDiagnosticOutput(t)
			func() {
				// Stands in for testVolumeClient's defer, which deletes the
				// pod while a failure unwinds through it.
				defer podDeleted()
				defer func() { _ = recover() }()
				_ = tracker.track(tc.read)
			}()
			output := buffer.String()

			if !strings.Contains(output, "phase=Running") {
				t.Errorf("pod state was not recorded before the pod was deleted; output:\n%s", output)
			}
			if strings.Contains(output, "already gone") {
				t.Errorf("the record was written after the pod was deleted; output:\n%s", output)
			}
		})
	}
}

// TestReportAfterPodDeletion is the control for the ordering test: if the
// record is written too late it degrades to a clear message rather than a
// confusing API error.
func TestReportAfterPodDeletion(t *testing.T) {
	client, podDeleted := newPodClientWithDeletion()
	tracker := newTestTracker(t, client)
	podDeleted()

	buffer := captureDiagnosticOutput(t)
	_ = tracker.track(func() error { return errors.New("boom") })
	output := buffer.String()

	if !strings.Contains(output, "outcome=returned-error") {
		t.Errorf("outcome is missing; output:\n%s", output)
	}
	if !strings.Contains(output, "already gone") {
		t.Errorf("a missing pod is not reported as such; output:\n%s", output)
	}
}

// TestReportsAreBounded covers the bound on how much can be emitted for one
// pod, however many reads fail against it.
func TestReportsAreBounded(t *testing.T) {
	client := fakeclientset.NewSimpleClientset(newTestPod())
	tracker := newTestTracker(t, client)

	for i := 0; i < maxContentProbeReports+3; i++ {
		_ = tracker.track(func() error { return errors.New("boom") })
	}

	if got := countPodGets(t, client); got != maxContentProbeReports {
		t.Errorf("pod read %d times across %d failed reads, want %d", got, maxContentProbeReports+3, maxContentProbeReports)
	}
}

// TestStallReportDoesNotConsumeTheOutcomeReport covers that a read reported as
// stuck can still have its eventual outcome reported.
func TestStallReportDoesNotConsumeTheOutcomeReport(t *testing.T) {
	client := fakeclientset.NewSimpleClientset(newTestPod())
	tracker := newTestTracker(t, client, withStallThreshold(testStallThreshold))
	read := newBlockingRead()

	buffer := captureDiagnosticOutput(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = tracker.track(read.run)
	}()
	read.waitUntilRunning()
	waitForOutput(t, buffer, "outcome=in-flight")
	read.release()
	<-done

	_ = tracker.track(func() error { return errors.New("boom") })
	waitForOutput(t, buffer, "outcome=returned-error")
}

// TestStaleWatchdogDoesNotReportTheNextRead covers the sequence guard: a
// watchdog whose own read has already finished must not report the read that
// started after it.
//
// Both subtests let the stall timer fire - the channel is never closed - so
// the guard is the only thing that can suppress a report, and the control
// subtest shows this test can see a report when one is allowed.
func TestStaleWatchdogDoesNotReportTheNextRead(t *testing.T) {
	for name, tc := range map[string]struct {
		useStaleSeq  bool
		readFinished bool
		wantReport   bool
	}{
		"watchdog of the previous read stays quiet":            {useStaleSeq: true, wantReport: false},
		"watchdog of a read that already returned stays quiet": {readFinished: true, wantReport: false},
		"watchdog of the current read reports":                 {wantReport: true},
	} {
		t.Run(name, func(t *testing.T) {
			client := fakeclientset.NewSimpleClientset(newTestPod())
			tracker := newTestTracker(t, client, withStallThreshold(testStallThreshold))

			firstSeq := tracker.begin()
			secondSeq := tracker.begin()
			if firstSeq == secondSeq {
				t.Fatalf("read sequence did not advance: %d", secondSeq)
			}
			watchedSeq := secondSeq
			if tc.useStaleSeq {
				watchedSeq = firstSeq
			}
			if tc.readFinished {
				tracker.end(nil)
			}

			buffer := captureDiagnosticOutput(t)
			// Never closed, so reportIfStalled can only return via its timer.
			neverReturns := make(chan struct{})
			tracker.reportIfStalled(watchedSeq, neverReturns)

			gotReport := countPodGets(t, client) > 0
			if gotReport != tc.wantReport {
				t.Errorf("reported = %t, want %t; output:\n%s", gotReport, tc.wantReport, buffer.String())
			}
			if !tc.wantReport && buffer.String() != "" {
				t.Errorf("a watchdog that should have stayed quiet reported:\n%s", buffer.String())
			}
		})
	}
}

// TestPodReadIsBounded covers that the pod read gives up on its own rather
// than becoming a delay, and that nothing from the client error is logged.
func TestPodReadIsBounded(t *testing.T) {
	const readTimeout = 50 * time.Millisecond
	requests := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()

	client, err := clientset.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatalf("building a client: %v", err)
	}
	tracker := newTestTracker(t, client)
	tracker.readTimeout = readTimeout

	buffer := captureDiagnosticOutput(t)
	started := time.Now()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_ = tracker.track(func() error { return errors.New("boom") })
	}()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("the record never finished; the pod read is not bounded")
	}
	elapsed := time.Since(started)
	output := buffer.String()

	select {
	case <-requests:
	default:
		t.Fatal("the pod read never reached the server")
	}
	// Generous upper bound: the point is that the read ends on its own, not
	// that it ends at an exact time on a loaded CI machine.
	if elapsed > 30*readTimeout {
		t.Errorf("the pod read took %v against an unresponsive server, want it bounded near %v", elapsed, readTimeout)
	}
	if !strings.Contains(output, "reason timed-out") {
		t.Errorf("the failed pod read is not reported with a fixed reason; output:\n%s", output)
	}
	for _, unwanted := range []string{server.URL, "http://", "Get \""} {
		if strings.Contains(output, unwanted) {
			t.Errorf("the record leaked %q from the client error; output:\n%s", unwanted, output)
		}
	}
}

// TestReadFailureReason covers the fixed classification that replaces the raw
// client error.
func TestReadFailureReason(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"deadline exceeded": {err: context.DeadlineExceeded, want: "timed-out"},
		"cancelled":         {err: context.Canceled, want: "timed-out"},
		"wrapped deadline":  {err: fmt.Errorf("reading the pod: %w", context.DeadlineExceeded), want: "timed-out"},
		"server timeout":    {err: apierrors.NewServerTimeout(v1.Resource("pods"), "get", 1), want: "timed-out"},
		"unauthorized":      {err: apierrors.NewUnauthorized(hostileText), want: "unauthorized"},
		"forbidden":         {err: apierrors.NewForbidden(v1.Resource("pods"), testPodName, errors.New(hostileText)), want: "forbidden"},
		"throttled":         {err: apierrors.NewTooManyRequests(hostileText, 1), want: "throttled"},
		"internal":          {err: apierrors.NewInternalError(errors.New(hostileText)), want: "server-error"},
		"opaque error":      {err: errors.New("transport failure"), want: "unclassified"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := readFailureReason(tc.err); got != tc.want {
				t.Errorf("readFailureReason(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

// TestReportIsNilSafe covers the degraded inputs the tracker can be built
// with.
func TestReportIsNilSafe(t *testing.T) {
	var nilTracker *execProbeTracker
	if err := nilTracker.track(func() error { return nil }); err != nil {
		t.Errorf("unexpected error from an untracked read: %v", err)
	}

	buffer := captureDiagnosticOutput(t)
	tracker := newTestTracker(t, nil)
	_ = tracker.track(func() error { return errors.New("boom") })

	output := buffer.String()
	if !strings.Contains(output, "outcome=returned-error") {
		t.Errorf("outcome is missing when there is no client; output:\n%s", output)
	}
	if strings.Contains(output, "phase=") {
		t.Errorf("pod state was reported without a client; output:\n%s", output)
	}
}

// TestSummarizePodState covers what the pod summary reports for a healthy
// shape: the tracked ephemeral container, and the other containers as counts.
func TestSummarizePodState(t *testing.T) {
	started := true
	pod := newTestPod()
	pod.Status.EphemeralContainerStatuses = []v1.ContainerStatus{{
		Name:         testEphemeral,
		Started:      &started,
		RestartCount: 2,
		State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{
			Reason: "Error", Message: hostileText, ExitCode: 137, Signal: 9,
		}},
	}}

	summary := summarizePodState(pod, testEphemeral)

	for _, want := range []string{
		"phase=Running deleting=false",
		"condition type=Ready status=True",
		"trackedEphemeralContainer found=true ready=false started=true restarts=2 state=terminated(exitCode=137 signal=9)",
		"regularContainers total=1 ready=1 running=1",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary is missing %q; got:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, hostileText) || strings.Contains(summary, "Error") {
		t.Errorf("summary echoed a terminated-state reason or message; got:\n%s", summary)
	}
}

// TestSummarizePodStateWithoutEphemeralContainer covers the shape seen when
// the ephemeral container has not reached the status list yet.
func TestSummarizePodStateWithoutEphemeralContainer(t *testing.T) {
	pod := newTestPod()
	pod.Status.EphemeralContainerStatuses = []v1.ContainerStatus{{
		Name:  "some-other-ephemeral-container",
		State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
	}}

	summary := summarizePodState(pod, testEphemeral)

	if !strings.Contains(summary, "trackedEphemeralContainer found=false") {
		t.Errorf("summary does not record the missing container; got:\n%s", summary)
	}
	if strings.Contains(summary, "some-other-ephemeral-container") {
		t.Errorf("summary echoed a container name out of the object; got:\n%s", summary)
	}
}

// TestSummarizePodStateEmitsNoComponentText is the allowlist test. Every
// free-form field a component can write is filled with text that must not
// appear, and every enumerated field is filled with a value outside its set.
// Both container states that carry component text are covered.
func TestSummarizePodStateEmitsNoComponentText(t *testing.T) {
	notStarted := false
	poisonedWaiting := v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: hostileText, Message: hostileText}}
	poisonedTerminated := v1.ContainerState{Terminated: &v1.ContainerStateTerminated{
		Reason: hostileText, Message: hostileText, ContainerID: hostileText, ExitCode: 137, Signal: 9,
	}}

	for name, tc := range map[string]struct {
		ephemeralState v1.ContainerState
		wantState      string
	}{
		"waiting":    {ephemeralState: poisonedWaiting, wantState: "waiting"},
		"terminated": {ephemeralState: poisonedTerminated, wantState: "terminated(exitCode=137 signal=9)"},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        hostileText,
					Namespace:   hostileText,
					Labels:      map[string]string{hostileText: hostileText},
					Annotations: map[string]string{hostileText: hostileText},
				},
				Spec: v1.PodSpec{NodeName: hostileText},
				Status: v1.PodStatus{
					Phase:             v1.PodPhase("Running; " + hostileText),
					Reason:            hostileText,
					Message:           hostileText,
					NominatedNodeName: hostileText,
					HostIP:            hostileText,
					PodIP:             hostileText,
					Conditions: []v1.PodCondition{{
						Type:    v1.PodConditionType("Ready\nI1207 " + hostileText),
						Status:  v1.ConditionStatus("True " + hostileText),
						Reason:  hostileText,
						Message: hostileText,
					}},
					InitContainerStatuses: []v1.ContainerStatus{{
						Name: hostileText, Image: hostileText, State: poisonedTerminated,
					}},
					ContainerStatuses: []v1.ContainerStatus{{
						Name:                 testRegular + "\n" + hostileText,
						Image:                hostileText,
						ImageID:              hostileText,
						ContainerID:          hostileText,
						State:                poisonedWaiting,
						LastTerminationState: poisonedTerminated,
					}},
					EphemeralContainerStatuses: []v1.ContainerStatus{{
						Name:                 testEphemeral,
						Image:                hostileText,
						ImageID:              hostileText,
						ContainerID:          hostileText,
						Started:              &notStarted,
						State:                tc.ephemeralState,
						LastTerminationState: poisonedTerminated,
					}},
				},
			}

			summary := summarizePodState(pod, testEphemeral)

			if strings.Contains(summary, hostileText) {
				t.Errorf("summary leaked component-provided text; got:\n%s", summary)
			}
			// Exactly one line each for phase, the condition, the tracked
			// container and the counts. More would mean injected text carried
			// a newline through.
			if got := strings.Count(summary, "\n"); got != 3 {
				t.Errorf("summary has %d newlines, want 3; text may have been injected:\n%s", got, summary)
			}
			for _, want := range []string{
				"phase=other",
				"condition type=other status=other",
				"trackedEphemeralContainer found=true ready=false started=false restarts=0 state=" + tc.wantState,
				"regularContainers total=1 ready=0 running=0",
			} {
				if !strings.Contains(summary, want) {
					t.Errorf("summary is missing %q; got:\n%s", want, summary)
				}
			}
		})
	}
}

// TestSummarizePodStateBounds covers the size bound on the condition list.
func TestSummarizePodStateBounds(t *testing.T) {
	pod := newTestPod()
	pod.Status.Conditions = nil
	for i := 0; i < maxReportedConditions+5; i++ {
		pod.Status.Conditions = append(pod.Status.Conditions, v1.PodCondition{
			Type:   v1.PodConditionType(fmt.Sprintf("Condition-%d", i)),
			Status: v1.ConditionTrue,
		})
	}

	summary := summarizePodState(pod, testEphemeral)

	if got := strings.Count(summary, "condition type="); got != maxReportedConditions {
		t.Errorf("summary reported %d conditions, want %d", got, maxReportedConditions)
	}
	if !strings.Contains(summary, fmt.Sprintf("conditions truncated after %d entries", maxReportedConditions)) {
		t.Errorf("summary does not record the truncation; got:\n%s", summary)
	}
	if strings.Contains(summary, "Condition-") {
		t.Errorf("summary echoed a condition type out of the object; got:\n%s", summary)
	}
}

// TestFixedValueRenderers covers each enumerated renderer directly, including
// a value outside its set.
func TestFixedValueRenderers(t *testing.T) {
	t.Run("phase", func(t *testing.T) {
		for _, phase := range []v1.PodPhase{v1.PodPending, v1.PodRunning, v1.PodSucceeded, v1.PodFailed, v1.PodUnknown} {
			if got := podPhase(phase); got != string(phase) {
				t.Errorf("podPhase(%q) = %q, want %q", phase, got, phase)
			}
		}
		if got := podPhase(v1.PodPhase(hostileText)); got != unknownValue {
			t.Errorf("podPhase of an unknown value = %q, want %q", got, unknownValue)
		}
	})

	t.Run("condition type", func(t *testing.T) {
		for _, conditionType := range []v1.PodConditionType{
			v1.PodScheduled, v1.PodReadyToStartContainers, v1.PodInitialized,
			v1.ContainersReady, v1.PodReady, v1.DisruptionTarget,
		} {
			if got := podConditionType(conditionType); got != string(conditionType) {
				t.Errorf("podConditionType(%q) = %q, want %q", conditionType, got, conditionType)
			}
		}
		for _, conditionType := range []v1.PodConditionType{
			v1.PodConditionType(hostileText), v1.PodResizePending,
			v1.PodResizeInProgress, v1.AllContainersRestarting,
		} {
			if got := podConditionType(conditionType); got != unknownValue {
				t.Errorf("podConditionType(%q) = %q, want %q", conditionType, got, unknownValue)
			}
		}
	})

	t.Run("condition status", func(t *testing.T) {
		for _, status := range []v1.ConditionStatus{v1.ConditionTrue, v1.ConditionFalse, v1.ConditionUnknown} {
			if got := conditionStatus(status); got != string(status) {
				t.Errorf("conditionStatus(%q) = %q, want %q", status, got, status)
			}
		}
		if got := conditionStatus(v1.ConditionStatus(hostileText)); got != unknownValue {
			t.Errorf("conditionStatus of an unknown value = %q, want %q", got, unknownValue)
		}
	})

	t.Run("container state", func(t *testing.T) {
		for name, tc := range map[string]struct {
			state v1.ContainerState
			want  string
		}{
			"waiting":    {state: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: hostileText}}, want: "waiting"},
			"running":    {state: v1.ContainerState{Running: &v1.ContainerStateRunning{}}, want: "running"},
			"terminated": {state: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{Reason: hostileText, ExitCode: 1, Signal: 15}}, want: "terminated(exitCode=1 signal=15)"},
			"unset":      {state: v1.ContainerState{}, want: "unset"},
		} {
			t.Run(name, func(t *testing.T) {
				if got := containerState(tc.state); got != tc.want {
					t.Errorf("containerState = %q, want %q", got, tc.want)
				}
			})
		}
	})

	t.Run("optional bool", func(t *testing.T) {
		yes, no := true, false
		for name, tc := range map[string]struct {
			value *bool
			want  string
		}{
			"nil":   {value: nil, want: "unset"},
			"true":  {value: &yes, want: "true"},
			"false": {value: &no, want: "false"},
		} {
			t.Run(name, func(t *testing.T) {
				if got := optionalBool(tc.value); got != tc.want {
					t.Errorf("optionalBool = %q, want %q", got, tc.want)
				}
			})
		}
	})
}

// blockingRead is a read that does not return until it is released, which is
// how a stuck exec behaves.
type blockingRead struct {
	running     chan struct{}
	releaseOnce sync.Once
	released    chan struct{}
	returned    chan struct{}
}

func newBlockingRead() *blockingRead {
	return &blockingRead{
		running:  make(chan struct{}),
		released: make(chan struct{}),
		returned: make(chan struct{}),
	}
}

func (r *blockingRead) run() error {
	close(r.running)
	<-r.released
	close(r.returned)
	return nil
}

func (r *blockingRead) waitUntilRunning() {
	<-r.running
}

func (r *blockingRead) stillRunning() bool {
	select {
	case <-r.returned:
		return false
	default:
		return true
	}
}

func (r *blockingRead) release() {
	r.releaseOnce.Do(func() { close(r.released) })
}

func newTestPod() *v1.Pod {
	started := true
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNamespace},
		Status: v1.PodStatus{
			Phase:      v1.PodRunning,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: v1.ConditionTrue}},
			ContainerStatuses: []v1.ContainerStatus{{
				Name:  testRegular,
				Ready: true,
				State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
			}},
			EphemeralContainerStatuses: []v1.ContainerStatus{{
				Name:    testEphemeral,
				Started: &started,
				State:   v1.ContainerState{Running: &v1.ContainerStateRunning{}},
			}},
		},
	}
}

// newPodClientWithDeletion returns a client serving the test pod, plus the
// function that makes it disappear the way the fixture's own cleanup does.
func newPodClientWithDeletion() (*fakeclientset.Clientset, func()) {
	var mu sync.Mutex
	deleted := false

	client := fakeclientset.NewSimpleClientset(newTestPod())
	client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		defer mu.Unlock()
		if deleted {
			return true, nil, apierrors.NewNotFound(v1.Resource("pods"), testPodName)
		}
		return false, nil, nil
	})
	return client, func() {
		mu.Lock()
		defer mu.Unlock()
		deleted = true
	}
}

func countPodGets(t *testing.T, client clientset.Interface) int {
	t.Helper()
	fake, ok := client.(*fakeclientset.Clientset)
	if !ok {
		t.Fatalf("client is a %T, not a fake clientset", client)
	}
	count := 0
	for _, action := range fake.Actions() {
		if action.Matches("get", "pods") {
			count++
		}
	}
	return count
}

// syncBuffer collects output that the watchdog goroutine may still be writing
// while the test reads it.
type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// captureDiagnosticOutput collects what framework.Logf writes for the rest of
// the test.
func captureDiagnosticOutput(t *testing.T) *syncBuffer {
	t.Helper()
	buffer := &syncBuffer{}
	ginkgo.GinkgoWriter.TeeTo(buffer)
	t.Cleanup(ginkgo.GinkgoWriter.ClearTeeWriters)
	return buffer
}

// waitForOutput waits for the watchdog, which runs on its own goroutine, to
// have logged want.
func waitForOutput(t *testing.T, output *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(output.String(), want) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q; output:\n%s", want, output.String())
}
