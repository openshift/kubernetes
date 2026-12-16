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

// Diagnostics for the immediate-binding wait in createClaim.
//
// When a csimock spec uses immediate binding, createClaim blocks in
// WaitForPVClaimBoundPhase until the claim binds or the provisioning timeout
// expires. On timeout the only thing the failure reports is that the claim did
// not reach Bound, which does not distinguish "no provisioner ever looked at
// the claim" from "the provisioner tried and failed". The namespace, the claim
// and its events are deleted immediately afterwards, so the evidence is gone
// before anyone reads the job.
//
// This file records that evidence while it still exists. The collection is
// read-only, bounded in time and in volume, and best effort: it never returns
// an error, never fails a spec, and never runs for a spec that passed.
//
// Only an explicit allowlist of fields is ever rendered, and every rendered
// value passes through sanitizeCSIPVCBindValue. Event and condition messages,
// object annotations and labels, PersistentVolume names, raw API error strings
// and whole objects are never read or logged.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/onsi/ginkgo/v2"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
)

const (
	csiPVCBindValueRedacted        = "redacted"
	csiPVCBindValueTruncatedSuffix = "+truncated"
	// csiPVCBindDiagnosticMaxValueLength bounds a single rendered value.
	csiPVCBindDiagnosticMaxValueLength = 128

	csiPVCBindDiagnosticLogPrefix = "CSI mock PVC binding failure diagnostics:"

	// Values of the "observed" field. They keep "a read that did not happen"
	// distinguishable from "a read that found nothing".
	csiPVCBindObservedFound        = "found"
	csiPVCBindObservedAbsent       = "absent"
	csiPVCBindObservedLookupFailed = "lookup-failed"
	csiPVCBindObservedTruncated    = "truncated"

	// Failure reasons that are not a metav1.StatusReason.
	csiPVCBindReasonTimeout    = "Timeout"
	csiPVCBindReasonCanceled   = "Canceled"
	csiPVCBindReasonUnknown    = "Unknown"
	csiPVCBindReasonNoClaimUID = "NoClaimUID"

	csiPVCBindFieldTrue  = "true"
	csiPVCBindFieldFalse = "false"

	// Object labels, used as the first field of every rendered line so the
	// lines of one collection can be told apart.
	csiPVCBindObjectClaim     = "pvc"
	csiPVCBindObjectCondition = "pvc-condition"
	csiPVCBindObjectEvent     = "pvc-event"
)

// csiPVCBindDiagnosticLimits bounds what one collection may read and render.
// The bounds are passed in rather than read from package constants so the
// unit tests can drive the same code paths the e2e run takes.
type csiPVCBindDiagnosticLimits struct {
	// ReadTimeout bounds a single API read.
	ReadTimeout time.Duration
	// Budget bounds the collection as a whole, so a wedged apiserver cannot
	// add more than this to an already failing spec.
	Budget time.Duration
	// MaxFetchedEvents bounds how many events are requested from the
	// apiserver. It is deliberately larger than MaxRenderedEvents: the
	// apiserver serves a limited list as a page in key order, and event keys
	// are generated from a timestamp, so the first page is the oldest
	// events. Asking for only as many as are rendered would therefore return
	// exactly the entries that matter least.
	MaxFetchedEvents int
	// MaxRenderedEvents bounds how many events are rendered.
	MaxRenderedEvents int
	// MaxConditions bounds how many claim conditions are rendered. A claim
	// realistically carries one or two.
	MaxConditions int
}

// csiPVCBindDefaultDiagnosticLimits returns the bounds used by the e2e specs.
func csiPVCBindDefaultDiagnosticLimits() csiPVCBindDiagnosticLimits {
	return csiPVCBindDiagnosticLimits{
		ReadTimeout:       5 * time.Second,
		Budget:            15 * time.Second,
		MaxFetchedEvents:  100,
		MaxRenderedEvents: 10,
		MaxConditions:     4,
	}
}

// csiPVCBindField is one rendered key=value pair.
type csiPVCBindField struct {
	key   string
	value string
}

// csiPVCBindClaimDiagnostic is the sanitized view of the affected claim.
type csiPVCBindClaimDiagnostic struct {
	Observed      string
	FailureReason string
	Phase         string
	// VolumeNameSet reports whether spec.volumeName is set. The name itself
	// identifies a cluster-scoped PersistentVolume and is never rendered;
	// whether the claim got as far as having one is the diagnostic signal.
	VolumeNameSet     string
	OmittedConditions string
}

func (d csiPVCBindClaimDiagnostic) String() string {
	return renderCSIPVCBindFields([]csiPVCBindField{
		{key: "object", value: csiPVCBindObjectClaim},
		{key: "observed", value: d.Observed},
		{key: "failureReason", value: d.FailureReason},
		{key: "phase", value: d.Phase},
		{key: "volumeNameSet", value: d.VolumeNameSet},
		{key: "omittedConditions", value: d.OmittedConditions},
	})
}

// csiPVCBindConditionDiagnostic is the sanitized view of one claim condition.
type csiPVCBindConditionDiagnostic struct {
	Type       string
	Status     string
	Reason     string
	AgeSeconds string
}

func (d csiPVCBindConditionDiagnostic) String() string {
	return renderCSIPVCBindFields([]csiPVCBindField{
		{key: "object", value: csiPVCBindObjectCondition},
		{key: "type", value: d.Type},
		{key: "status", value: d.Status},
		{key: "reason", value: d.Reason},
		{key: "ageSeconds", value: d.AgeSeconds},
	})
}

// csiPVCBindEventDiagnostic is the sanitized view of one event recorded
// against the affected claim, or of why the events could not be rendered.
type csiPVCBindEventDiagnostic struct {
	Observed        string
	FailureReason   string
	Type            string
	Reason          string
	Count           string
	FirstAgeSeconds string
	LastAgeSeconds  string
	// OmittedEvents counts events that were read but not rendered.
	OmittedEvents string
	// MoreAvailable reports that the apiserver had further events beyond the
	// page that was read, so OmittedEvents is a lower bound rather than a
	// total.
	MoreAvailable string
}

func (d csiPVCBindEventDiagnostic) String() string {
	return renderCSIPVCBindFields([]csiPVCBindField{
		{key: "object", value: csiPVCBindObjectEvent},
		{key: "observed", value: d.Observed},
		{key: "failureReason", value: d.FailureReason},
		{key: "type", value: d.Type},
		{key: "reason", value: d.Reason},
		{key: "count", value: d.Count},
		{key: "firstAgeSeconds", value: d.FirstAgeSeconds},
		{key: "lastAgeSeconds", value: d.LastAgeSeconds},
		{key: "omittedEvents", value: d.OmittedEvents},
		{key: "moreAvailable", value: d.MoreAvailable},
	})
}

// renderCSIPVCBindFields joins the non-empty fields into a single line. It
// sanitizes every value on the way out, so this is the one chokepoint each
// rendered character has to pass, whatever set the field.
func renderCSIPVCBindFields(diagnosticFields []csiPVCBindField) string {
	parts := make([]string, 0, len(diagnosticFields))
	for _, diagnosticField := range diagnosticFields {
		value := sanitizeCSIPVCBindValue(diagnosticField.value)
		if value == "" {
			continue
		}
		parts = append(parts, diagnosticField.key+"="+value)
	}
	return strings.Join(parts, " ")
}

// sanitizeCSIPVCBindValue reduces a value to something that is safe to put in
// a job log. Anything that is not a plain token is replaced wholesale rather
// than escaped, because a value that does not look like an API enum or a name
// is not a value this collector was meant to read.
func sanitizeCSIPVCBindValue(value string) string {
	if value == "" {
		return ""
	}
	if !isCSIPVCBindPlainToken(value) {
		return csiPVCBindValueRedacted
	}
	if len(value) > csiPVCBindDiagnosticMaxValueLength {
		// Safe to slice by byte: isCSIPVCBindPlainToken has already
		// established that every rune here is a single ASCII byte.
		return value[:csiPVCBindDiagnosticMaxValueLength] + csiPVCBindValueTruncatedSuffix
	}
	return value
}

// isCSIPVCBindPlainToken reports whether value consists only of the characters
// that appear in Kubernetes enums, reasons and object names. Whitespace and
// non-ASCII are rejected, which is what keeps a sentence-shaped value such as
// an event message from ever being rendered.
func isCSIPVCBindPlainToken(value string) bool {
	for _, character := range value {
		switch {
		case character >= 'a' && character <= 'z',
			character >= 'A' && character <= 'Z',
			character >= '0' && character <= '9':
		case character == '-', character == '_', character == '.',
			character == ':', character == '/', character == '+':
		default:
			return false
		}
	}
	return true
}

// deferCSIPVCBindFailureDiagnostics arranges for the claim's state to be
// recorded if it never binds, and returns the function that records it
// inline once the wait is over.
//
// Two paths are needed, because there are two ways the bind wait ends badly.
// When it returns, the returned function runs before the caller's assertion
// fails the spec. When Ginkgo interrupts the spec while the wait is still
// running, the assertion is never reached at all: the wait polls against a
// deadline it computed at entry and does not observe the canceled context,
// so it outlives the interrupt and the rest of createClaim never executes.
// That is the common case for these specs in CI, so a cleanup node covers
// it. Cleanup nodes still run for an interrupted spec, and registering one
// here puts it ahead of both the mock driver cleanup and the framework's
// namespace deletion, so the claim and its events still exist when it runs.
func deferCSIPVCBindFailureDiagnostics(cs clientset.Interface, claim *v1.PersistentVolumeClaim,
	limits csiPVCBindDiagnosticLimits) func(ctx context.Context, waitErr error) {
	reported := &atomic.Bool{}
	ginkgo.DeferCleanup(csiPVCBindCleanupReporter(cs, claim, limits, reported,
		func() bool { return ginkgo.CurrentSpecReport().Failed() }))
	return csiPVCBindInlineReporter(cs, claim, limits, reported)
}

// csiPVCBindInlineReporter reports a wait that returned an error. A spec
// whose claim binds issues no additional API request at all.
func csiPVCBindInlineReporter(cs clientset.Interface, claim *v1.PersistentVolumeClaim,
	limits csiPVCBindDiagnosticLimits, reported *atomic.Bool) func(ctx context.Context, waitErr error) {
	return func(ctx context.Context, waitErr error) {
		if waitErr == nil || claim == nil {
			return
		}
		// Claim the report before emitting it, so the cleanup node below
		// does not repeat it.
		if reported.Swap(true) {
			return
		}
		logCSIPVCBindFailureDiagnostics(ctx, cs, claim, limits)
	}
}

// csiPVCBindCleanupReporter reports a spec that failed without the wait ever
// returning. specFailed is injected so the decision can be exercised without
// a running Ginkgo spec.
func csiPVCBindCleanupReporter(cs clientset.Interface, claim *v1.PersistentVolumeClaim,
	limits csiPVCBindDiagnosticLimits, reported *atomic.Bool, specFailed func() bool) func(ctx context.Context) {
	return func(ctx context.Context) {
		if claim == nil || !specFailed() {
			return
		}
		// reported is read with an atomic because the interrupted spec
		// goroutine may still be running inside the wait while this node
		// executes.
		if reported.Swap(true) {
			return
		}
		logCSIPVCBindFailureDiagnostics(ctx, cs, claim, limits)
	}
}

// logCSIPVCBindFailureDiagnostics collects and logs the diagnostics. It
// returns nothing: the caller's failure is the result of the spec, and a
// problem in here must never replace or hide it.
func logCSIPVCBindFailureDiagnostics(ctx context.Context, cs clientset.Interface,
	claim *v1.PersistentVolumeClaim, limits csiPVCBindDiagnosticLimits) {
	for _, line := range renderCSIPVCBindDiagnosticLines(ctx, cs, claim, limits, time.Now()) {
		framework.Logf("%s", line)
	}
}

// renderCSIPVCBindDiagnosticLines produces the exact lines the e2e run logs.
// Keeping the prefixing here rather than in the logging loop is what lets the
// unit tests assert on what actually reaches a job log.
func renderCSIPVCBindDiagnosticLines(ctx context.Context, cs clientset.Interface,
	claim *v1.PersistentVolumeClaim, limits csiPVCBindDiagnosticLimits, now time.Time) []string {
	// The wait that just failed may have failed because its context was
	// canceled, in which case every read below would fail too. Detach from the
	// caller so the reads can still happen, and apply an explicit upper bound
	// so detaching cannot let them run long.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limits.Budget)
	defer cancel()

	diagnostics := collectCSIPVCBindDiagnostics(ctx, cs, claim, limits, now)
	lines := make([]string, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		lines = append(lines, csiPVCBindDiagnosticLogPrefix+" "+diagnostic.String())
	}
	return lines
}

// collectCSIPVCBindDiagnostics returns the diagnostics in a fixed order: the
// claim, then its conditions, then its events. The order is part of what makes
// the output readable, so it is asserted by the unit tests.
func collectCSIPVCBindDiagnostics(ctx context.Context, cs clientset.Interface,
	claim *v1.PersistentVolumeClaim, limits csiPVCBindDiagnosticLimits, now time.Time) []fmt.Stringer {
	claimDiagnostic, conditions := describeCSIPVCBindClaim(ctx, cs, claim, limits, now)
	events := describeCSIPVCBindEvents(ctx, cs, claim, limits, now)

	diagnostics := make([]fmt.Stringer, 0, 1+len(conditions)+len(events))
	diagnostics = append(diagnostics, claimDiagnostic)
	for _, condition := range conditions {
		diagnostics = append(diagnostics, condition)
	}
	for _, event := range events {
		diagnostics = append(diagnostics, event)
	}
	return diagnostics
}

// describeCSIPVCBindClaim re-reads the claim by name and reduces the live
// object to the allowlisted fields.
func describeCSIPVCBindClaim(ctx context.Context, cs clientset.Interface, claim *v1.PersistentVolumeClaim,
	limits csiPVCBindDiagnosticLimits, now time.Time) (csiPVCBindClaimDiagnostic, []csiPVCBindConditionDiagnostic) {
	readCtx, cancel := context.WithTimeout(ctx, limits.ReadTimeout)
	defer cancel()

	live, err := cs.CoreV1().PersistentVolumeClaims(claim.Namespace).Get(readCtx, claim.Name, metav1.GetOptions{})
	if err != nil {
		observed, reason := describeCSIPVCBindReadError(err)
		return csiPVCBindClaimDiagnostic{Observed: observed, FailureReason: reason}, nil
	}

	// The sanitize calls below are defense in depth. renderCSIPVCBindFields
	// sanitizes again and is the guarantee; these keep an unsanitized value
	// from ever being held in a diagnostic struct in the first place.
	diagnostic := csiPVCBindClaimDiagnostic{
		Observed:      csiPVCBindObservedFound,
		Phase:         sanitizeCSIPVCBindValue(string(live.Status.Phase)),
		VolumeNameSet: describeCSIPVCBindBool(live.Spec.VolumeName != ""),
	}

	conditions := live.Status.Conditions
	if len(conditions) > limits.MaxConditions {
		diagnostic.OmittedConditions = strconv.Itoa(len(conditions) - limits.MaxConditions)
		conditions = conditions[:limits.MaxConditions]
	}

	described := make([]csiPVCBindConditionDiagnostic, 0, len(conditions))
	for _, condition := range conditions {
		described = append(described, csiPVCBindConditionDiagnostic{
			Type:   sanitizeCSIPVCBindValue(string(condition.Type)),
			Status: sanitizeCSIPVCBindValue(string(condition.Status)),
			// Reason is a controller-chosen enum. Message, next to it, relays
			// driver output verbatim and is deliberately never read.
			Reason:     sanitizeCSIPVCBindValue(condition.Reason),
			AgeSeconds: describeCSIPVCBindAge(condition.LastTransitionTime.Time, now),
		})
	}
	return diagnostic, described
}

// describeCSIPVCBindEvents lists the events recorded against this one claim
// and reduces each to the allowlisted fields.
func describeCSIPVCBindEvents(ctx context.Context, cs clientset.Interface, claim *v1.PersistentVolumeClaim,
	limits csiPVCBindDiagnosticLimits, now time.Time) []csiPVCBindEventDiagnostic {
	if limits.MaxRenderedEvents <= 0 {
		return nil
	}
	if claim.UID == "" {
		// Without a UID the list below could not be scoped to this claim, and
		// a namespace-wide list is not something this collector will do.
		return []csiPVCBindEventDiagnostic{{
			Observed:      csiPVCBindObservedLookupFailed,
			FailureReason: csiPVCBindReasonNoClaimUID,
		}}
	}

	readCtx, cancel := context.WithTimeout(ctx, limits.ReadTimeout)
	defer cancel()

	// Scope the list to the one claim this spec created. The namespace alone
	// would also match a sibling claim, and the name would also match a claim
	// from an earlier run in a reused namespace; the UID matches neither, so
	// the name is deliberately left out of the selector.
	// Built inline rather than through EventExpansion.GetFieldSelector: that
	// helper is a method on the clientset, so a fake client answers it with
	// an empty selector and the scoping below could not be asserted in a
	// unit test. The literal form is also what the rest of this package uses.
	selector := fields.Set{
		"involvedObject.kind":      "PersistentVolumeClaim",
		"involvedObject.namespace": claim.Namespace,
		"involvedObject.uid":       string(claim.UID),
	}.AsSelector().String()

	fetchLimit := limits.MaxFetchedEvents
	if fetchLimit < limits.MaxRenderedEvents+1 {
		// Always read at least one more than is rendered, so truncation stays
		// detectable even if the two bounds are set inconsistently.
		fetchLimit = limits.MaxRenderedEvents + 1
	}

	list, err := cs.CoreV1().Events(claim.Namespace).List(readCtx, metav1.ListOptions{
		FieldSelector: selector,
		Limit:         int64(fetchLimit),
	})
	if err != nil {
		observed, reason := describeCSIPVCBindReadError(err)
		return []csiPVCBindEventDiagnostic{{Observed: observed, FailureReason: reason}}
	}

	items := list.Items
	sortCSIPVCBindEvents(items)

	omitted := 0
	if len(items) > limits.MaxRenderedEvents {
		omitted = len(items) - limits.MaxRenderedEvents
		items = items[:limits.MaxRenderedEvents]
	}

	described := make([]csiPVCBindEventDiagnostic, 0, len(items)+1)
	for _, event := range items {
		described = append(described, csiPVCBindEventDiagnostic{
			Observed: csiPVCBindObservedFound,
			Type:     sanitizeCSIPVCBindValue(event.Type),
			// Reason is a recorder-chosen enum. Message is the free-form half
			// of an event and is deliberately never read.
			Reason:          sanitizeCSIPVCBindValue(event.Reason),
			Count:           describeCSIPVCBindCount(csiPVCBindEventCount(event)),
			FirstAgeSeconds: describeCSIPVCBindAge(event.FirstTimestamp.Time, now),
			LastAgeSeconds:  describeCSIPVCBindAge(csiPVCBindEventLastTime(event), now),
		})
	}

	// A continue token means the apiserver had more events than the page that
	// was read, so what was dropped is more than the arithmetic above shows.
	moreAvailable := list.Continue != ""
	if omitted > 0 || moreAvailable {
		described = append(described, csiPVCBindEventDiagnostic{
			Observed:      csiPVCBindObservedTruncated,
			OmittedEvents: strconv.Itoa(omitted),
			MoreAvailable: describeCSIPVCBindOptionalTrue(moreAvailable),
		})
	}

	if len(described) == 0 {
		// No events at all is itself the most useful signal this collector can
		// report: nothing in the cluster ever reacted to the claim.
		return []csiPVCBindEventDiagnostic{{Observed: csiPVCBindObservedAbsent}}
	}
	return described
}

// sortCSIPVCBindEvents orders events most recently seen first, so truncation
// drops the stalest entries. The remaining keys break ties, so that any two
// events that render differently also sort deterministically.
func sortCSIPVCBindEvents(events []v1.Event) {
	sort.SliceStable(events, func(i, j int) bool {
		iTime, jTime := csiPVCBindEventLastTime(events[i]), csiPVCBindEventLastTime(events[j])
		if !iTime.Equal(jTime) {
			return iTime.After(jTime)
		}
		if events[i].Reason != events[j].Reason {
			return events[i].Reason < events[j].Reason
		}
		if events[i].Type != events[j].Type {
			return events[i].Type < events[j].Type
		}
		if !events[i].FirstTimestamp.Time.Equal(events[j].FirstTimestamp.Time) {
			return events[i].FirstTimestamp.Time.After(events[j].FirstTimestamp.Time)
		}
		return events[i].Count > events[j].Count
	})
}

// csiPVCBindEventLastTime returns when an event was last seen. Events written
// through the events/v1 API carry a series heartbeat or an EventTime instead
// of the legacy timestamps, so all of them are consulted, newest-bearing
// field first.
func csiPVCBindEventLastTime(event v1.Event) time.Time {
	if event.Series != nil && !event.Series.LastObservedTime.IsZero() {
		return event.Series.LastObservedTime.Time
	}
	if !event.LastTimestamp.IsZero() {
		return event.LastTimestamp.Time
	}
	if !event.EventTime.IsZero() {
		return event.EventTime.Time
	}
	return event.FirstTimestamp.Time
}

// csiPVCBindEventCount returns how many times an event occurred. A series
// event keeps its running total in Series.Count rather than in Count.
func csiPVCBindEventCount(event v1.Event) int32 {
	if event.Series != nil && event.Series.Count > event.Count {
		return event.Series.Count
	}
	return event.Count
}

// describeCSIPVCBindAge renders how long before now a timestamp was. A
// relative age is what a reader needs in order to line the claim up against
// the driver's behavior, and unlike an absolute timestamp it says nothing
// about the run that produced it.
func describeCSIPVCBindAge(timestamp, now time.Time) string {
	if timestamp.IsZero() {
		return ""
	}
	age := now.Sub(timestamp)
	if age < 0 {
		// A clock skew between the apiserver and this process must not be
		// reported as a negative age.
		age = 0
	}
	return strconv.FormatInt(int64(age/time.Second), 10)
}

// describeCSIPVCBindCount renders an event's repeat count. The events/v1 API
// leaves it at zero for a single occurrence, which is not worth a field.
func describeCSIPVCBindCount(count int32) string {
	if count <= 0 {
		return ""
	}
	return strconv.FormatInt(int64(count), 10)
}

// describeCSIPVCBindReadError maps a failed read onto an enumerated reason.
// Only the enumeration is kept: the message of an API error echoes whatever
// the server put in it.
func describeCSIPVCBindReadError(err error) (observed string, reason string) {
	switch {
	case err == nil:
		return csiPVCBindObservedFound, ""
	case apierrors.IsNotFound(err):
		return csiPVCBindObservedAbsent, ""
	case errors.Is(err, context.DeadlineExceeded):
		return csiPVCBindObservedLookupFailed, csiPVCBindReasonTimeout
	case errors.Is(err, context.Canceled):
		return csiPVCBindObservedLookupFailed, csiPVCBindReasonCanceled
	}
	if statusReason := apierrors.ReasonForError(err); statusReason != metav1.StatusReasonUnknown {
		return csiPVCBindObservedLookupFailed, string(statusReason)
	}
	return csiPVCBindObservedLookupFailed, csiPVCBindReasonUnknown
}

func describeCSIPVCBindBool(value bool) string {
	if value {
		return csiPVCBindFieldTrue
	}
	return csiPVCBindFieldFalse
}

// describeCSIPVCBindOptionalTrue renders only the affirmative case, so the
// field disappears instead of adding noise when it does not apply.
func describeCSIPVCBindOptionalTrue(value bool) string {
	if value {
		return csiPVCBindFieldTrue
	}
	return ""
}
