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
	"time"
	"unicode"
	"unicode/utf8"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// crdDiagnosticReadTimeout bounds the single post-failure read. The read runs on its
	// own context so it still produces output when the caller's context is already done,
	// which is the common case: the deletion wait has just hit its deadline. Kept well
	// under the deletion wait itself so a cluster that is failing every teardown does not
	// have its run time meaningfully extended by diagnostics.
	crdDiagnosticReadTimeout = 5 * time.Second

	// maxCRDDiagnosticBytes caps the whole rendered state blob so a pathological CRD
	// cannot flood CI logs through an error message.
	maxCRDDiagnosticBytes = 4096

	// maxDiagnosticValueBytes caps each rendered value (a finalizer, a condition
	// type/status/reason) after escaping, so escape expansion cannot blow the budget.
	maxDiagnosticValueBytes = 256

	// maxDiagnosticFinalizers and maxDiagnosticConditions cap how many list entries are
	// enumerated. A stuck CRD needs only the first few to be diagnosable.
	maxDiagnosticFinalizers = 16
	maxDiagnosticConditions = 16

	truncationMarker = "...(truncated)"
)

// describeCRDAfterDeletionFailure performs one independent, bounded read of the CRD so a
// deletion failure reports why the object is still around. It never returns an error and
// never fails the caller: diagnostics must not mask the failure already being reported.
func describeCRDAfterDeletionFailure(apiExtensionsClient clientset.Interface, name string) string {
	if apiExtensionsClient == nil {
		return "unavailable (no client)"
	}

	ctx, cancel := context.WithTimeout(context.Background(), crdDiagnosticReadTimeout)
	defer cancel()

	got, err := apiExtensionsClient.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		// Report what the read observed, not what it might imply. A NotFound here means
		// the object was unreadable at this instant; it is not evidence about what
		// discovery is doing, and the read races the failure being reported.
		if apierrors.IsNotFound(err) {
			return "re-read returned NotFound"
		}
		return boundDiagnostic("unavailable (read failed with reason "+diagnosticErrorReason(err)+")", maxCRDDiagnosticBytes)
	}
	return formatCRDDeletionState(got)
}

// discoveryWaitPhase describes why the post-DELETE discovery wait ended, in terms of what
// was actually observed. A failed probe observed nothing about whether the resource is
// served, and a wait that ends without any completed probe cannot support either claim,
// so each case gets its own wording.
func discoveryWaitPhase(group, version string, elapsed time.Duration, probeErr error, observedServed bool) string {
	rounded := elapsed.Round(time.Millisecond)
	switch {
	case probeErr != nil:
		return fmt.Sprintf("DELETE succeeded but the discovery probe for %s/%s failed after %s",
			group, version, rounded)
	case observedServed:
		return fmt.Sprintf("DELETE succeeded but the last completed probe still saw %s/%s served by discovery after waiting %s",
			group, version, rounded)
	default:
		// Defensive: the current caller cannot reach this, because a completed probe that
		// did not see the resource ends the wait successfully. Keep the wording tied to
		// what was observed rather than asserting that no probe ran.
		return fmt.Sprintf("DELETE succeeded but the discovery wait for %s/%s ended after %s without a completed probe observing it served",
			group, version, rounded)
	}
}

// diagnosticErrorReason reports an API error's status reason and nothing else. The raw
// error text of a transport failure embeds the server URL, so non-API errors are reported
// only by category to keep cluster endpoints out of test logs.
func diagnosticErrorReason(err error) string {
	if err == nil {
		return "none"
	}
	var status apierrors.APIStatus
	if stderrors.As(err, &status) {
		if reason := status.Status().Reason; reason != "" {
			return sanitizeDiagnosticValue(string(reason))
		}
		// Some proxies and older apiservers return a status with no reason set; the HTTP
		// code is still safe to report and is better than discarding the detail.
		return fmt.Sprintf("HTTP %d", status.Status().Code)
	}
	return "unknown (non-API error; detail omitted so transport errors cannot leak endpoint data)"
}

// formatCRDDeletionState renders only the fields that explain a stuck CRD deletion: the
// deletion timestamp, the finalizers still holding the object, and the condition
// types/statuses/reasons. Spec, schemas, managed fields, condition messages and
// custom-resource contents are deliberately omitted so the output cannot carry workload
// or cluster data.
func formatCRDDeletionState(crd *apiextensionsv1.CustomResourceDefinition) string {
	if crd == nil {
		return "unavailable (nil object)"
	}

	var parts []string

	if ts := crd.GetDeletionTimestamp(); ts != nil {
		parts = append(parts, "deletionTimestamp="+sanitizeDiagnosticValue(ts.UTC().Format(metav1.RFC3339Micro)))
	} else {
		parts = append(parts, "deletionTimestamp=<none>")
	}

	finalizers, omittedFinalizers := capSlice(crd.GetFinalizers(), maxDiagnosticFinalizers)
	renderedFinalizers := make([]string, 0, len(finalizers))
	for _, f := range finalizers {
		renderedFinalizers = append(renderedFinalizers, sanitizeDiagnosticValue(f))
	}
	parts = append(parts, "finalizers="+formatDiagnosticList(renderedFinalizers, omittedFinalizers))

	// Cap before rendering so a CRD with many conditions does not pay to escape entries
	// that are about to be discarded.
	conditions, omittedConditions := capSlice(crd.Status.Conditions, maxDiagnosticConditions)
	renderedConditions := make([]string, 0, len(conditions))
	for _, c := range conditions {
		entry := sanitizeDiagnosticValue(string(c.Type)) + "=" + sanitizeDiagnosticValue(string(c.Status))
		if c.Reason != "" {
			entry += "(reason=" + sanitizeDiagnosticValue(c.Reason) + ")"
		}
		renderedConditions = append(renderedConditions, entry)
	}
	parts = append(parts, "conditions="+formatDiagnosticList(renderedConditions, omittedConditions))

	return boundDiagnostic(strings.Join(parts, " "), maxCRDDiagnosticBytes)
}

// capSlice returns at most limit entries plus the number of entries dropped.
func capSlice[T any](items []T, limit int) ([]T, int) {
	if limit < 0 {
		limit = 0
	}
	if len(items) <= limit {
		return items, 0
	}
	return items[:limit], len(items) - limit
}

// formatDiagnosticList joins already-rendered entries and records how many the caller
// dropped, so a truncated list is never mistaken for a complete one.
func formatDiagnosticList(rendered []string, omitted int) string {
	if len(rendered) == 0 && omitted == 0 {
		return "[]"
	}
	out := "[" + strings.Join(rendered, " ") + "]"
	if omitted > 0 {
		out += fmt.Sprintf("(+%d more)", omitted)
	}
	return out
}

// sanitizeDiagnosticValue escapes anything non-printable so a crafted finalizer or reason
// cannot inject control sequences into CI logs, and bounds the result. Escaping can
// quadruple the length, so the raw input is cut first to bound the work and the escaped
// output is cut again to bound what is actually printed.
func sanitizeDiagnosticValue(s string) string {
	truncated := false
	if len(s) > maxDiagnosticValueBytes {
		s = cutOnRuneBoundary(s, maxDiagnosticValueBytes)
		truncated = true
	}

	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\\':
			// Escape the escape character so a literal `\x1b` is distinguishable from a
			// real control byte that this function rendered as `\x1b`.
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case !unicode.IsPrint(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}

	out := b.String()
	if truncated || len(out) > maxDiagnosticValueBytes {
		return boundDiagnostic(out+truncationMarker, maxDiagnosticValueBytes)
	}
	return out
}

// boundDiagnostic caps s to maxBytes bytes, cutting on a rune boundary. The returned
// string is never longer than maxBytes, marker included.
func boundDiagnostic(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncationMarker) {
		return cutOnRuneBoundary(s, maxBytes)
	}
	return cutOnRuneBoundary(s, maxBytes-len(truncationMarker)) + truncationMarker
}

func cutOnRuneBoundary(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
