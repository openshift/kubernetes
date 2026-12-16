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

package csimock

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	restclient "k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

// Values that must never reach the rendered output. Each is planted in a
// field the collector is expected to leave alone.
const (
	csiPVCBindLeakMarker          = "must-not-leak"
	csiPVCBindLeakEventMessage    = "failed to provision volume: must-not-leak token abc123"
	csiPVCBindLeakConditionMsg    = "resize failed: must-not-leak"
	csiPVCBindLeakAnnotationValue = "must-not-leak-annotation"
	csiPVCBindLeakLabelValue      = "must-not-leak-label"
	csiPVCBindLeakVolumeName      = "pvc-must-not-leak-0000"
	csiPVCBindLeakAPIMessage      = "persistentvolumeclaims is forbidden: must-not-leak"
	csiPVCBindLeakFieldManager    = "must-not-leak-manager"
)

const (
	csiPVCBindTestNamespace = "csimock-1234"
	csiPVCBindTestClaimName = "pvc-9zx8q"
	csiPVCBindTestUID       = types.UID("1f0b1f6e-0000-4000-8000-0000000000ab")
)

// csiPVCBindTestNow is a fixed reference point so rendered ages are
// deterministic.
var csiPVCBindTestNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func csiPVCBindTestTime(secondsAgo int) metav1.Time {
	return metav1.NewTime(csiPVCBindTestNow.Add(-time.Duration(secondsAgo) * time.Second))
}

// csiPVCBindTestLimits returns bounds small enough to exercise truncation
// quickly while keeping the same shape as the e2e defaults.
func csiPVCBindTestLimits() csiPVCBindDiagnosticLimits {
	return csiPVCBindDiagnosticLimits{
		ReadTimeout:       time.Second,
		Budget:            5 * time.Second,
		MaxFetchedEvents:  50,
		MaxRenderedEvents: 10,
		MaxConditions:     4,
	}
}

// csiPVCBindRenderAll renders a collection so that both the order of the
// lines and their exact content can be asserted.
func csiPVCBindRenderAll(diagnostics []fmt.Stringer) []string {
	rendered := make([]string, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		rendered = append(rendered, diagnostic.String())
	}
	return rendered
}

// csiPVCBindTestClaim builds a claim whose every free-form field carries a
// leak marker, so any test that uses it also exercises the allowlist.
func csiPVCBindTestClaim(phase v1.PersistentVolumeClaimPhase, conditions []v1.PersistentVolumeClaimCondition) *v1.PersistentVolumeClaim {
	return &v1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        csiPVCBindTestClaimName,
			Namespace:   csiPVCBindTestNamespace,
			UID:         csiPVCBindTestUID,
			Annotations: map[string]string{"volume.beta.kubernetes.io/storage-provisioner": csiPVCBindLeakAnnotationValue},
			Labels:      map[string]string{"app": csiPVCBindLeakLabelValue},
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: csiPVCBindLeakFieldManager, Operation: metav1.ManagedFieldsOperationUpdate},
			},
		},
		Spec: v1.PersistentVolumeClaimSpec{
			Resources: v1.VolumeResourceRequirements{
				Requests: v1.ResourceList{v1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
		Status: v1.PersistentVolumeClaimStatus{
			Phase:      phase,
			Conditions: conditions,
		},
	}
}

func csiPVCBindTestEvent(name, eventType, reason, message string, count int32, firstAgo, lastAgo int) *v1.Event {
	return &v1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: csiPVCBindTestNamespace},
		InvolvedObject: v1.ObjectReference{
			Kind:      "PersistentVolumeClaim",
			Namespace: csiPVCBindTestNamespace,
			Name:      csiPVCBindTestClaimName,
			UID:       csiPVCBindTestUID,
		},
		Type:           eventType,
		Reason:         reason,
		Message:        message,
		Count:          count,
		FirstTimestamp: csiPVCBindTestTime(firstAgo),
		LastTimestamp:  csiPVCBindTestTime(lastAgo),
	}
}

func csiPVCBindCollect(cs clientset.Interface, limits csiPVCBindDiagnosticLimits) []string {
	return csiPVCBindRenderAll(collectCSIPVCBindDiagnostics(context.Background(), cs,
		csiPVCBindTestClaim(v1.ClaimPending, nil), limits, csiPVCBindTestNow))
}

// csiPVCBindAssertNoLeak fails if any planted marker reached the output.
func csiPVCBindAssertNoLeak(t *testing.T, lines []string) {
	t.Helper()
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, csiPVCBindLeakMarker) {
		t.Errorf("rendered diagnostics leaked a forbidden value:\n%s", joined)
	}
}

func TestCollectCSIPVCBindDiagnostics(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		objects  []runtime.Object
		reactors []clienttesting.SimpleReactor
		limits   csiPVCBindDiagnosticLimits
		want     []string
	}{
		{
			name: "pending claim with conditions and events",
			objects: []runtime.Object{
				csiPVCBindTestClaim(v1.ClaimPending, []v1.PersistentVolumeClaimCondition{{
					Type:               v1.PersistentVolumeClaimResizing,
					Status:             v1.ConditionTrue,
					Reason:             "Resizing",
					Message:            csiPVCBindLeakConditionMsg,
					LastTransitionTime: csiPVCBindTestTime(30),
				}}),
				csiPVCBindTestEvent("e1", v1.EventTypeWarning, "ProvisioningFailed", csiPVCBindLeakEventMessage, 3, 120, 10),
				csiPVCBindTestEvent("e2", v1.EventTypeNormal, "ExternalProvisioning", csiPVCBindLeakEventMessage, 1, 150, 150),
			},
			want: []string{
				"object=pvc observed=found phase=Pending volumeNameSet=false",
				"object=pvc-condition type=Resizing status=True reason=Resizing ageSeconds=30",
				"object=pvc-event observed=found type=Warning reason=ProvisioningFailed count=3 firstAgeSeconds=120 lastAgeSeconds=10",
				"object=pvc-event observed=found type=Normal reason=ExternalProvisioning count=1 firstAgeSeconds=150 lastAgeSeconds=150",
			},
		},
		{
			name:    "claim absent and no events",
			objects: nil,
			want: []string{
				"object=pvc observed=absent",
				"object=pvc-event observed=absent",
			},
		},
		{
			name: "bound claim hides the volume name",
			objects: []runtime.Object{
				func() runtime.Object {
					claim := csiPVCBindTestClaim(v1.ClaimBound, nil)
					claim.Spec.VolumeName = csiPVCBindLeakVolumeName
					return claim
				}(),
			},
			want: []string{
				"object=pvc observed=found phase=Bound volumeNameSet=true",
				"object=pvc-event observed=absent",
			},
		},
		{
			name:    "claim read forbidden",
			objects: nil,
			reactors: []clienttesting.SimpleReactor{{
				Verb:     "get",
				Resource: "persistentvolumeclaims",
				Reaction: func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(
						schema.GroupResource{Resource: "persistentvolumeclaims"},
						csiPVCBindTestClaimName, fmt.Errorf("%s", csiPVCBindLeakAPIMessage))
				},
			}},
			want: []string{
				"object=pvc observed=lookup-failed failureReason=Forbidden",
				"object=pvc-event observed=absent",
			},
		},
		{
			name:    "event list forbidden",
			objects: []runtime.Object{csiPVCBindTestClaim(v1.ClaimPending, nil)},
			reactors: []clienttesting.SimpleReactor{{
				Verb:     "list",
				Resource: "events",
				Reaction: func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(
						schema.GroupResource{Resource: "events"}, "", fmt.Errorf("%s", csiPVCBindLeakAPIMessage))
				},
			}},
			want: []string{
				"object=pvc observed=found phase=Pending volumeNameSet=false",
				"object=pvc-event observed=lookup-failed failureReason=Forbidden",
			},
		},
		{
			name:    "event list fails without a status reason",
			objects: []runtime.Object{csiPVCBindTestClaim(v1.ClaimPending, nil)},
			reactors: []clienttesting.SimpleReactor{{
				Verb:     "list",
				Resource: "events",
				Reaction: func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, fmt.Errorf("%s", csiPVCBindLeakAPIMessage)
				},
			}},
			want: []string{
				"object=pvc observed=found phase=Pending volumeNameSet=false",
				"object=pvc-event observed=lookup-failed failureReason=Unknown",
			},
		},
		{
			name:    "apiserver has more events than were read",
			objects: []runtime.Object{csiPVCBindTestClaim(v1.ClaimPending, nil)},
			reactors: []clienttesting.SimpleReactor{{
				Verb:     "list",
				Resource: "events",
				Reaction: func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, &v1.EventList{
						ListMeta: metav1.ListMeta{Continue: "next-page-token"},
						Items: []v1.Event{*csiPVCBindTestEvent("e1", v1.EventTypeWarning,
							"ProvisioningFailed", csiPVCBindLeakEventMessage, 1, 10, 10)},
					}, nil
				},
			}},
			want: []string{
				"object=pvc observed=found phase=Pending volumeNameSet=false",
				"object=pvc-event observed=found type=Warning reason=ProvisioningFailed count=1 firstAgeSeconds=10 lastAgeSeconds=10",
				"object=pvc-event observed=truncated omittedEvents=0 moreAvailable=true",
			},
		},
		{
			name: "event recorded through the events/v1 api",
			objects: []runtime.Object{
				csiPVCBindTestClaim(v1.ClaimPending, nil),
				func() runtime.Object {
					event := csiPVCBindTestEvent("e1", v1.EventTypeWarning, "ProvisioningFailed", csiPVCBindLeakEventMessage, 0, 0, 0)
					// Only EventTime is set, as the events/v1 recorder does.
					event.FirstTimestamp = metav1.Time{}
					event.LastTimestamp = metav1.Time{}
					event.EventTime = metav1.NewMicroTime(csiPVCBindTestTime(45).Time)
					return event
				}(),
			},
			want: []string{
				"object=pvc observed=found phase=Pending volumeNameSet=false",
				"object=pvc-event observed=found type=Warning reason=ProvisioningFailed lastAgeSeconds=45",
			},
		},
		{
			name: "series event uses its heartbeat and running total",
			objects: []runtime.Object{
				csiPVCBindTestClaim(v1.ClaimPending, nil),
				func() runtime.Object {
					event := csiPVCBindTestEvent("e1", v1.EventTypeWarning, "ProvisioningFailed", csiPVCBindLeakEventMessage, 1, 300, 0)
					// An events/v1 series keeps its heartbeat and running
					// total in Series, not in LastTimestamp/Count.
					event.LastTimestamp = metav1.Time{}
					event.Series = &v1.EventSeries{
						Count:            9,
						LastObservedTime: metav1.NewMicroTime(csiPVCBindTestTime(20).Time),
					}
					return event
				}(),
			},
			want: []string{
				"object=pvc observed=found phase=Pending volumeNameSet=false",
				"object=pvc-event observed=found type=Warning reason=ProvisioningFailed count=9 firstAgeSeconds=300 lastAgeSeconds=20",
			},
		},
		{
			name:    "events disabled by a non-positive bound",
			objects: []runtime.Object{csiPVCBindTestClaim(v1.ClaimPending, nil)},
			limits: csiPVCBindDiagnosticLimits{
				ReadTimeout: time.Second, Budget: 5 * time.Second,
				MaxFetchedEvents: 50, MaxRenderedEvents: 0, MaxConditions: 4,
			},
			want: []string{
				"object=pvc observed=found phase=Pending volumeNameSet=false",
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			client := fake.NewClientset(testCase.objects...)
			for _, reactor := range testCase.reactors {
				client.PrependReactor(reactor.Verb, reactor.Resource, reactor.Reaction)
			}
			limits := testCase.limits
			if limits.MaxConditions == 0 {
				limits = csiPVCBindTestLimits()
			}

			got := csiPVCBindCollect(client, limits)
			if !reflect.DeepEqual(got, testCase.want) {
				t.Errorf("unexpected diagnostics\ngot:  %#v\nwant: %#v", got, testCase.want)
			}
			csiPVCBindAssertNoLeak(t, got)
		})
	}
}

// TestCollectCSIPVCBindDiagnosticsIsBounded checks that neither a flood of
// events nor a flood of conditions can produce unbounded output, that the
// newest events are the ones kept, and that what is dropped is reported
// rather than silently lost.
func TestCollectCSIPVCBindDiagnosticsIsBounded(t *testing.T) {
	t.Parallel()

	limits := csiPVCBindTestLimits()
	limits.MaxRenderedEvents = 3

	conditions := make([]v1.PersistentVolumeClaimCondition, 0, limits.MaxConditions+2)
	for i := 0; i < limits.MaxConditions+2; i++ {
		conditions = append(conditions, v1.PersistentVolumeClaimCondition{
			Type:               v1.PersistentVolumeClaimConditionType(fmt.Sprintf("Condition%d", i)),
			Status:             v1.ConditionTrue,
			Reason:             "Reason",
			Message:            csiPVCBindLeakConditionMsg,
			LastTransitionTime: csiPVCBindTestTime(i),
		})
	}

	objects := []runtime.Object{csiPVCBindTestClaim(v1.ClaimPending, conditions)}
	// Oldest first on the way in, so the test also proves the newest are kept.
	for i := 0; i < limits.MaxRenderedEvents+2; i++ {
		objects = append(objects, csiPVCBindTestEvent(
			fmt.Sprintf("e%d", i), v1.EventTypeWarning, fmt.Sprintf("Reason%d", i),
			csiPVCBindLeakEventMessage, 1, 500-i*10, 500-i*10))
	}

	got := csiPVCBindCollect(fake.NewClientset(objects...), limits)
	want := []string{
		"object=pvc observed=found phase=Pending volumeNameSet=false omittedConditions=2",
		"object=pvc-condition type=Condition0 status=True reason=Reason ageSeconds=0",
		"object=pvc-condition type=Condition1 status=True reason=Reason ageSeconds=1",
		"object=pvc-condition type=Condition2 status=True reason=Reason ageSeconds=2",
		"object=pvc-condition type=Condition3 status=True reason=Reason ageSeconds=3",
		"object=pvc-event observed=found type=Warning reason=Reason4 count=1 firstAgeSeconds=460 lastAgeSeconds=460",
		"object=pvc-event observed=found type=Warning reason=Reason3 count=1 firstAgeSeconds=470 lastAgeSeconds=470",
		"object=pvc-event observed=found type=Warning reason=Reason2 count=1 firstAgeSeconds=480 lastAgeSeconds=480",
		"object=pvc-event observed=truncated omittedEvents=2",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("unexpected diagnostics\ngot:  %#v\nwant: %#v", got, want)
	}
	csiPVCBindAssertNoLeak(t, got)
}

// TestCollectCSIPVCBindDiagnosticsScopesReadsToTheClaim checks the two
// properties that keep this collector from reaching past the claim it was
// given: it only ever reads, and it asks the apiserver for the events of one
// UID rather than filtering a namespace-wide list afterwards.
func TestCollectCSIPVCBindDiagnosticsScopesReadsToTheClaim(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset(csiPVCBindTestClaim(v1.ClaimPending, nil))
	csiPVCBindCollect(client, csiPVCBindTestLimits())

	actions := client.Actions()
	if len(actions) != 2 {
		t.Fatalf("expected exactly one claim read and one event list, got %d actions: %#v", len(actions), actions)
	}

	for _, action := range actions {
		switch action.GetVerb() {
		case "get", "list":
		default:
			t.Errorf("collector issued a non-read action %q on %q", action.GetVerb(), action.GetResource().Resource)
		}
		if action.GetSubresource() != "" {
			t.Errorf("collector read subresource %q", action.GetSubresource())
		}
		if namespace := action.GetNamespace(); namespace != csiPVCBindTestNamespace {
			t.Errorf("collector read outside the claim namespace: %q", namespace)
		}
	}

	listAction, ok := actions[1].(clienttesting.ListAction)
	if !ok {
		t.Fatalf("expected the second action to be a list, got %#v", actions[1])
	}
	if resource := listAction.GetResource().Resource; resource != "events" {
		t.Fatalf("expected an event list, got %q", resource)
	}

	// The wire form of a field selector has a non-deterministic term order,
	// but the fake re-parses it and ParseSelector sorts the terms, so this
	// comparison is stable.
	gotSelector := listAction.GetListRestrictions().Fields.String()
	wantSelector := "involvedObject.kind=PersistentVolumeClaim," +
		"involvedObject.namespace=" + csiPVCBindTestNamespace + "," +
		"involvedObject.uid=" + string(csiPVCBindTestUID)
	if gotSelector != wantSelector {
		t.Errorf("event list is not scoped to the claim\ngot:  %q\nwant: %q", gotSelector, wantSelector)
	}
}

// TestCollectCSIPVCBindDiagnosticsRefusesToListWithoutAUID pins that the
// collector will not fall back to a namespace-wide event list, which would
// pick up objects belonging to other specs.
func TestCollectCSIPVCBindDiagnosticsRefusesToListWithoutAUID(t *testing.T) {
	t.Parallel()

	claim := csiPVCBindTestClaim(v1.ClaimPending, nil)
	claim.UID = ""
	client := fake.NewClientset(csiPVCBindTestClaim(v1.ClaimPending, nil),
		csiPVCBindTestEvent("e1", v1.EventTypeWarning, "ProvisioningFailed", csiPVCBindLeakEventMessage, 1, 10, 10))

	got := csiPVCBindRenderAll(collectCSIPVCBindDiagnostics(context.Background(), client,
		claim, csiPVCBindTestLimits(), csiPVCBindTestNow))
	want := []string{
		"object=pvc observed=found phase=Pending volumeNameSet=false",
		"object=pvc-event observed=lookup-failed failureReason=NoClaimUID",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("unexpected diagnostics\ngot:  %#v\nwant: %#v", got, want)
	}

	for _, action := range client.Actions() {
		if action.GetResource().Resource == "events" {
			t.Error("collector listed events without a claim UID to scope them to")
		}
	}
}

// TestDescribeCSIPVCBindEventsBoundsTheRequest pins the bound on the request
// itself rather than on the rendered output. The fake clientset discards
// ListOptions.Limit, so this has to be asserted on the wire.
func TestDescribeCSIPVCBindEventsBoundsTheRequest(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name              string
		maxFetchedEvents  int
		maxRenderedEvents int
		wantLimit         int
	}{
		{name: "reads the configured page", maxFetchedEvents: 50, maxRenderedEvents: 10, wantLimit: 50},
		// Misconfigured bounds must still leave truncation detectable.
		{name: "always reads past the rendered bound", maxFetchedEvents: 2, maxRenderedEvents: 10, wantLimit: 11},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			limits := csiPVCBindTestLimits()
			limits.MaxFetchedEvents = testCase.maxFetchedEvents
			limits.MaxRenderedEvents = testCase.maxRenderedEvents

			queries := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				select {
				case queries <- request.URL.Query().Get("limit"):
				default:
				}
				writer.Header().Set("Content-Type", "application/json")
				fmt.Fprint(writer, `{"apiVersion":"v1","kind":"EventList","metadata":{},"items":[]}`)
			}))
			defer server.Close()

			cs, err := clientset.NewForConfig(&restclient.Config{Host: server.URL})
			if err != nil {
				t.Fatalf("failed to build a client: %v", err)
			}

			describeCSIPVCBindEvents(context.Background(), cs, csiPVCBindTestClaim(v1.ClaimPending, nil),
				limits, csiPVCBindTestNow)

			select {
			case got := <-queries:
				if want := strconv.Itoa(testCase.wantLimit); got != want {
					t.Errorf("event list requested limit %q, want %q", got, want)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("no event list request reached the server")
			}
		})
	}
}

// TestRenderCSIPVCBindDiagnosticLines pins the lines that actually reach a job
// log, including the prefix and the claim-conditions-events ordering.
func TestRenderCSIPVCBindDiagnosticLines(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset(
		csiPVCBindTestClaim(v1.ClaimPending, []v1.PersistentVolumeClaimCondition{{
			Type:               v1.PersistentVolumeClaimResizing,
			Status:             v1.ConditionTrue,
			Reason:             "Resizing",
			Message:            csiPVCBindLeakConditionMsg,
			LastTransitionTime: csiPVCBindTestTime(30),
		}}),
		csiPVCBindTestEvent("e1", v1.EventTypeWarning, "ProvisioningFailed", csiPVCBindLeakEventMessage, 3, 120, 10),
	)

	got := renderCSIPVCBindDiagnosticLines(context.Background(), client,
		csiPVCBindTestClaim(v1.ClaimPending, nil), csiPVCBindTestLimits(), csiPVCBindTestNow)
	want := []string{
		csiPVCBindDiagnosticLogPrefix + " object=pvc observed=found phase=Pending volumeNameSet=false",
		csiPVCBindDiagnosticLogPrefix + " object=pvc-condition type=Resizing status=True reason=Resizing ageSeconds=30",
		csiPVCBindDiagnosticLogPrefix + " object=pvc-event observed=found type=Warning reason=ProvisioningFailed count=3 firstAgeSeconds=120 lastAgeSeconds=10",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("unexpected log lines\ngot:  %#v\nwant: %#v", got, want)
	}
	csiPVCBindAssertNoLeak(t, got)
}

// TestCSIPVCBindInlineReporterSkipsSuccess pins the property that a passing
// spec pays nothing: no API request is issued when the bind wait returned no
// error.
func TestCSIPVCBindInlineReporterSkipsSuccess(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name        string
		waitErr     error
		claim       *v1.PersistentVolumeClaim
		wantActions int
	}{
		{name: "wait succeeded", waitErr: nil, claim: csiPVCBindTestClaim(v1.ClaimBound, nil), wantActions: 0},
		{name: "no claim", waitErr: context.DeadlineExceeded, claim: nil, wantActions: 0},
		{name: "wait failed", waitErr: context.DeadlineExceeded, claim: csiPVCBindTestClaim(v1.ClaimPending, nil), wantActions: 2},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			client := fake.NewClientset(csiPVCBindTestClaim(v1.ClaimPending, nil))
			report := csiPVCBindInlineReporter(client, testCase.claim, csiPVCBindTestLimits(), &atomic.Bool{})
			report(context.Background(), testCase.waitErr)
			if got := len(client.Actions()); got != testCase.wantActions {
				t.Errorf("expected %d API actions, got %d: %#v", testCase.wantActions, got, client.Actions())
			}
		})
	}
}

// TestCSIPVCBindCleanupReporter covers the failure mode this collector is
// actually aimed at: Ginkgo interrupts the spec while the bind wait is still
// polling, so the wait never returns and the inline reporter never runs. The
// cleanup node has to report in its place, exactly once, and only for a spec
// that failed.
func TestCSIPVCBindCleanupReporter(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name            string
		specFailed      bool
		alreadyReported bool
		claim           *v1.PersistentVolumeClaim
		wantActions     int
	}{
		{name: "spec passed", specFailed: false, claim: csiPVCBindTestClaim(v1.ClaimPending, nil), wantActions: 0},
		{name: "no claim", specFailed: true, claim: nil, wantActions: 0},
		{name: "inline reporter already ran", specFailed: true, alreadyReported: true,
			claim: csiPVCBindTestClaim(v1.ClaimPending, nil), wantActions: 0},
		{name: "spec interrupted inside the wait", specFailed: true,
			claim: csiPVCBindTestClaim(v1.ClaimPending, nil), wantActions: 2},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			client := fake.NewClientset(csiPVCBindTestClaim(v1.ClaimPending, nil))
			reported := &atomic.Bool{}
			reported.Store(testCase.alreadyReported)
			cleanup := csiPVCBindCleanupReporter(client, testCase.claim, csiPVCBindTestLimits(),
				reported, func() bool { return testCase.specFailed })
			cleanup(context.Background())
			if got := len(client.Actions()); got != testCase.wantActions {
				t.Errorf("expected %d API actions, got %d: %#v", testCase.wantActions, got, client.Actions())
			}
		})
	}
}

// TestCSIPVCBindReportersReportExactlyOnce pins that the inline and cleanup
// paths cannot both emit for the same claim, in either arrival order.
func TestCSIPVCBindReportersReportExactlyOnce(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name         string
		cleanupFirst bool
	}{
		{name: "wait returned, then cleanup ran", cleanupFirst: false},
		{name: "spec interrupted, then the wait returned late", cleanupFirst: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			claim := csiPVCBindTestClaim(v1.ClaimPending, nil)
			client := fake.NewClientset(claim)
			reported := &atomic.Bool{}
			inline := csiPVCBindInlineReporter(client, claim, csiPVCBindTestLimits(), reported)
			cleanup := csiPVCBindCleanupReporter(client, claim, csiPVCBindTestLimits(),
				reported, func() bool { return true })

			if testCase.cleanupFirst {
				cleanup(context.Background())
				inline(context.Background(), context.DeadlineExceeded)
			} else {
				inline(context.Background(), context.DeadlineExceeded)
				cleanup(context.Background())
			}

			// One claim read plus one event list, emitted by whichever path
			// got there first and by that path only.
			if got := len(client.Actions()); got != 2 {
				t.Errorf("expected the claim to be reported exactly once (2 actions), got %d: %#v",
					got, client.Actions())
			}
		})
	}
}

// TestLogCSIPVCBindFailureDiagnosticsOutlivesCanceledContext covers the case
// this collector exists for: the wait it follows failed because its context
// was canceled. The reads must still be attempted, and must still be bounded.
func TestLogCSIPVCBindFailureDiagnosticsOutlivesCanceledContext(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name        string
		readTimeout time.Duration
		budget      time.Duration
		maxElapsed  time.Duration
	}{
		// Each read gives up on its own deadline, well inside the budget.
		{name: "bounded by the read timeout", readTimeout: 150 * time.Millisecond, budget: 10 * time.Second, maxElapsed: 5 * time.Second},
		// The budget is the shorter of the two and has to win.
		{name: "bounded by the budget", readTimeout: 30 * time.Second, budget: 300 * time.Millisecond, maxElapsed: 5 * time.Second},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			served := make(chan struct{}, 2)
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
				select {
				case served <- struct{}{}:
				default:
				}
				// Never answer, so the test observes the client's own bound
				// rather than a server response.
				<-request.Context().Done()
			}))
			defer server.Close()

			cs, err := clientset.NewForConfig(&restclient.Config{Host: server.URL})
			if err != nil {
				t.Fatalf("failed to build a client: %v", err)
			}

			limits := csiPVCBindTestLimits()
			limits.ReadTimeout = testCase.readTimeout
			limits.Budget = testCase.budget

			// Exactly the state left behind by a wait whose context was
			// canceled rather than merely exceeded.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			start := time.Now()
			logCSIPVCBindFailureDiagnostics(ctx, cs, csiPVCBindTestClaim(v1.ClaimPending, nil), limits)
			elapsed := time.Since(start)

			// A blocking receive, because the handler goroutine may not have
			// been scheduled by the time the client gave up.
			select {
			case <-served:
			case <-time.After(testCase.maxElapsed):
				t.Error("no request reached the server: the canceled caller context was not detached from")
			}
			if elapsed > testCase.maxElapsed {
				t.Errorf("collection took %v, which exceeds its bound of %v", elapsed, testCase.maxElapsed)
			}
		})
	}
}

func TestSanitizeCSIPVCBindValue(t *testing.T) {
	t.Parallel()

	longToken := strings.Repeat("a", csiPVCBindDiagnosticMaxValueLength+10)
	testCases := []struct {
		name  string
		value string
		want  string
	}{
		{name: "empty", value: "", want: ""},
		{name: "enum", value: "ProvisioningFailed", want: "ProvisioningFailed"},
		{name: "qualified name", value: "kubernetes.io/csi:mock-driver_1", want: "kubernetes.io/csi:mock-driver_1"},
		{name: "sentence is redacted", value: "failed to provision volume", want: csiPVCBindValueRedacted},
		{name: "newline is redacted", value: "Provisioning\nFailed", want: csiPVCBindValueRedacted},
		{name: "tab is redacted", value: "Provisioning\tFailed", want: csiPVCBindValueRedacted},
		{name: "equals sign is redacted", value: "key=value", want: csiPVCBindValueRedacted},
		{name: "quote is redacted", value: `"quoted"`, want: csiPVCBindValueRedacted},
		{name: "non-ascii is redacted", value: "Provisioningé", want: csiPVCBindValueRedacted},
		{name: "invalid utf-8 is redacted", value: "Provisioning\xff", want: csiPVCBindValueRedacted},
		{name: "long token is truncated", value: longToken,
			want: strings.Repeat("a", csiPVCBindDiagnosticMaxValueLength) + csiPVCBindValueTruncatedSuffix},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			got := sanitizeCSIPVCBindValue(testCase.value)
			if got != testCase.want {
				t.Errorf("sanitizeCSIPVCBindValue(%q) = %q, want %q", testCase.value, got, testCase.want)
			}
			// Rendering sanitizes again, so the operation has to be stable.
			if again := sanitizeCSIPVCBindValue(got); again != got {
				t.Errorf("sanitizeCSIPVCBindValue is not idempotent: %q then %q", got, again)
			}
		})
	}
}

// TestRenderCSIPVCBindFields pins the two properties the renderer is relied on
// for: empty fields disappear instead of rendering as key=, and every value is
// sanitized at the point of rendering even if it was never sanitized before.
func TestRenderCSIPVCBindFields(t *testing.T) {
	t.Parallel()

	got := renderCSIPVCBindFields([]csiPVCBindField{
		{key: "object", value: csiPVCBindObjectEvent},
		{key: "empty", value: ""},
		{key: "raw", value: csiPVCBindLeakEventMessage},
		{key: "reason", value: "ProvisioningFailed"},
	})
	want := "object=pvc-event raw=" + csiPVCBindValueRedacted + " reason=ProvisioningFailed"
	if got != want {
		t.Errorf("renderCSIPVCBindFields() = %q, want %q", got, want)
	}
	csiPVCBindAssertNoLeak(t, []string{got})
}

func TestDescribeCSIPVCBindReadError(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		err          error
		wantObserved string
		wantReason   string
	}{
		{name: "no error", err: nil, wantObserved: csiPVCBindObservedFound},
		{
			name:         "not found",
			err:          apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumeclaims"}, csiPVCBindTestClaimName),
			wantObserved: csiPVCBindObservedAbsent,
		},
		{
			name: "forbidden keeps only the reason",
			err: apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"},
				csiPVCBindTestClaimName, fmt.Errorf("%s", csiPVCBindLeakAPIMessage)),
			wantObserved: csiPVCBindObservedLookupFailed,
			wantReason:   string(metav1.StatusReasonForbidden),
		},
		{
			name:         "deadline exceeded",
			err:          fmt.Errorf("wrapped: %w", context.DeadlineExceeded),
			wantObserved: csiPVCBindObservedLookupFailed,
			wantReason:   csiPVCBindReasonTimeout,
		},
		{
			name:         "canceled",
			err:          fmt.Errorf("wrapped: %w", context.Canceled),
			wantObserved: csiPVCBindObservedLookupFailed,
			wantReason:   csiPVCBindReasonCanceled,
		},
		{
			name:         "opaque error",
			err:          fmt.Errorf("%s", csiPVCBindLeakAPIMessage),
			wantObserved: csiPVCBindObservedLookupFailed,
			wantReason:   csiPVCBindReasonUnknown,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			observed, reason := describeCSIPVCBindReadError(testCase.err)
			if observed != testCase.wantObserved || reason != testCase.wantReason {
				t.Errorf("describeCSIPVCBindReadError() = (%q, %q), want (%q, %q)",
					observed, reason, testCase.wantObserved, testCase.wantReason)
			}
			csiPVCBindAssertNoLeak(t, []string{observed, reason})
		})
	}
}

func TestDescribeCSIPVCBindAge(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		timestamp time.Time
		want      string
	}{
		{name: "unset", timestamp: time.Time{}, want: ""},
		{name: "now", timestamp: csiPVCBindTestNow, want: "0"},
		{name: "past", timestamp: csiPVCBindTestNow.Add(-90 * time.Second), want: "90"},
		{name: "sub-second is floored", timestamp: csiPVCBindTestNow.Add(-1500 * time.Millisecond), want: "1"},
		{name: "clock skew is clamped", timestamp: csiPVCBindTestNow.Add(30 * time.Second), want: "0"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := describeCSIPVCBindAge(testCase.timestamp, csiPVCBindTestNow); got != testCase.want {
				t.Errorf("describeCSIPVCBindAge() = %q, want %q", got, testCase.want)
			}
		})
	}
}

// TestSortCSIPVCBindEvents checks that the ordering is total over every
// rendered field, so the output does not change between runs for the same
// input, and that each timestamp fallback is actually consulted.
func TestSortCSIPVCBindEvents(t *testing.T) {
	t.Parallel()

	newest := csiPVCBindTestTime(10)
	middle := csiPVCBindTestTime(50)
	oldest := csiPVCBindTestTime(100)

	events := []v1.Event{
		{Reason: "B", Type: v1.EventTypeWarning, LastTimestamp: oldest},
		{Reason: "A", Type: v1.EventTypeWarning, LastTimestamp: newest},
		{Reason: "A", Type: v1.EventTypeNormal, LastTimestamp: newest},
		// No LastTimestamp: EventTime stands in for it, placing C in the
		// middle rather than at either end.
		{Reason: "C", Type: v1.EventTypeNormal, EventTime: metav1.NewMicroTime(middle.Time)},
		// Neither LastTimestamp nor EventTime: FirstTimestamp stands in.
		{Reason: "D", Type: v1.EventTypeNormal, FirstTimestamp: newest},
	}
	sortCSIPVCBindEvents(events)

	got := make([]string, 0, len(events))
	for _, event := range events {
		got = append(got, event.Reason+"/"+event.Type)
	}
	want := []string{"A/Normal", "A/Warning", "D/Normal", "C/Normal", "B/Warning"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sortCSIPVCBindEvents() produced %#v, want %#v", got, want)
	}
}

// TestSortCSIPVCBindEventsOrdersEventsThatDifferOnlyInCount checks the deepest
// tie-break, so no two events that render differently can sort ambiguously.
func TestSortCSIPVCBindEventsOrdersEventsThatDifferOnlyInCount(t *testing.T) {
	t.Parallel()

	last := csiPVCBindTestTime(10)
	first := csiPVCBindTestTime(100)
	events := []v1.Event{
		{Reason: "A", Type: v1.EventTypeWarning, LastTimestamp: last, FirstTimestamp: first, Count: 1},
		{Reason: "A", Type: v1.EventTypeWarning, LastTimestamp: last, FirstTimestamp: first, Count: 7},
	}
	sortCSIPVCBindEvents(events)

	if events[0].Count != 7 || events[1].Count != 1 {
		t.Errorf("expected the higher count first, got %d then %d", events[0].Count, events[1].Count)
	}
}

func TestDescribeCSIPVCBindCount(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name  string
		count int32
		want  string
	}{
		{name: "unset", count: 0, want: ""},
		{name: "negative", count: -1, want: ""},
		{name: "single", count: 1, want: "1"},
		{name: "repeated", count: 42, want: "42"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			if got := describeCSIPVCBindCount(testCase.count); got != testCase.want {
				t.Errorf("describeCSIPVCBindCount(%d) = %q, want %q", testCase.count, got, testCase.want)
			}
		})
	}
}
