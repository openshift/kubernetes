/*
Copyright 2025 The Kubernetes Authors.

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

package node

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// podWithSentinels builds a Pod whose every field that must not be logged
// holds a unique sentinel string, so a leak of any of them is detectable by
// searching the rendered diagnostics.
func podWithSentinels() *v1.Pod {
	deletionTimestamp := metav1.NewTime(time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC))
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "probe-test-pod",
			Namespace:         "sentinel-namespace",
			UID:               "sentinel-uid",
			DeletionTimestamp: &deletionTimestamp,
			Labels:            map[string]string{"sentinel-label-key": "sentinel-label-value"},
			Annotations:       map[string]string{"sentinel-annotation-key": "sentinel-annotation-value"},
		},
		Spec: v1.PodSpec{
			NodeName:           "sentinel-node-name",
			Hostname:           "sentinel-hostname",
			ServiceAccountName: "sentinel-service-account",
			InitContainers: []v1.Container{{
				Name:  "sentinel-init-spec-name",
				Image: "sentinel-init-image",
				Env:   []v1.EnvVar{{Name: "SENTINEL_ENV", Value: "sentinel-env-value"}},
			}},
			Containers: []v1.Container{{
				Name:  "sentinel-container-spec-name",
				Image: "sentinel-container-image",
			}},
		},
		Status: v1.PodStatus{
			Phase:   v1.PodRunning,
			PodIP:   "10.128.11.22",
			HostIP:  "10.0.33.44",
			Message: "sentinel-status-message",
			Reason:  "SentinelStatusReason",
			Conditions: []v1.PodCondition{{
				Type:               v1.PodReady,
				Status:             v1.ConditionTrue,
				Reason:             "ContainersReady",
				Message:            "sentinel-condition-message",
				LastTransitionTime: metav1.NewTime(time.Date(2026, 2, 3, 4, 5, 7, 0, time.UTC)),
			}},
			InitContainerStatuses: []v1.ContainerStatus{{
				Name:         "restartable-init",
				Ready:        true,
				RestartCount: 2,
				Image:        "sentinel-init-status-image",
				ImageID:      "sentinel-init-image-id",
				ContainerID:  "cri-o://sentinelcontainerid",
				State: v1.ContainerState{Running: &v1.ContainerStateRunning{
					StartedAt: metav1.NewTime(time.Date(2026, 2, 3, 4, 0, 0, 0, time.UTC)),
				}},
			}},
			ContainerStatuses: []v1.ContainerStatus{{
				Name:         "main",
				Ready:        false,
				RestartCount: 0,
				Image:        "sentinel-main-status-image",
				State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{
					Reason:  "SentinelWaitingReason",
					Message: "sentinel-waiting-message",
				}},
			}},
		},
	}
}

// TestNewPodReadinessDiagnosticRendersAllowlistedFields pins the complete
// rendered line rather than asserting on substrings, so that widening what the
// diagnostics emit - an added struct field, an added value - fails this test
// instead of slipping into a public CI artifact unnoticed.
func TestNewPodReadinessDiagnosticRendersAllowlistedFields(t *testing.T) {
	t.Parallel()

	want := "phase=Running" +
		" deletionTimestamp=" + podReadinessDeletionTimestampSet +
		" readyConditionStatus=True" +
		" readyConditionReason=ContainersReady" +
		" readyConditionLastTransitionTime=2026-02-03T04:05:07Z" +
		" [kind=init name=restartable-init ready=true state=Running restartCount=2]" +
		" [kind=container name=main ready=false state=Waiting restartCount=0]"

	if got := newPodReadinessDiagnostic(podWithSentinels()).String(); got != want {
		t.Errorf("rendered diagnostics =\n\t%s\nwant\n\t%s", got, want)
	}
}

func TestNewPodReadinessDiagnosticOmitsExcludedFields(t *testing.T) {
	t.Parallel()

	rendered := newPodReadinessDiagnostic(podWithSentinels()).String()

	// Everything that must never reach a public CI artifact: identity,
	// workload configuration, network and node identifiers, and every
	// free-form message or runtime-supplied reason.
	forbidden := []string{
		"sentinel-namespace",
		"sentinel-uid",
		"sentinel-label-key",
		"sentinel-label-value",
		"sentinel-annotation-key",
		"sentinel-annotation-value",
		"sentinel-node-name",
		"sentinel-hostname",
		"sentinel-service-account",
		"sentinel-init-spec-name",
		"sentinel-init-image",
		"SENTINEL_ENV",
		"sentinel-env-value",
		"sentinel-container-spec-name",
		"sentinel-container-image",
		"10.128.11.22",
		"10.0.33.44",
		"sentinel-status-message",
		"SentinelStatusReason",
		"sentinel-condition-message",
		"sentinel-init-status-image",
		"sentinel-init-image-id",
		"sentinelcontainerid",
		"sentinel-main-status-image",
		"SentinelWaitingReason",
		"sentinel-waiting-message",
		// The deletion timestamp is reported only as set or unset.
		"2026-02-03T04:05:06Z",
		// The container start time is not part of the allowlist.
		"2026-02-03T04:00:00Z",
		// The Pod name is not needed: the caller already logs which Pod it
		// waited for.
		"probe-test-pod",
	}
	for _, unwanted := range forbidden {
		if strings.Contains(rendered, unwanted) {
			t.Errorf("rendered diagnostics leaked %q\ngot: %s", unwanted, rendered)
		}
	}
}

func TestNewPodReadinessDiagnosticAlwaysPresentFields(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name string
		pod  *v1.Pod
		want string
	}{
		{
			name: "no ready condition",
			pod: &v1.Pod{Status: v1.PodStatus{
				Phase: v1.PodPending,
				Conditions: []v1.PodCondition{{
					Type:   v1.PodInitialized,
					Status: v1.ConditionTrue,
				}},
			}},
			want: "phase=Pending deletionTimestamp=" + podReadinessDeletionTimestampUnset +
				" readyConditionStatus=" + podReadinessConditionAbsent,
		},
		{
			// A Pod observed before its phase is set must still render the
			// phase key, so a missing field is never mistaken for a layout bug.
			name: "empty pod",
			pod:  &v1.Pod{},
			want: "phase=" + podReadinessPhaseUnknown +
				" deletionTimestamp=" + podReadinessDeletionTimestampUnset +
				" readyConditionStatus=" + podReadinessConditionAbsent,
		},
		{
			// A condition with neither reason nor transition time omits those
			// two optional keys and nothing else.
			name: "bare ready condition",
			pod: &v1.Pod{Status: v1.PodStatus{
				Phase: v1.PodRunning,
				Conditions: []v1.PodCondition{{
					Type:   v1.PodReady,
					Status: v1.ConditionFalse,
				}},
			}},
			want: "phase=Running deletionTimestamp=" + podReadinessDeletionTimestampUnset +
				" readyConditionStatus=False",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := newPodReadinessDiagnostic(testCase.pod).String(); got != testCase.want {
				t.Errorf("rendered diagnostics = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestNewPodReadinessDiagnosticSanitizesFreeFormReason(t *testing.T) {
	t.Parallel()

	pod := &v1.Pod{Status: v1.PodStatus{
		Phase: v1.PodRunning,
		Conditions: []v1.PodCondition{{
			Type:   v1.PodReady,
			Status: v1.ConditionFalse,
			// A reason is only documented as "one-word, CamelCase"; nothing
			// enforces it, so a sentence must not be rendered.
			Reason: "containers with unready status: [probe-test]",
		}},
		ContainerStatuses: []v1.ContainerStatus{{
			Name:  "name with spaces and \n newline",
			State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 137}},
		}},
	}}

	want := "phase=Running deletionTimestamp=" + podReadinessDeletionTimestampUnset +
		" readyConditionStatus=False" +
		" readyConditionReason=" + podReadinessValueRedacted +
		" [kind=container name=" + podReadinessValueRedacted +
		" ready=false state=" + podReadinessContainerStateTerminated + " restartCount=0]"

	got := newPodReadinessDiagnostic(pod).String()
	if got != want {
		t.Errorf("rendered diagnostics = %q, want %q", got, want)
	}
	// Spelled out separately so a future layout change cannot quietly turn
	// these into an accepted difference.
	if strings.Contains(got, "unready status") || strings.Contains(got, "\n") {
		t.Errorf("rendered diagnostics kept free-form text\ngot: %s", got)
	}
	// The terminated exit code is not part of the allowlist.
	if strings.Contains(got, "137") {
		t.Errorf("rendered diagnostics leaked the exit code\ngot: %s", got)
	}
}

func TestNewPodReadinessDiagnosticBoundsContainerCount(t *testing.T) {
	t.Parallel()

	statuses := func(prefix string, count int) []v1.ContainerStatus {
		result := make([]v1.ContainerStatus, 0, count)
		for i := 0; i < count; i++ {
			result = append(result, v1.ContainerStatus{
				Name:  fmt.Sprintf("%s-%d", prefix, i),
				State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
			})
		}
		return result
	}
	const over = podReadinessDiagnosticMaxContainers + 3

	for _, testCase := range []struct {
		name              string
		initCount         int
		containerCount    int
		wantInitReported  int
		wantInitOmitted   int
		wantRegReported   int
		wantRegOmitted    int
		wantNamesAbsent   []string
		wantNamesReported []string
	}{
		{
			name:              "regular containers over the bound",
			containerCount:    over,
			wantRegReported:   podReadinessDiagnosticMaxContainers,
			wantRegOmitted:    over - podReadinessDiagnosticMaxContainers,
			wantNamesAbsent:   []string{fmt.Sprintf("main-%d", podReadinessDiagnosticMaxContainers)},
			wantNamesReported: []string{"main-0"},
		},
		{
			// The bound is per kind: a Pod with many init containers must not
			// push the regular containers out of the snapshot, which is
			// exactly where a readiness failure is explained.
			name:              "both kinds over the bound",
			initCount:         over,
			containerCount:    over,
			wantInitReported:  podReadinessDiagnosticMaxContainers,
			wantInitOmitted:   over - podReadinessDiagnosticMaxContainers,
			wantRegReported:   podReadinessDiagnosticMaxContainers,
			wantRegOmitted:    over - podReadinessDiagnosticMaxContainers,
			wantNamesReported: []string{"init-0", "main-0"},
			wantNamesAbsent: []string{
				fmt.Sprintf("init-%d", podReadinessDiagnosticMaxContainers),
				fmt.Sprintf("main-%d", podReadinessDiagnosticMaxContainers),
			},
		},
		{
			name:              "both kinds within the bound",
			initCount:         1,
			containerCount:    1,
			wantInitReported:  1,
			wantRegReported:   1,
			wantNamesReported: []string{"init-0", "main-0"},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			pod := &v1.Pod{Status: v1.PodStatus{
				Phase:                 v1.PodRunning,
				InitContainerStatuses: statuses("init", testCase.initCount),
				ContainerStatuses:     statuses("main", testCase.containerCount),
			}}

			diagnostic := newPodReadinessDiagnostic(pod)

			reported := map[string]int{}
			for _, container := range diagnostic.containers {
				reported[container.kind]++
			}
			if got := reported[podReadinessContainerKindInit]; got != testCase.wantInitReported {
				t.Errorf("reported %d init containers, want %d", got, testCase.wantInitReported)
			}
			if got := reported[podReadinessContainerKindRegular]; got != testCase.wantRegReported {
				t.Errorf("reported %d regular containers, want %d", got, testCase.wantRegReported)
			}
			if got := diagnostic.omittedByKind[podReadinessContainerKindInit]; got != testCase.wantInitOmitted {
				t.Errorf("omitted %d init containers, want %d", got, testCase.wantInitOmitted)
			}
			if got := diagnostic.omittedByKind[podReadinessContainerKindRegular]; got != testCase.wantRegOmitted {
				t.Errorf("omitted %d regular containers, want %d", got, testCase.wantRegOmitted)
			}

			rendered := diagnostic.String()
			for _, name := range testCase.wantNamesReported {
				if !strings.Contains(rendered, "name="+name+" ") {
					t.Errorf("rendered diagnostics is missing container %q\ngot: %s", name, rendered)
				}
			}
			for _, name := range testCase.wantNamesAbsent {
				if strings.Contains(rendered, "name="+name+" ") {
					t.Errorf("rendered diagnostics exceeded the bound with %q\ngot: %s", name, rendered)
				}
			}
			for kind, want := range map[string]int{
				podReadinessContainerKindInit:    testCase.wantInitOmitted,
				podReadinessContainerKindRegular: testCase.wantRegOmitted,
			} {
				field := fmt.Sprintf("%s%s=%d", podReadinessOmittedKeyPrefix, kind, want)
				if want > 0 && !strings.Contains(rendered, field) {
					t.Errorf("rendered diagnostics is missing %q\ngot: %s", field, rendered)
				}
				if want == 0 && strings.Contains(rendered, podReadinessOmittedKeyPrefix+kind+"=") {
					t.Errorf("rendered diagnostics reports omissions for %s but none were dropped\ngot: %s", kind, rendered)
				}
			}
		})
	}
}

func TestPodReadinessContainerState(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name  string
		state v1.ContainerState
		want  string
	}{
		{name: "waiting", state: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{}}, want: podReadinessContainerStateWaiting},
		{name: "running", state: v1.ContainerState{Running: &v1.ContainerStateRunning{}}, want: podReadinessContainerStateRunning},
		{name: "terminated", state: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{}}, want: podReadinessContainerStateTerminated},
		{name: "empty", state: v1.ContainerState{}, want: podReadinessContainerStateUnknown},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := podReadinessContainerState(testCase.state); got != testCase.want {
				t.Errorf("podReadinessContainerState() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestSanitizePodReadinessValue(t *testing.T) {
	t.Parallel()

	longToken := strings.Repeat("a", podReadinessDiagnosticMaxValueLength+10)
	for _, testCase := range []struct {
		name  string
		value string
		want  string
	}{
		{name: "empty", value: "", want: ""},
		{name: "plain token", value: "ContainersNotReady", want: "ContainersNotReady"},
		{name: "timestamp", value: "2026-02-03T04:05:07Z", want: "2026-02-03T04:05:07Z"},
		{name: "spaces", value: "not ready", want: podReadinessValueRedacted},
		{name: "newline", value: "line\nbreak", want: podReadinessValueRedacted},
		{name: "equals sign", value: "key=value", want: podReadinessValueRedacted},
		{name: "bracket", value: "[probe-test]", want: podReadinessValueRedacted},
		{name: "non ascii", value: "réady", want: podReadinessValueRedacted},
		{name: "invalid utf8", value: "ready\xff", want: podReadinessValueRedacted},
		{
			name:  "too long",
			value: longToken,
			want:  longToken[:podReadinessDiagnosticMaxValueLength] + podReadinessValueTruncatedSuffix,
		},
		{
			// Untrusted text that is also over-length must be replaced whole,
			// never truncated: truncating would still emit the first bytes of
			// a free-form message.
			name:  "too long and not a token",
			value: strings.Repeat("a b ", podReadinessDiagnosticMaxValueLength),
			want:  podReadinessValueRedacted,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := sanitizePodReadinessValue(testCase.value); got != testCase.want {
				t.Errorf("sanitizePodReadinessValue(%q) = %q, want %q", testCase.value, got, testCase.want)
			}
		})
	}
}

func TestPodReadinessDiagnosticRecorderSummary(t *testing.T) {
	t.Parallel()

	recorder := &podReadinessDiagnosticRecorder{}

	if got, want := recorder.summary(), podReadinessDiagnosticLogPrefix+" "+podReadinessDiagnosticNoneObserved; got != want {
		t.Errorf("summary() before any observation = %q, want %q", got, want)
	}

	recorder.record(nil)
	if got, want := recorder.summary(), podReadinessDiagnosticLogPrefix+" "+podReadinessDiagnosticNoneObserved; got != want {
		t.Errorf("summary() after a nil pod = %q, want %q", got, want)
	}

	recorder.record(&v1.Pod{Status: v1.PodStatus{Phase: v1.PodRunning}})
	recorder.record(&v1.Pod{Status: v1.PodStatus{Phase: v1.PodFailed}})

	summary := recorder.summary()
	if !strings.HasPrefix(summary, podReadinessDiagnosticLogPrefix+" ") {
		t.Errorf("summary() = %q, want the %q prefix", summary, podReadinessDiagnosticLogPrefix)
	}
	if !strings.Contains(summary, "phase=Failed") {
		t.Errorf("summary() did not keep the last observed pod\ngot: %s", summary)
	}
	if strings.Contains(summary, "phase=Running") {
		t.Errorf("summary() kept a superseded observation\ngot: %s", summary)
	}
}

// TestPodReadinessDiagnosticRecorderConcurrentAccess exercises the recorder the
// way the informer does: events arrive on another goroutine while the test
// goroutine reads the summary. Run with -race to be meaningful.
func TestPodReadinessDiagnosticRecorderConcurrentAccess(t *testing.T) {
	t.Parallel()

	recorder := &podReadinessDiagnosticRecorder{}
	var waitGroup sync.WaitGroup

	waitGroup.Add(2)
	go func() {
		defer waitGroup.Done()
		for i := 0; i < 100; i++ {
			recorder.record(&v1.Pod{Status: v1.PodStatus{Phase: v1.PodRunning}})
		}
	}()
	go func() {
		defer waitGroup.Done()
		for i := 0; i < 100; i++ {
			_ = recorder.summary()
		}
	}()
	waitGroup.Wait()

	if !strings.Contains(recorder.summary(), "phase=Running") {
		t.Errorf("summary() = %q, want the recorded phase", recorder.summary())
	}
}
