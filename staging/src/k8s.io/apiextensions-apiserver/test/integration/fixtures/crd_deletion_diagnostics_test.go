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

package fixtures

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	fakeclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"
)

// discoveryProbeResource is the resource name client-go's fake discovery uses for the
// action it records, so a reactor registered on it intercepts the discovery probe only
// and leaves CRD verbs alone.
const discoveryProbeResource = "resource"

// testCRD returns a minimal CRD with one served version, enough to exercise the
// discovery-wait loop in DeleteV1CustomResourceDefinition.
func testCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "foos.mygroup.example.com"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "mygroup.example.com",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: "foos", Singular: "foo", Kind: "Foo", ListKind: "FooList",
			},
			Scope:    apiextensionsv1.ClusterScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1beta1", Served: true, Storage: true}},
		},
	}
}

func newFakeClient(objects ...runtime.Object) *fakeclientset.Clientset {
	return fakeclientset.NewSimpleClientset(objects...)
}

// TestDeleteV1CustomResourceDefinitionPreservesNotFound locks in the contract relied on by
// test/e2e/apimachinery/garbage_collector.go, which calls apierrors.IsNotFound on the error
// returned by DeleteV1CustomResourceDefinition and ignores it. Wrapping must not break that.
func TestDeleteV1CustomResourceDefinitionPreservesNotFound(t *testing.T) {
	crd := testCRD()
	client := newFakeClient() // CRD absent -> DELETE returns NotFound

	err := DeleteV1CustomResourceDefinition(crd, client)
	if err == nil {
		t.Fatal("expected an error deleting a CRD that does not exist")
	}
	if !apierrors.IsNotFound(err) {
		t.Errorf("apierrors.IsNotFound must stay true through the wrap, got false for: %v", err)
	}

	var statusErr apierrors.APIStatus
	if !stderrors.As(err, &statusErr) {
		t.Errorf("errors.As must still reach the APIStatus through the wrap, got: %v", err)
	}

	msg := err.Error()
	for _, want := range []string{crd.Name, "DELETE request failed after"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q should contain %q", msg, want)
		}
	}
	// A NotFound delete has nothing left to describe, so no extra read is attempted.
	if strings.Contains(msg, "crd state") {
		t.Errorf("no diagnostic read should run for a NotFound delete, got: %s", msg)
	}
}

// TestDeleteV1CustomResourceDefinitionPreservesDeleteErrorIdentity checks a non-NotFound
// DELETE failure keeps its reason and gains the DELETE-phase label plus CRD state.
func TestDeleteV1CustomResourceDefinitionPreservesDeleteErrorIdentity(t *testing.T) {
	crd := testCRD()
	client := newFakeClient(crd)
	forbidden := apierrors.NewForbidden(
		schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"},
		crd.Name, stderrors.New("nope"))
	client.PrependReactor("delete", "customresourcedefinitions", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden
	})

	err := DeleteV1CustomResourceDefinition(crd, client)
	if err == nil {
		t.Fatal("expected the forbidden delete to surface an error")
	}
	if !apierrors.IsForbidden(err) {
		t.Errorf("apierrors.IsForbidden must stay true through the wrap, got false for: %v", err)
	}
	if !stderrors.Is(err, forbidden) {
		t.Errorf("errors.Is must reach the original error through the wrap, got: %v", err)
	}

	msg := err.Error()
	// The diagnostic read must be attributed to itself, not to the deletion wait.
	for _, want := range []string{"DELETE request failed after", "crd state from a separate read bounded at 5s:", "deletionTimestamp="} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q should contain %q", msg, want)
		}
	}
}

// TestDeleteV1CustomResourceDefinitionReportsDiscoveryProbeFailure covers the discovery
// phase aborting because a probe failed. Nothing was observed about whether the resource
// is served, so the message must not claim it was.
func TestDeleteV1CustomResourceDefinitionReportsDiscoveryProbeFailure(t *testing.T) {
	crd := testCRD()
	client := newFakeClient(crd)
	// Failing the probe aborts the poll on its first tick, so this stays fast and does
	// not depend on the 30s deadline.
	probeErr := fmt.Errorf("discovery unavailable: %w", context.DeadlineExceeded)
	client.PrependReactor("get", discoveryProbeResource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, probeErr
	})

	err := DeleteV1CustomResourceDefinition(crd, client)
	if err == nil {
		t.Fatal("expected the discovery probe failure to surface an error")
	}
	if !stderrors.Is(err, context.DeadlineExceeded) {
		t.Errorf("deadline identity must survive the wrap, got: %v", err)
	}

	msg := err.Error()
	for _, want := range []string{
		"DELETE succeeded but", // the DELETE phase is excluded
		"discovery probe for mygroup.example.com/v1beta1 failed", // which version, and why
		"crd state from a separate",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q should contain %q", msg, want)
		}
	}
	for _, unwanted := range []string{"DELETE request failed", "still saw", "served by discovery"} {
		if strings.Contains(msg, unwanted) {
			t.Errorf("a failed probe observed nothing about serving; message must not say %q: %s", unwanted, msg)
		}
	}
}

// TestDiscoveryWaitPhase pins all three wordings directly, because the real timeout
// branches cannot be reached in a unit test without waiting out the fixture's 30s
// deadline. Each wording must assert only what was actually observed.
func TestDiscoveryWaitPhase(t *testing.T) {
	for _, tc := range []struct {
		name           string
		probeErr       error
		observedServed bool
		want           string
		unwanted       []string
	}{{
		name:           "probe failed",
		probeErr:       stderrors.New("boom"),
		observedServed: true, // must lose to probeErr: a failed probe observed nothing
		want:           "discovery probe for mygroup.example.com/v1beta1 failed after 250ms",
		unwanted:       []string{"still saw", "served by discovery"},
	}, {
		name:           "completed probe saw it served",
		observedServed: true,
		want:           "last completed probe still saw mygroup.example.com/v1beta1 served by discovery after waiting 250ms",
	}, {
		name:     "no completed probe",
		want:     "discovery wait for mygroup.example.com/v1beta1 ended after 250ms without a completed probe observing it served",
		unwanted: []string{"still saw"},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			got := discoveryWaitPhase("mygroup.example.com", "v1beta1", 250*time.Millisecond, tc.probeErr, tc.observedServed)
			if !strings.Contains(got, tc.want) {
				t.Errorf("phase %q should contain %q", got, tc.want)
			}
			if !strings.HasPrefix(got, "DELETE succeeded but") {
				t.Errorf("phase %q should distinguish itself from the DELETE phase", got)
			}
			for _, unwanted := range tc.unwanted {
				if strings.Contains(got, unwanted) {
					t.Errorf("phase %q must not claim %q", got, unwanted)
				}
			}
		})
	}
}

// TestDeleteV1CustomResourceDefinitionSuccessPathUnchanged guards the no-behavior-change
// requirement: the success path must issue no diagnostic read and no extra polling.
func TestDeleteV1CustomResourceDefinitionSuccessPathUnchanged(t *testing.T) {
	crd := testCRD()
	client := newFakeClient(crd) // fake discovery serves nothing -> resource already absent

	if err := DeleteV1CustomResourceDefinition(crd, client); err != nil {
		t.Fatalf("expected success, got: %v", err)
	}

	// Counting actions pins "no added calls" deterministically, unlike a wall-clock bound.
	var deletes, probes, crdReads int
	for _, action := range client.Actions() {
		switch {
		case action.Matches("delete", "customresourcedefinitions"):
			deletes++
		case action.Matches("get", discoveryProbeResource):
			probes++
		case action.Matches("get", "customresourcedefinitions"):
			crdReads++
		}
	}
	if deletes != 1 {
		t.Errorf("expected exactly 1 DELETE, got %d", deletes)
	}
	if probes != 1 {
		t.Errorf("expected exactly 1 discovery probe (no retries), got %d", probes)
	}
	if crdReads != 0 {
		t.Errorf("the diagnostic read must not run on the success path, got %d reads", crdReads)
	}
}

func TestDescribeCRDAfterDeletionFailure(t *testing.T) {
	t.Run("nil client", func(t *testing.T) {
		if got := describeCRDAfterDeletionFailure(nil, "foos.mygroup.example.com"); !strings.Contains(got, "no client") {
			t.Errorf("unexpected output: %q", got)
		}
	})

	// A NotFound re-read is an observation about the read, not proof of what discovery
	// is doing, so the output must not editorialize.
	t.Run("missing object reports only what the read saw", func(t *testing.T) {
		got := describeCRDAfterDeletionFailure(newFakeClient(), "foos.mygroup.example.com")
		if got != "re-read returned NotFound" {
			t.Errorf("unexpected output: %q", got)
		}
		for _, unwanted := range []string{"catching up", "already gone", "discovery"} {
			if strings.Contains(got, unwanted) {
				t.Errorf("output %q must not infer %q from a NotFound read", got, unwanted)
			}
		}
	})

	t.Run("read failure reports only the reason", func(t *testing.T) {
		client := newFakeClient()
		client.PrependReactor("get", "customresourcedefinitions", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(stderrors.New("backend down"))
		})
		got := describeCRDAfterDeletionFailure(client, "foos.mygroup.example.com")
		if !strings.Contains(got, "read failed with reason") || !strings.Contains(got, string(metav1.StatusReasonInternalError)) {
			t.Errorf("output %q should name the read failure and its reason", got)
		}
		if strings.Contains(got, "backend down") {
			t.Errorf("raw error detail must not be rendered: %q", got)
		}
	})

	t.Run("transport read failure leaks no endpoint", func(t *testing.T) {
		client := newFakeClient()
		client.PrependReactor("get", "customresourcedefinitions", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, stderrors.New(`Get "https://api.secret-cluster.example.com:6443/apis": dial tcp 10.0.0.1:6443: i/o timeout`)
		})
		got := describeCRDAfterDeletionFailure(client, "foos.mygroup.example.com")
		for _, leak := range []string{"secret-cluster", "10.0.0.1", "6443", "https://", "i/o timeout"} {
			if strings.Contains(got, leak) {
				t.Errorf("output %q must not contain %q", got, leak)
			}
		}
		if !strings.Contains(got, "unknown") {
			t.Errorf("expected an unknown-category reason, got %q", got)
		}
	})

	t.Run("stuck crd reports finalizers and conditions", func(t *testing.T) {
		now := metav1.Now()
		crd := testCRD()
		crd.DeletionTimestamp = &now
		crd.Finalizers = []string{"customresourcecleanup.apiextensions.k8s.io"}
		crd.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{{
			Type:   apiextensionsv1.Terminating,
			Status: apiextensionsv1.ConditionTrue,
			Reason: "InstanceDeletionInProgress",
			// Message must never be rendered: it can embed custom-resource detail.
			Message: "SECRET-WORKLOAD-DETAIL",
		}}

		got := describeCRDAfterDeletionFailure(newFakeClient(crd), crd.Name)
		for _, want := range []string{"customresourcecleanup.apiextensions.k8s.io", "Terminating=True", "reason=InstanceDeletionInProgress"} {
			if !strings.Contains(got, want) {
				t.Errorf("output %q should contain %q", got, want)
			}
		}
		if strings.Contains(got, "SECRET-WORKLOAD-DETAIL") {
			t.Errorf("condition messages must not be rendered, got: %q", got)
		}
	})

	t.Run("every branch respects the total cap", func(t *testing.T) {
		crd := testCRD()
		for i := 0; i < 200; i++ {
			crd.Finalizers = append(crd.Finalizers, strings.Repeat("\x1b", 4096))
		}
		for name, client := range map[string]*fakeclientset.Clientset{
			"missing": newFakeClient(),
			"stuck":   newFakeClient(crd),
		} {
			if got := describeCRDAfterDeletionFailure(client, crd.Name); len(got) > maxCRDDiagnosticBytes {
				t.Errorf("%s: output is %d bytes, cap is %d", name, len(got), maxCRDDiagnosticBytes)
			}
		}
	})
}

func TestFormatCRDDeletionStateIsTotalAndBounded(t *testing.T) {
	t.Run("nil crd does not panic", func(t *testing.T) {
		if got := formatCRDDeletionState(nil); !strings.Contains(got, "nil object") {
			t.Errorf("unexpected output: %q", got)
		}
	})

	t.Run("empty crd renders sane placeholders", func(t *testing.T) {
		got := formatCRDDeletionState(&apiextensionsv1.CustomResourceDefinition{})
		for _, want := range []string{"deletionTimestamp=<none>", "finalizers=[]", "conditions=[]"} {
			if !strings.Contains(got, want) {
				t.Errorf("output %q should contain %q", got, want)
			}
		}
	})

	t.Run("control characters are escaped", func(t *testing.T) {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		crd.Finalizers = []string{"evil\n\r\t\x00\x1b[31mred"}
		got := formatCRDDeletionState(crd)
		for _, bad := range []string{"\n", "\r", "\t", "\x00", "\x1b"} {
			if strings.Contains(got, bad) {
				t.Errorf("raw control character %q must not survive sanitization: %q", bad, got)
			}
		}
		for _, want := range []string{`\n`, `\r`, `\t`, `\x00`, `\x1b`} {
			if !strings.Contains(got, want) {
				t.Errorf("output %q should contain escaped %q", got, want)
			}
		}
	})

	t.Run("long lists are capped with an omission count", func(t *testing.T) {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		for i := 0; i < maxDiagnosticFinalizers+9; i++ {
			crd.Finalizers = append(crd.Finalizers, fmt.Sprintf("finalizer-%d", i))
		}
		for i := 0; i < maxDiagnosticConditions+4; i++ {
			crd.Status.Conditions = append(crd.Status.Conditions, apiextensionsv1.CustomResourceDefinitionCondition{
				Type:   apiextensionsv1.CustomResourceDefinitionConditionType(fmt.Sprintf("Type%d", i)),
				Status: apiextensionsv1.ConditionTrue,
			})
		}

		got := formatCRDDeletionState(crd)
		if !strings.Contains(got, "(+9 more)") || !strings.Contains(got, "(+4 more)") {
			t.Errorf("omission counts missing from: %q", got)
		}
		if strings.Contains(got, "finalizer-17") {
			t.Errorf("entries past the cap must not be rendered: %q", got)
		}
	})

	t.Run("total output never exceeds the byte cap", func(t *testing.T) {
		// Escape-expanding bytes are the worst case: each becomes up to 4 bytes.
		for _, filler := range []string{"x", "\x1b", "\u0085"} {
			crd := &apiextensionsv1.CustomResourceDefinition{}
			for i := 0; i < 500; i++ {
				crd.Finalizers = append(crd.Finalizers, strings.Repeat(filler, 4096))
				crd.Status.Conditions = append(crd.Status.Conditions, apiextensionsv1.CustomResourceDefinitionCondition{
					Type:   apiextensionsv1.CustomResourceDefinitionConditionType(strings.Repeat(filler, 4096)),
					Status: apiextensionsv1.ConditionTrue,
					Reason: strings.Repeat(filler, 4096),
				})
			}
			got := formatCRDDeletionState(crd)
			if len(got) > maxCRDDiagnosticBytes {
				t.Errorf("filler %q: output is %d bytes, cap is %d", filler, len(got), maxCRDDiagnosticBytes)
			}
			if !utf8.ValidString(got) {
				t.Errorf("filler %q: output is not valid UTF-8", filler)
			}
		}
	})
}

func TestSanitizeDiagnosticValue(t *testing.T) {
	// Each of these expands when escaped, so bounding the raw input alone is not enough.
	for _, input := range []string{
		strings.Repeat("a", maxDiagnosticValueBytes*4),
		strings.Repeat("\x00", maxDiagnosticValueBytes*4),
		strings.Repeat("\x1b", maxDiagnosticValueBytes*4),
		strings.Repeat("\u0085", maxDiagnosticValueBytes*4),
		strings.Repeat("日", maxDiagnosticValueBytes*4),
	} {
		got := sanitizeDiagnosticValue(input)
		if len(got) > maxDiagnosticValueBytes {
			t.Errorf("input %q...: rendered %d bytes, cap is %d", input[:4], len(got), maxDiagnosticValueBytes)
		}
		if !strings.Contains(got, truncationMarker) {
			t.Errorf("input %q...: truncated value should be marked, got %q", input[:4], got)
		}
		if !utf8.ValidString(got) {
			t.Errorf("input %q...: output is not valid UTF-8", input[:4])
		}
	}

	if got := sanitizeDiagnosticValue(""); got != "" {
		t.Errorf("empty input should stay empty, got %q", got)
	}
	if got := sanitizeDiagnosticValue("plain-finalizer"); got != "plain-finalizer" {
		t.Errorf("printable input should pass through, got %q", got)
	}
	// A literal backslash sequence must not be confusable with an escaped control byte.
	if literal, real := sanitizeDiagnosticValue(`a\x1b`), sanitizeDiagnosticValue("a\x1b"); literal != `a\\x1b` || real != `a\x1b` {
		t.Errorf("literal got %q (want %q), control byte got %q (want %q)", literal, `a\\x1b`, real, `a\x1b`)
	}
}

func TestBoundDiagnostic(t *testing.T) {
	t.Run("never exceeds the cap", func(t *testing.T) {
		for _, max := range []int{0, 1, 5, len(truncationMarker), len(truncationMarker) + 1, 50} {
			if got := boundDiagnostic(strings.Repeat("abc", 100), max); len(got) > max {
				t.Errorf("max=%d produced %d bytes: %q", max, len(got), got)
			}
		}
	})

	t.Run("negative cap is safe", func(t *testing.T) {
		if got := boundDiagnostic("abc", -1); got != "" {
			t.Errorf("expected empty string, got %q", got)
		}
		if got := cutOnRuneBoundary("abc", -1); got != "" {
			t.Errorf("expected empty string, got %q", got)
		}
	})

	t.Run("short input is returned unchanged", func(t *testing.T) {
		if got := boundDiagnostic("abc", 100); got != "abc" {
			t.Errorf("expected %q, got %q", "abc", got)
		}
	})

	t.Run("cuts on a rune boundary", func(t *testing.T) {
		// Multi-byte runes must not be split into invalid UTF-8.
		for max := 1; max <= 40; max++ {
			got := cutOnRuneBoundary(strings.Repeat("日本語", 10), max)
			if !utf8.ValidString(got) {
				t.Errorf("max=%d produced invalid UTF-8: %q", max, got)
			}
			if len(got) > max {
				t.Errorf("max=%d produced %d bytes", max, len(got))
			}
		}
	})
}

func TestDiagnosticErrorReason(t *testing.T) {
	if got := diagnosticErrorReason(nil); got != "none" {
		t.Errorf("expected %q, got %q", "none", got)
	}
	if got := diagnosticErrorReason(apierrors.NewUnauthorized("denied")); got != string(metav1.StatusReasonUnauthorized) {
		t.Errorf("expected %q, got %q", metav1.StatusReasonUnauthorized, got)
	}
	// A status with no reason still carries a usable code.
	noReason := &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: 503}}
	if got := diagnosticErrorReason(noReason); got != "HTTP 503" {
		t.Errorf("expected %q, got %q", "HTTP 503", got)
	}
	wrapped := fmt.Errorf("context: %w", apierrors.NewUnauthorized("denied"))
	if got := diagnosticErrorReason(wrapped); got != string(metav1.StatusReasonUnauthorized) {
		t.Errorf("reason must survive wrapping, got %q", got)
	}
}
