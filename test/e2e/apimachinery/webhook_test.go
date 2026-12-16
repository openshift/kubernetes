/*
Copyright 2026 The Kubernetes Authors.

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

package apimachinery

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

// excludedValue is planted in every field the webhook failure diagnostics must not
// report. A spec failure is published as a public CI artifact, so free-form messages,
// node identifiers and endpoint addresses have to stay out of the snapshots.
const excludedValue = "MUST-NOT-BE-REPORTED"

// Unknown reasons that the API could legitimately carry. None of them is in
// webhookDiagnosticReasons, so none of them may appear in a report.
const (
	unknownReason            = "Nope"
	unknownReasonWithSpace   = "Nope " + excludedValue
	unknownReasonWithNewline = "Nope\n" + excludedValue
)

func TestNewWebhookDeploymentSnapshot(t *testing.T) {
	t.Parallel()

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: excludedValue, Generation: 3},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](1)},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration:  2,
			Replicas:            1,
			UpdatedReplicas:     1,
			ReadyReplicas:       0,
			AvailableReplicas:   0,
			UnavailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{
				Type:    appsv1.DeploymentAvailable,
				Status:  v1.ConditionFalse,
				Reason:  "MinimumReplicasUnavailable",
				Message: excludedValue,
			}, {
				Type:   appsv1.DeploymentProgressing,
				Status: v1.ConditionTrue,
				// An empty reason must still render as a stable token.
			}},
		},
	}

	got := newWebhookDeploymentSnapshot(deployment)
	want := webhookDeploymentSnapshot{
		Generation:          3,
		ObservedGeneration:  2,
		DesiredReplicas:     1,
		Replicas:            1,
		UpdatedReplicas:     1,
		ReadyReplicas:       0,
		AvailableReplicas:   0,
		UnavailableReplicas: 1,
		Conditions:          []string{"Available=False(MinimumReplicasUnavailable)", "Progressing=True(None)"},
	}
	assertRenders(t, got, want)
	assertNoExcludedValue(t, got)
}

func TestNewWebhookPodSnapshot(t *testing.T) {
	t.Parallel()

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: excludedValue},
		Spec:       v1.PodSpec{NodeName: excludedValue},
		Status: v1.PodStatus{
			Phase:  v1.PodRunning,
			Reason: excludedValue,
			HostIP: excludedValue,
			PodIP:  excludedValue,
			Conditions: []v1.PodCondition{{
				Type:    v1.PodReady,
				Status:  v1.ConditionFalse,
				Reason:  "ContainersNotReady",
				Message: excludedValue,
			}},
			ContainerStatuses: []v1.ContainerStatus{{
				Name:         "sample-webhook",
				Ready:        false,
				Started:      ptr.To(true),
				RestartCount: 4,
				State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{
					Reason:  "CrashLoopBackOff",
					Message: excludedValue,
				}},
				LastTerminationState: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{
					Reason:   "Error",
					ExitCode: 2,
					Signal:   9,
					Message:  excludedValue,
				}},
			}},
		},
	}

	got := newWebhookPodSnapshot(pod)
	want := webhookPodSnapshot{
		Phase:      string(v1.PodRunning),
		Deleting:   false,
		Conditions: []string{"Ready=False(ContainersNotReady)"},
		Containers: []string{"sample-webhook ready=false started=true restarts=4 state=Waiting(CrashLoopBackOff) lastState=Terminated(Error,exitCode=2,signal=9)"},
	}
	assertRenders(t, got, want)
	assertNoExcludedValue(t, got)

	deleting := pod.DeepCopy()
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	if !newWebhookPodSnapshot(deleting).Deleting {
		t.Error("newWebhookPodSnapshot() did not report a pod with a deletion timestamp as deleting")
	}
}

func TestNewWebhookServiceSnapshot(t *testing.T) {
	t.Parallel()

	const expectedPort, expectedTargetPort = int32(8443), int32(8444)

	testCases := []struct {
		name     string
		selector map[string]string
		ports    []v1.ServicePort
		want     webhookServiceSnapshot
	}{{
		name:     "the fixture service",
		selector: map[string]string{"webhook": "true"},
		ports: []v1.ServicePort{{
			Protocol:   v1.ProtocolTCP,
			Port:       expectedPort,
			TargetPort: intstr.FromInt32(expectedTargetPort),
		}},
		want: webhookServiceSnapshot{
			Ports:                  []string{"8443/TCP->8444"},
			SelectsWebhookPods:     true,
			MatchesExpectedMapping: true,
		},
	}, {
		name:     "a selector that does not select the webhook pods",
		selector: map[string]string{"webhook": "false"},
		ports: []v1.ServicePort{{
			Protocol:   v1.ProtocolTCP,
			Port:       expectedPort,
			TargetPort: intstr.FromInt32(expectedTargetPort),
		}},
		want: webhookServiceSnapshot{
			Ports:                  []string{"8443/TCP->8444"},
			SelectsWebhookPods:     false,
			MatchesExpectedMapping: true,
		},
	}, {
		name:     "an empty selector selects nothing",
		selector: nil,
		want:     webhookServiceSnapshot{},
	}, {
		name:     "an unknown protocol is replaced",
		selector: map[string]string{"webhook": "true"},
		ports: []v1.ServicePort{{
			Protocol:   v1.Protocol(excludedValue),
			Port:       expectedPort,
			TargetPort: intstr.FromInt32(expectedTargetPort),
		}},
		want: webhookServiceSnapshot{
			Ports:                  []string{"8443/" + webhookDiagnosticOtherReason + "->8444"},
			SelectsWebhookPods:     true,
			MatchesExpectedMapping: true,
		},
	}, {
		name:     "a port mapped to the wrong target port",
		selector: map[string]string{"webhook": "true"},
		ports: []v1.ServicePort{{
			Protocol:   v1.ProtocolTCP,
			Port:       expectedPort,
			TargetPort: intstr.FromInt32(9999),
		}},
		want: webhookServiceSnapshot{
			Ports:                  []string{"8443/TCP->9999"},
			SelectsWebhookPods:     true,
			MatchesExpectedMapping: false,
		},
	}, {
		name:     "a named target port is reported only as named",
		selector: map[string]string{"webhook": "true"},
		ports: []v1.ServicePort{{
			Protocol:   v1.ProtocolTCP,
			Port:       expectedPort,
			TargetPort: intstr.FromString(excludedValue),
		}},
		want: webhookServiceSnapshot{
			Ports:                  []string{"8443/TCP->" + webhookDiagnosticNamedPort},
			SelectsWebhookPods:     true,
			MatchesExpectedMapping: false,
		},
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			service := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: excludedValue},
				Spec:       v1.ServiceSpec{Selector: tc.selector, Ports: tc.ports, ClusterIP: excludedValue},
			}
			want := tc.want
			want.ExpectedPort = expectedPort
			want.ExpectedTargetPort = expectedTargetPort

			got := newWebhookServiceSnapshot(service, expectedPort, expectedTargetPort)
			assertRenders(t, got, want)
			assertNoExcludedValue(t, got)
		})
	}
}

func TestNewWebhookEndpointSliceSnapshot(t *testing.T) {
	t.Parallel()

	// Every identifying field carries the excluded value: neither the addresses, the
	// target reference nor the node may reach the report.
	endpoint := func(ready, serving *bool) discoveryv1.Endpoint {
		return discoveryv1.Endpoint{
			Addresses:  []string{excludedValue},
			TargetRef:  &v1.ObjectReference{Kind: "Pod", Name: excludedValue},
			NodeName:   ptr.To(excludedValue),
			Conditions: discoveryv1.EndpointConditions{Ready: ready, Serving: serving},
		}
	}

	t.Run("reports conditions without addresses", func(t *testing.T) {
		t.Parallel()
		slice := &discoveryv1.EndpointSlice{
			ObjectMeta:  metav1.ObjectMeta{Name: excludedValue},
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports: []discoveryv1.EndpointPort{{
				Port:     ptr.To[int32](8444),
				Protocol: ptr.To(v1.ProtocolTCP),
			}},
			Endpoints: []discoveryv1.Endpoint{
				endpoint(ptr.To(false), ptr.To(true)),
				// A nil condition must not be reported as false.
				endpoint(nil, nil),
			},
		}

		got := newWebhookEndpointSliceSnapshot(slice)
		want := webhookEndpointSliceSnapshot{
			AddressType: string(discoveryv1.AddressTypeIPv4),
			Ports:       []string{"8444/TCP"},
			Endpoints: []string{
				"[0] ready=false serving=true terminating=unset",
				"[1] ready=unset serving=unset terminating=unset",
			},
		}
		assertRenders(t, got, want)
		assertNoExcludedValue(t, got)
	})

	t.Run("caps the endpoints it reports", func(t *testing.T) {
		t.Parallel()
		slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: excludedValue}}
		for i := 0; i < webhookDiagnosticsMaxItems+3; i++ {
			slice.Endpoints = append(slice.Endpoints, endpoint(ptr.To(true), ptr.To(true)))
		}

		got := newWebhookEndpointSliceSnapshot(slice)
		if len(got.Endpoints) != webhookDiagnosticsMaxItems+1 {
			t.Fatalf("reported %d endpoint entries, want %d including the omission notice",
				len(got.Endpoints), webhookDiagnosticsMaxItems+1)
		}
		if notice := got.Endpoints[len(got.Endpoints)-1]; notice != "(3 further endpoint(s) omitted)" {
			t.Errorf("last entry = %q, want the omission notice", notice)
		}
		assertNoExcludedValue(t, got)
	})

	t.Run("replaces an unknown address type and protocol", func(t *testing.T) {
		t.Parallel()
		slice := &discoveryv1.EndpointSlice{
			ObjectMeta:  metav1.ObjectMeta{Name: excludedValue},
			AddressType: discoveryv1.AddressType(excludedValue),
			Ports: []discoveryv1.EndpointPort{{
				Name:     ptr.To(excludedValue),
				Port:     ptr.To[int32](8444),
				Protocol: ptr.To(v1.Protocol(excludedValue)),
			}},
		}

		got := newWebhookEndpointSliceSnapshot(slice)
		if got.AddressType != webhookDiagnosticOtherReason {
			t.Errorf("AddressType = %q, want %q", got.AddressType, webhookDiagnosticOtherReason)
		}
		if want := "8444/" + webhookDiagnosticOtherReason; got.Ports[0] != want {
			t.Errorf("port = %q, want %q", got.Ports[0], want)
		}
		assertNoExcludedValue(t, got)
	})

	t.Run("handles a slice with no endpoints", func(t *testing.T) {
		t.Parallel()
		got := newWebhookEndpointSliceSnapshot(&discoveryv1.EndpointSlice{})
		if len(got.Endpoints) != 0 || len(got.Ports) != 0 {
			t.Errorf("newWebhookEndpointSliceSnapshot() = %+v, want empty ports and endpoints", got)
		}
	})
}

func TestWebhookDiagnosticErrorReporting(t *testing.T) {
	t.Parallel()

	notFound := apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, excludedValue)
	opaque := errors.New(excludedValue)

	testCases := []struct {
		name     string
		err      error
		wantText string
		wantCode int32
	}{
		{name: "no error", err: nil, wantText: "None", wantCode: 0},
		{name: "diagnostic timeout", err: context.DeadlineExceeded, wantText: "DiagnosticTimeout", wantCode: 0},
		{name: "diagnostic cancelled", err: context.Canceled, wantText: "DiagnosticCanceled", wantCode: 0},
		{name: "apiserver status error", err: notFound, wantText: "NotFound", wantCode: http.StatusNotFound},
		{name: "wrapped apiserver status error", err: fmt.Errorf("get: %w", notFound), wantText: "NotFound", wantCode: http.StatusNotFound},
		{name: "opaque error", err: opaque, wantText: "Unknown", wantCode: 0},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := webhookDiagnosticReasonForError(tc.err); got != tc.wantText {
				t.Errorf("webhookDiagnosticReasonForError() = %q, want %q", got, tc.wantText)
			}
			if got := webhookDiagnosticCodeForError(tc.err); got != tc.wantCode {
				t.Errorf("webhookDiagnosticCodeForError() = %d, want %d", got, tc.wantCode)
			}
			// The error text itself must never reach the report.
			if tc.err != nil && strings.Contains(tc.err.Error(), excludedValue) {
				assertNoExcludedValue(t, webhookDiagnosticReasonForError(tc.err))
			}
		})
	}
}

func TestWebhookContainerStateSummary(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		state v1.ContainerState
		want  string
	}{
		{name: "unset", state: v1.ContainerState{}, want: "None"},
		{name: "running", state: v1.ContainerState{Running: &v1.ContainerStateRunning{StartedAt: metav1.Now()}}, want: "Running"},
		{
			name:  "waiting",
			state: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: excludedValue}},
			want:  "Waiting(ImagePullBackOff)",
		},
		{
			name:  "waiting without a reason",
			state: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{}},
			want:  "Waiting(None)",
		},
		{
			name: "terminated",
			state: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{
				Reason: "OOMKilled", ExitCode: 137, Signal: 9, Message: excludedValue,
			}},
			want: "Terminated(OOMKilled,exitCode=137,signal=9)",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := webhookContainerStateSummary(tc.state)
			if got != tc.want {
				t.Errorf("webhookContainerStateSummary() = %q, want %q", got, tc.want)
			}
			assertNoExcludedValue(t, got)
		})
	}
}

func TestWebhookDiagnosticReason(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		reason string
		want   string
	}{
		{name: "empty", reason: "", want: webhookDiagnosticNoReason},
		{name: "allowlisted kubelet reason", reason: "CrashLoopBackOff", want: "CrashLoopBackOff"},
		{name: "allowlisted deployment reason", reason: "MinimumReplicasUnavailable", want: "MinimumReplicasUnavailable"},
		{name: "allowlisted status reason", reason: string(metav1.StatusReasonForbidden), want: "Forbidden"},
		// Condition and container reasons are free-form strings in the API, so an
		// unrecognised value must never reach the report, however short it is.
		{name: "unknown short reason", reason: unknownReason, want: webhookDiagnosticOtherReason},
		{name: "unknown reason with whitespace", reason: unknownReasonWithSpace, want: webhookDiagnosticOtherReason},
		{name: "unknown reason with a newline", reason: unknownReasonWithNewline, want: webhookDiagnosticOtherReason},
		{name: "unknown reason that is only whitespace", reason: " \t\n", want: webhookDiagnosticOtherReason},
		{name: "allowlisted reason with trailing whitespace", reason: "Error ", want: webhookDiagnosticOtherReason},
		{name: "allowlisted reason in the wrong case", reason: "error", want: webhookDiagnosticOtherReason},
		{name: "unknown long reason", reason: strings.Repeat("R", 512), want: webhookDiagnosticOtherReason},
		{name: "unknown reason with a format verb", reason: "%s%d%v", want: webhookDiagnosticOtherReason},
		{name: "unknown reason with a terminal escape", reason: "\x1b[31mNope\x1b[0m", want: webhookDiagnosticOtherReason},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := webhookDiagnosticReason(tc.reason)
			if got != tc.want {
				t.Errorf("webhookDiagnosticReason(%q) = %q, want %q", tc.reason, got, tc.want)
			}
		})
	}
}

// TestWebhookDiagnosticAllowlistsAreFixedTokens checks that every value the allowlists
// admit is itself a plain token, so that admitting one can never publish punctuation,
// whitespace, a newline or a terminal escape into the report.
func TestWebhookDiagnosticAllowlistsAreFixedTokens(t *testing.T) {
	t.Parallel()

	allowlists := map[string]sets.Set[string]{
		"reasons":          webhookDiagnosticReasons,
		"condition types":  webhookDiagnosticConditionTypes,
		"condition status": webhookDiagnosticConditionStatuses,
		"pod phases":       webhookDiagnosticPodPhases,
		"container names":  webhookDiagnosticContainerNames,
		"protocols":        webhookDiagnosticProtocols,
		"address types":    webhookDiagnosticAddressTypes,
	}

	for name, allowlist := range allowlists {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if allowlist.Len() == 0 {
				t.Fatalf("the %s allowlist is empty", name)
			}
			for value := range allowlist {
				if value == "" {
					t.Errorf("the %s allowlist contains an empty value", name)
					continue
				}
				if value != strings.TrimSpace(value) || strings.ContainsAny(value, " \t\r\n") {
					t.Errorf("allowlisted %s value %q contains whitespace", name, value)
				}
				for _, r := range value {
					if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
						t.Errorf("allowlisted %s value %q contains the character %q, which is not a plain token character", name, value, r)
						break
					}
				}
			}
		})
	}
}

// TestWebhookDiagnosticToken covers the shared mapping every tokenised field uses.
func TestWebhookDiagnosticToken(t *testing.T) {
	t.Parallel()

	allowed := sets.New("Known")
	testCases := []struct {
		name  string
		value string
		want  string
	}{
		{name: "empty", value: "", want: webhookDiagnosticNoReason},
		{name: "allowlisted", value: "Known", want: "Known"},
		{name: "unknown", value: unknownReason, want: webhookDiagnosticOtherReason},
		{name: "unknown with a newline", value: unknownReasonWithNewline, want: webhookDiagnosticOtherReason},
		{name: "unknown that only differs in case", value: "known", want: webhookDiagnosticOtherReason},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := webhookDiagnosticToken(tc.value, allowed); got != tc.want {
				t.Errorf("webhookDiagnosticToken(%q) = %q, want %q", tc.value, got, tc.want)
			}
		})
	}
}

// TestWebhookContainerNameMatchesFixture guards the contract that the container name
// allowlist describes the container deployWebhookAndService actually creates.
func TestWebhookContainerNameMatchesFixture(t *testing.T) {
	t.Parallel()

	if !webhookDiagnosticContainerNames.Has(webhookContainerName) {
		t.Errorf("the container name allowlist %v does not contain the fixture container %q",
			webhookDiagnosticContainerNames, webhookContainerName)
	}
}

func TestFormatWebhookDiagnosticBool(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		value *bool
		want  string
	}{
		{name: "unset", value: nil, want: "unset"},
		{name: "true", value: ptr.To(true), want: "true"},
		{name: "false", value: ptr.To(false), want: "false"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := formatWebhookDiagnosticBool(tc.value); got != tc.want {
				t.Errorf("formatWebhookDiagnosticBool() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWebhookFixtureSelectors guards the contract the diagnostics rely on: the webhook
// pods carry a selectable set of labels, and the webhook service selects them. Without
// the first the diagnostics would list every pod in the namespace; without the second
// SelectsWebhookPods would report a meaningless value.
func TestWebhookFixtureSelectors(t *testing.T) {
	t.Parallel()

	if len(webhookPodLabels) == 0 {
		t.Fatal("webhookPodLabels is empty, the diagnostics would list every pod in the namespace")
	}
	if len(webhookServiceSelector) == 0 {
		t.Fatal("webhookServiceSelector is empty, the webhook service would select every pod in the namespace")
	}
	if !webhookServiceSelector.AsSelector().Matches(webhookPodLabels) {
		t.Errorf("the webhook service selector %v does not select the webhook pod labels %v",
			webhookServiceSelector, webhookPodLabels)
	}
}

// assertRenders fails the test when a snapshot does not render exactly as expected.
// The rendered form is compared because that is what reaches the CI artifact.
func assertRenders(t *testing.T, got, want any) {
	t.Helper()
	if rendered, wantRendered := fmt.Sprintf("%+v", got), fmt.Sprintf("%+v", want); rendered != wantRendered {
		t.Errorf("snapshot = %s, want %s", rendered, wantRendered)
	}
}

// assertNoExcludedValue fails the test when a rendered snapshot carries a value the
// diagnostics must not publish.
func assertNoExcludedValue(t *testing.T, snapshot any) {
	t.Helper()
	if rendered := fmt.Sprintf("%+v", snapshot); strings.Contains(rendered, excludedValue) {
		t.Errorf("snapshot reports an excluded value: %s", rendered)
	}
}

// webhookPod builds a synthetic webhook pod carrying the fixture labels.
func webhookPod(name string, extraLabels map[string]string) *v1.Pod {
	podLabels := map[string]string{}
	maps.Copy(podLabels, webhookPodLabels)
	maps.Copy(podLabels, extraLabels)
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: diagnosticsNamespace, Labels: podLabels},
		Spec:       v1.PodSpec{NodeName: excludedValue},
		Status:     v1.PodStatus{Phase: v1.PodRunning, HostIP: excludedValue},
	}
}

const diagnosticsNamespace = "webhook-1234"

// TestCollectWebhookSnapshots exercises the lookups against a fake clientset: they must
// read only the resources this spec creates, in this namespace, and must cap what they
// report.
func TestCollectWebhookSnapshots(t *testing.T) {
	t.Parallel()

	t.Run("pods are selected by the fixture labels and capped", func(t *testing.T) {
		t.Parallel()
		objects := []runtime.Object{
			// An unrelated pod in the same namespace must not be reported.
			&v1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "unrelated", Namespace: diagnosticsNamespace,
				Labels: map[string]string{"app": "something-else"},
			}},
			// A webhook pod in another namespace must not be reported either.
			func() runtime.Object {
				other := webhookPod("other-namespace", nil)
				other.Namespace = "webhook-markers-9999"
				return other
			}(),
		}
		for i := 0; i < webhookDiagnosticsMaxItems+2; i++ {
			objects = append(objects, webhookPod(fmt.Sprintf("sample-webhook-deployment-%d", i), nil))
		}
		client := fake.NewSimpleClientset(objects...)

		report, err := collectWebhookPodSnapshots(context.Background(), client, diagnosticsNamespace)
		if err != nil {
			t.Fatalf("collectWebhookPodSnapshots() returned %v, want no error", err)
		}
		if report.Total != webhookDiagnosticsMaxItems+2 {
			t.Errorf("Total = %d, want %d; the selector must exclude unrelated and out-of-namespace pods",
				report.Total, webhookDiagnosticsMaxItems+2)
		}
		if len(report.Snapshots) != webhookDiagnosticsMaxItems || report.Omitted != 2 {
			t.Errorf("reported %d snapshot(s) with Omitted=%d, want %d and 2",
				len(report.Snapshots), report.Omitted, webhookDiagnosticsMaxItems)
		}
		assertNoExcludedValue(t, report)
	})

	t.Run("endpointslices are selected by the service name label", func(t *testing.T) {
		t.Parallel()
		// The snapshots carry no names, so the two slices are told apart by their port.
		client := fake.NewSimpleClientset(
			&discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Name: serviceName + "-abcde", Namespace: diagnosticsNamespace,
					Labels: map[string]string{discoveryv1.LabelServiceName: serviceName},
				},
				Ports: []discoveryv1.EndpointPort{{Port: ptr.To[int32](8444), Protocol: ptr.To(v1.ProtocolTCP)}},
			},
			&discoveryv1.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Name: "unrelated-fghij", Namespace: diagnosticsNamespace,
					Labels: map[string]string{discoveryv1.LabelServiceName: "unrelated"},
				},
				Ports: []discoveryv1.EndpointPort{{Port: ptr.To[int32](9999), Protocol: ptr.To(v1.ProtocolTCP)}},
			},
		)

		report, err := collectWebhookEndpointSliceSnapshots(context.Background(), client, diagnosticsNamespace)
		if err != nil {
			t.Fatalf("collectWebhookEndpointSliceSnapshots() returned %v, want no error", err)
		}
		if report.Total != 1 || len(report.Snapshots) != 1 {
			t.Fatalf("Total = %d with %d snapshot(s), want 1 and 1", report.Total, len(report.Snapshots))
		}
		if got, want := report.Snapshots[0].Ports, []string{"8444/TCP"}; !reflect.DeepEqual(got, want) {
			t.Errorf("reported endpointslice ports %v, want %v from the slice backing the webhook service", got, want)
		}
	})

	t.Run("the deployment and service are read by their fixture names", func(t *testing.T) {
		t.Parallel()
		// The snapshots carry no names, so each object is told apart by a field only
		// the fixture-named one sets.
		client := fake.NewSimpleClientset(
			&appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: deploymentName, Namespace: diagnosticsNamespace, Generation: 7},
			},
			&appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: diagnosticsNamespace, Generation: 99},
			},
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: diagnosticsNamespace},
				Spec: v1.ServiceSpec{Ports: []v1.ServicePort{{
					Protocol: v1.ProtocolTCP, Port: 8443, TargetPort: intstr.FromInt32(8444),
				}}},
			},
			&v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: diagnosticsNamespace},
				Spec: v1.ServiceSpec{Ports: []v1.ServicePort{{
					Protocol: v1.ProtocolTCP, Port: 9999, TargetPort: intstr.FromInt32(9999),
				}}},
			},
		)

		deployment, err := collectWebhookDeploymentSnapshot(context.Background(), client, diagnosticsNamespace)
		if err != nil {
			t.Fatalf("collectWebhookDeploymentSnapshot() returned %v, want no error", err)
		}
		if deployment.Generation != 7 {
			t.Errorf("read a deployment with generation %d, want the fixture's 7", deployment.Generation)
		}
		service, err := collectWebhookServiceSnapshot(context.Background(), client, diagnosticsNamespace, 8443, 8444)
		if err != nil {
			t.Fatalf("collectWebhookServiceSnapshot() returned %v, want no error", err)
		}
		if got, want := service.Ports, []string{"8443/TCP->8444"}; !reflect.DeepEqual(got, want) {
			t.Errorf("read a service with ports %v, want the fixture's %v", got, want)
		}
	})

	t.Run("a missing resource is returned as an error, not a panic", func(t *testing.T) {
		t.Parallel()
		client := fake.NewSimpleClientset()

		if _, err := collectWebhookDeploymentSnapshot(context.Background(), client, diagnosticsNamespace); !apierrors.IsNotFound(err) {
			t.Errorf("collectWebhookDeploymentSnapshot() returned %v, want a NotFound error", err)
		}
		if _, err := collectWebhookServiceSnapshot(context.Background(), client, diagnosticsNamespace, 8443, 8444); !apierrors.IsNotFound(err) {
			t.Errorf("collectWebhookServiceSnapshot() returned %v, want a NotFound error", err)
		}
		// An empty namespace is an empty report, not an error.
		report, err := collectWebhookPodSnapshots(context.Background(), client, diagnosticsNamespace)
		if err != nil || report.Total != 0 || report.Omitted != 0 || len(report.Snapshots) != 0 {
			t.Errorf("collectWebhookPodSnapshots() = %+v, %v, want an empty report and no error", report, err)
		}
	})
}

// TestCapWebhookDiagnosticItems covers the bound every repeated diagnostic field uses.
func TestCapWebhookDiagnosticItems(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		size        int
		wantCapped  int
		wantOmitted int
	}{
		{name: "nil", size: 0, wantCapped: 0, wantOmitted: 0},
		{name: "under the cap", size: webhookDiagnosticsMaxItems - 1, wantCapped: webhookDiagnosticsMaxItems - 1},
		{name: "exactly the cap", size: webhookDiagnosticsMaxItems, wantCapped: webhookDiagnosticsMaxItems},
		{name: "over the cap", size: webhookDiagnosticsMaxItems + 4, wantCapped: webhookDiagnosticsMaxItems, wantOmitted: 4},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			items := make([]int, tc.size)
			capped, omitted := capWebhookDiagnosticItems(items)
			if len(capped) != tc.wantCapped || omitted != tc.wantOmitted {
				t.Errorf("capWebhookDiagnosticItems(%d items) = %d capped, %d omitted; want %d and %d",
					tc.size, len(capped), omitted, tc.wantCapped, tc.wantOmitted)
			}

			entries := appendWebhookDiagnosticOmission(nil, omitted, "thing")
			if tc.wantOmitted == 0 {
				if entries != nil {
					t.Errorf("appendWebhookDiagnosticOmission() = %v, want no notice when nothing was omitted", entries)
				}
				return
			}
			want := fmt.Sprintf("(%d further thing(s) omitted)", tc.wantOmitted)
			if len(entries) != 1 || entries[0] != want {
				t.Errorf("appendWebhookDiagnosticOmission() = %v, want [%q]", entries, want)
			}
		})
	}
}

// TestSnapshotsRejectUnknownReasons plants reasons that are not in
// webhookDiagnosticReasons, including values carrying whitespace and a newline, in
// every status field the snapshots read, and checks that none of them reaches the
// rendered report. Condition and container reasons are free-form strings in the API, so
// this is the property that keeps a spec failure safe to publish as a CI artifact.
func TestSnapshotsRejectUnknownReasons(t *testing.T) {
	t.Parallel()

	unknown := []string{unknownReason, unknownReasonWithSpace, unknownReasonWithNewline}

	for _, reason := range unknown {
		t.Run(fmt.Sprintf("reason %q", reason), func(t *testing.T) {
			t.Parallel()

			other := webhookDiagnosticOtherReason

			// Deployment status conditions are not validated by the apiserver at all,
			// so the type and the status are as untrusted as the reason.
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: deploymentName},
				Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{
					Type: appsv1.DeploymentAvailable, Status: v1.ConditionFalse, Reason: reason,
				}, {
					Type:   appsv1.DeploymentConditionType(reason),
					Status: v1.ConditionStatus(reason),
					Reason: reason,
				}}},
			}
			deploymentSnapshot := newWebhookDeploymentSnapshot(deployment)
			if got, want := deploymentSnapshot.Conditions[0], "Available=False("+other+")"; got != want {
				t.Errorf("deployment condition = %q, want %q", got, want)
			}
			if got, want := deploymentSnapshot.Conditions[1], fmt.Sprintf("%s=%s(%s)", other, other, other); got != want {
				t.Errorf("deployment condition = %q, want %q", got, want)
			}

			// A readiness gate lets a pod spec name any condition type, and neither the
			// phase nor the container name is validated on a status update.
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "sample-webhook-deployment-7d4c9f-abcde"},
				Status: v1.PodStatus{
					Phase: v1.PodPhase(reason),
					Conditions: []v1.PodCondition{
						{Type: v1.PodReady, Status: v1.ConditionFalse, Reason: reason},
						{Type: v1.PodConditionType(reason), Status: v1.ConditionStatus(reason), Reason: reason},
					},
					ContainerStatuses: []v1.ContainerStatus{{
						Name:                 reason,
						State:                v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: reason}},
						LastTerminationState: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{Reason: reason}},
					}},
				},
			}
			podSnapshot := newWebhookPodSnapshot(pod)
			if podSnapshot.Phase != other {
				t.Errorf("pod phase = %q, want %q", podSnapshot.Phase, other)
			}
			if got, want := podSnapshot.Conditions[0], "Ready=False("+other+")"; got != want {
				t.Errorf("pod condition = %q, want %q", got, want)
			}
			if got, want := podSnapshot.Conditions[1], fmt.Sprintf("%s=%s(%s)", other, other, other); got != want {
				t.Errorf("pod condition = %q, want %q", got, want)
			}
			if got, want := podSnapshot.Containers[0],
				fmt.Sprintf("%s ready=false started=false restarts=0 state=Waiting(%s) lastState=Terminated(%s,exitCode=0,signal=0)",
					other, other, other); got != want {
				t.Errorf("pod container = %q, want %q", got, want)
			}

			// A status error whose reason the apiserver invented must be replaced too.
			statusErr := &apierrors.StatusError{ErrStatus: metav1.Status{
				Code: http.StatusTeapot, Reason: metav1.StatusReason(reason), Message: excludedValue,
			}}
			if got := webhookDiagnosticReasonForError(statusErr); got != webhookDiagnosticOtherReason {
				t.Errorf("webhookDiagnosticReasonForError() = %q, want %q", got, webhookDiagnosticOtherReason)
			}

			// The service and the slice have no reasons, but every string they do
			// carry is equally server-controlled: the object name, the protocol, the
			// address type and a named target port.
			service := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: reason},
				Spec: v1.ServiceSpec{
					ClusterIP: reason,
					Selector:  map[string]string{"webhook": reason},
					Ports: []v1.ServicePort{{
						Name:       reason,
						Protocol:   v1.Protocol(reason),
						Port:       8443,
						TargetPort: intstr.FromString(reason),
					}},
				},
			}
			serviceSnapshot := newWebhookServiceSnapshot(service, 8443, 8444)
			if got, want := serviceSnapshot.Ports[0], fmt.Sprintf("8443/%s->%s", other, webhookDiagnosticNamedPort); got != want {
				t.Errorf("service port = %q, want %q", got, want)
			}
			if serviceSnapshot.SelectsWebhookPods {
				t.Error("a selector that does not match the webhook pods was reported as selecting them")
			}

			slice := &discoveryv1.EndpointSlice{
				ObjectMeta:  metav1.ObjectMeta{Name: reason},
				AddressType: discoveryv1.AddressType(reason),
				Ports: []discoveryv1.EndpointPort{{
					Name: ptr.To(reason), Port: ptr.To[int32](8444), Protocol: ptr.To(v1.Protocol(reason)),
				}},
				Endpoints: []discoveryv1.Endpoint{{
					Addresses: []string{reason},
					TargetRef: &v1.ObjectReference{Kind: "Pod", Name: reason},
					NodeName:  ptr.To(reason),
				}},
			}
			sliceSnapshot := newWebhookEndpointSliceSnapshot(slice)
			if sliceSnapshot.AddressType != other {
				t.Errorf("address type = %q, want %q", sliceSnapshot.AddressType, other)
			}
			if got, want := sliceSnapshot.Ports[0], fmt.Sprintf("8444/%s", other); got != want {
				t.Errorf("endpointslice port = %q, want %q", got, want)
			}

			// Nothing planted above may survive into any rendered form.
			for _, snapshot := range []any{
				deploymentSnapshot, podSnapshot, serviceSnapshot, sliceSnapshot,
				webhookDiagnosticReasonForError(statusErr),
			} {
				rendered := fmt.Sprintf("%+v", snapshot)
				if strings.Contains(rendered, "Nope") || strings.Contains(rendered, excludedValue) {
					t.Errorf("rendered snapshot leaked a server-controlled value: %q", rendered)
				}
				if strings.ContainsAny(rendered, "\n\r") {
					t.Errorf("rendered snapshot contains a line break, which would corrupt the log: %q", rendered)
				}
			}
		})
	}
}
