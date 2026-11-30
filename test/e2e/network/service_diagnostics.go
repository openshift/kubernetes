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

package network

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	clientset "k8s.io/client-go/kubernetes"

	"k8s.io/kubernetes/test/e2e/framework"
)

const (
	// diagnosticsLogPrefix marks every line emitted by the fixture diagnostics
	// so the whole summary stays greppable in a job's test log.
	diagnosticsLogPrefix = "ExternalIP fixture diagnostics:"

	// diagnosticsGatherTimeout bounds the whole fixture-state gather performed
	// after a reachability check has already failed. It is deliberately kept
	// separate from, and much shorter than, the probe budget the e2eservice
	// helpers use, so the gather can neither consume nor extend that budget. It
	// is also kept well below Ginkgo's default interrupt grace period, so an
	// aborting suite is not held up by it.
	diagnosticsGatherTimeout = 10 * time.Second

	// diagnosticsMaxEndpointSlices bounds how many EndpointSlices a single
	// gather reads, keeping both the request and the emitted summary small. A
	// list the server did not finish serving is reported as such rather than
	// silently clipped.
	diagnosticsMaxEndpointSlices = 10

	// diagnosticsUnsetValue is reported in place of an empty enumerated API
	// value, so that "the field was not set" is never rendered as a decided one.
	diagnosticsUnsetValue = "unset"

	// diagnosticsOtherValue is reported in place of an enumerated API value
	// that is not one of the constants this package allowlists for that field.
	// Two different unrecognized values therefore render identically; the
	// summary reports that something was unrecognized, not which value it was.
	diagnosticsOtherValue = "other"

	// diagnosticsMoreValue terminates a list that hit its rendering bound, so a
	// clipped list is never mistaken for a complete one.
	diagnosticsMoreValue = "more"

	// diagnosticsMaxIPFamilies bounds the rendered IP family list. IP families
	// are rendered in order rather than as a set, because the first entry is
	// the Service's primary family; the bound keeps the line length from
	// tracking a server-supplied array length.
	diagnosticsMaxIPFamilies = 4
)

// The sets below are the per-field allowlists of API constants the summary is
// willing to echo. A value outside its field's set is reported as
// diagnosticsOtherValue, so no server-supplied string can reach the log.
var (
	allowedServiceTypes = sets.New(
		v1.ServiceTypeClusterIP,
		v1.ServiceTypeNodePort,
		v1.ServiceTypeLoadBalancer,
		v1.ServiceTypeExternalName,
	)
	allowedIPFamilyPolicies = sets.New(
		v1.IPFamilyPolicySingleStack,
		v1.IPFamilyPolicyPreferDualStack,
		v1.IPFamilyPolicyRequireDualStack,
	)
	allowedIPFamilies = sets.New(
		v1.IPv4Protocol,
		v1.IPv6Protocol,
	)
	allowedProtocols = sets.New(
		v1.ProtocolTCP,
		v1.ProtocolUDP,
		v1.ProtocolSCTP,
	)
	allowedAddressTypes = sets.New(
		discoveryv1.AddressTypeIPv4,
		discoveryv1.AddressTypeIPv6,
		discoveryv1.AddressTypeFQDN,
	)
)

// logExternalIPFixtureDiagnostics emits a bounded, allowlisted summary of the
// fixture the ExternalIP reachability test created, so that the fixture's
// shape is on the record when the check fails. The framework's own failure
// dump covers events, pods and nodes, but not the Service spec or its
// EndpointSlices.
//
// It reads only objects the test itself created, in the test's own namespace,
// with the same verbs the framework already uses (Service get, EndpointSlice
// list), so it needs no additional permissions. It performs no network probes.
//
// The set of reported fields is an allowlist: only counts, enumerated API
// values and presence flags are logged, and every echoed enumerated value is
// itself checked against a closed allowlist for its field. Object names,
// addresses, URLs, raw API error text, event bodies and command output are
// deliberately excluded. Every unavailable or partial input is reported
// explicitly instead of being rendered as a zero value.
//
// This is a snapshot of the fixture's state only; it establishes nothing about
// the cause of the failure and deliberately does not classify one. The
// reachability check collapses its sanity check, its endpoint wait and the
// probe itself into a single error string, and the exec wrapper behind the
// probe returns the same error shape whether the probe command reported a
// result or the exec transport failed, so the existing API cannot reliably
// establish cause.
//
// The snapshot is also taken after the probe budget has already elapsed, so it
// describes the fixture at the moment of failure, not the state the probe
// actually observed.
func logExternalIPFixtureDiagnostics(ctx context.Context, cs clientset.Interface, namespace, serviceName string) {
	// The caller's context may already be expired or cancelled by the failure
	// that triggered this gather, so run on an independent, bounded budget.
	gatherCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), diagnosticsGatherTimeout)
	defer cancel()

	for _, line := range gatherExternalIPFixtureDiagnostics(gatherCtx, cs, namespace, serviceName) {
		framework.Logf("%s %s", diagnosticsLogPrefix, line)
	}
}

// gatherExternalIPFixtureDiagnostics reads the fixture state and renders it as
// summary lines. It never returns an error: a read that fails is reported as an
// explicitly unavailable line, because the caller is already handling a test
// failure and must not be derailed by the diagnostic.
func gatherExternalIPFixtureDiagnostics(ctx context.Context, cs clientset.Interface, namespace, serviceName string) []string {
	lines := make([]string, 0, 2)

	svc, err := cs.CoreV1().Services(namespace).Get(ctx, serviceName, metav1.GetOptions{})
	if err != nil {
		lines = append(lines, "service=unavailable reason="+diagnosticErrorReason(err))
	} else {
		lines = append(lines, "service=available "+summarizeServiceShape(svc))
	}

	epSlices, err := cs.DiscoveryV1().EndpointSlices(namespace).List(ctx, endpointSliceListOptions(serviceName))
	if err != nil {
		lines = append(lines, "endpointslices=unavailable reason="+diagnosticErrorReason(err))
	} else {
		lines = append(lines, "endpointslices=available "+summarizeEndpointSlices(epSlices.Items, epSlices.Continue != ""))
	}

	return lines
}

// endpointSliceListOptions scopes the gather's list to the EndpointSlices of
// one Service and bounds how much of it the server is asked for.
func endpointSliceListOptions(serviceName string) metav1.ListOptions {
	return metav1.ListOptions{
		LabelSelector: discoveryv1.LabelServiceName + "=" + serviceName,
		Limit:         diagnosticsMaxEndpointSlices,
	}
}

// summarizeServiceShape renders the configuration shape of a Service as counts,
// allowlisted enumerated API values and presence flags only. No name, address
// or other cluster-identifying value is included.
func summarizeServiceShape(svc *v1.Service) string {
	ipFamilies := make([]string, 0, diagnosticsMaxIPFamilies+1)
	for _, family := range svc.Spec.IPFamilies {
		if len(ipFamilies) == diagnosticsMaxIPFamilies {
			ipFamilies = append(ipFamilies, diagnosticsMoreValue)
			break
		}
		ipFamilies = append(ipFamilies, allowlisted(family, allowedIPFamilies))
	}
	ipFamilyPolicy := diagnosticsUnsetValue
	if svc.Spec.IPFamilyPolicy != nil {
		ipFamilyPolicy = allowlisted(*svc.Spec.IPFamilyPolicy, allowedIPFamilyPolicies)
	}

	protocols := sets.New[string]()
	namedTargetPorts := 0
	for _, port := range svc.Spec.Ports {
		protocols.Insert(allowlisted(port.Protocol, allowedProtocols))
		if port.TargetPort.Type == intstr.String {
			namedTargetPorts++
		}
	}

	return fmt.Sprintf("type=%s ipFamilyPolicy=%s ipFamilies=[%s] clusterIPs=%d externalIPs=%d ports=%d protocols=[%s] namedTargetPorts=%d selectorKeys=%d",
		allowlisted(svc.Spec.Type, allowedServiceTypes),
		ipFamilyPolicy,
		strings.Join(ipFamilies, ","),
		len(svc.Spec.ClusterIPs),
		len(svc.Spec.ExternalIPs),
		len(svc.Spec.Ports),
		strings.Join(sets.List(protocols), ","),
		namedTargetPorts,
		len(svc.Spec.Selector),
	)
}

// summarizeEndpointSlices renders aggregate readiness counters for the
// EndpointSlices backing a Service. morePages reports whether the caller's
// bounded list left a continuation token. That means the server had more pages
// to serve, not necessarily that more slices matched: the apiserver paginates
// before it applies the label selector, so it is reported as pages rather than
// as a count of omitted slices.
func summarizeEndpointSlices(epSlices []discoveryv1.EndpointSlice, morePages bool) string {
	var ready, serving, terminating triStateCounts
	addressTypes := sets.New[string]()
	ports, endpoints, addresses := 0, 0, 0

	for i := range epSlices {
		epSlice := &epSlices[i]
		addressTypes.Insert(allowlisted(epSlice.AddressType, allowedAddressTypes))
		ports += len(epSlice.Ports)
		for _, endpoint := range epSlice.Endpoints {
			endpoints++
			addresses += len(endpoint.Addresses)
			ready.add(endpoint.Conditions.Ready)
			serving.add(endpoint.Conditions.Serving)
			terminating.add(endpoint.Conditions.Terminating)
		}
	}

	return fmt.Sprintf("slices=%d morePages=%t addressTypes=[%s] portEntries=%d endpoints=%d addresses=%d ready=%s serving=%s terminating=%s (true/false/unset)",
		len(epSlices),
		morePages,
		strings.Join(sets.List(addressTypes), ","),
		ports,
		endpoints,
		addresses,
		ready,
		serving,
		terminating,
	)
}

// allowlisted renders an enumerated API value against the closed set of
// constants permitted for its field. An empty value is reported explicitly, so
// that it is never rendered indistinguishably from the field being absent, and
// any other value outside the set is replaced: these fields arrive from the
// server, and the summary must not become a channel for arbitrary text.
func allowlisted[T ~string](value T, allowed sets.Set[T]) string {
	switch {
	case value == "":
		return diagnosticsUnsetValue
	case allowed.Has(value):
		return string(value)
	default:
		return diagnosticsOtherValue
	}
}

// triStateCounts tallies an optional EndpointConditions boolean. An unset
// condition is counted separately rather than being folded into either decided
// value, because the API does not say which one the publisher intended.
type triStateCounts struct {
	yes   int
	no    int
	unset int
}

func (c *triStateCounts) add(value *bool) {
	switch {
	case value == nil:
		c.unset++
	case *value:
		c.yes++
	default:
		c.no++
	}
}

func (c triStateCounts) String() string {
	return fmt.Sprintf("%d/%d/%d", c.yes, c.no, c.unset)
}

// knownStatusReasons is the allowlist of API status reasons the diagnostics
// will echo. metav1.StatusReason is free-form text on the wire, so a value that
// is not a known constant is reduced to the response code instead of being
// logged verbatim.
var knownStatusReasons = sets.New(
	metav1.StatusReasonUnauthorized,
	metav1.StatusReasonForbidden,
	metav1.StatusReasonNotFound,
	metav1.StatusReasonAlreadyExists,
	metav1.StatusReasonConflict,
	metav1.StatusReasonGone,
	metav1.StatusReasonInvalid,
	metav1.StatusReasonServerTimeout,
	metav1.StatusReasonTimeout,
	metav1.StatusReasonTooManyRequests,
	metav1.StatusReasonBadRequest,
	metav1.StatusReasonMethodNotAllowed,
	metav1.StatusReasonNotAcceptable,
	metav1.StatusReasonRequestEntityTooLarge,
	metav1.StatusReasonUnsupportedMediaType,
	metav1.StatusReasonInternalError,
	metav1.StatusReasonExpired,
	metav1.StatusReasonServiceUnavailable,
	metav1.StatusReasonStoreReadError,
)

// diagnosticErrorReason reduces an error to a bounded, non-sensitive token. The
// raw error is never logged by the diagnostics because API errors can embed
// request URLs, addresses and server-supplied message text.
func diagnosticErrorReason(err error) string {
	if err == nil {
		return "none"
	}
	if reason := apierrors.ReasonForError(err); knownStatusReasons.Has(reason) {
		return string(reason)
	}
	// An API error whose reason is empty or unrecognized still carries a
	// response code, which is bounded and carries no cluster-specific data.
	var status apierrors.APIStatus
	if errors.As(err, &status) && status.Status().Code != 0 {
		return fmt.Sprintf("HTTP%d", status.Status().Code)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "DeadlineExceeded"
	case errors.Is(err, context.Canceled):
		return "Canceled"
	}
	return "Unknown"
}
