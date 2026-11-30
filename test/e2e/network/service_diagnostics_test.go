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
	"reflect"
	"regexp"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

const (
	testDiagNamespace   = "svc-1234"
	testDiagServiceName = "externalip-test"
)

func TestSummarizeServiceShape(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		svc  *v1.Service
		want string
	}{{
		name: "externalip fixture",
		svc:  externalIPFixtureService(),
		want: "type=ClusterIP ipFamilyPolicy=SingleStack ipFamilies=[IPv4] clusterIPs=1 externalIPs=1 ports=1 protocols=[TCP] namedTargetPorts=0 selectorKeys=1",
	}, {
		name: "dual stack, multiple external IPs, named target port",
		svc: &v1.Service{
			Spec: v1.ServiceSpec{
				Type:           v1.ServiceTypeClusterIP,
				ClusterIPs:     []string{"10.0.0.11", "fd00::11"},
				ExternalIPs:    []string{"203.0.113.250", "2001:db8::cb00:71fa"},
				IPFamilies:     []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
				IPFamilyPolicy: ptr.To(v1.IPFamilyPolicyRequireDualStack),
				Selector:       map[string]string{"app": "x", "tier": "y"},
				Ports: []v1.ServicePort{
					{Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromString("http")},
					{Port: 80, Protocol: v1.ProtocolUDP, TargetPort: intstr.FromString("http")},
				},
			},
		},
		want: "type=ClusterIP ipFamilyPolicy=RequireDualStack ipFamilies=[IPv4,IPv6] clusterIPs=2 externalIPs=2 ports=2 protocols=[TCP,UDP] namedTargetPorts=2 selectorKeys=2",
	}, {
		name: "empty service reports every missing enum as unset, never as a decided value",
		svc:  &v1.Service{},
		want: "type=unset ipFamilyPolicy=unset ipFamilies=[] clusterIPs=0 externalIPs=0 ports=0 protocols=[] namedTargetPorts=0 selectorKeys=0",
	}, {
		name: "port with an empty protocol is reported as unset, not as absent",
		svc: &v1.Service{
			Spec: v1.ServiceSpec{
				Type:  v1.ServiceTypeClusterIP,
				Ports: []v1.ServicePort{{Port: 80}},
			},
		},
		want: "type=ClusterIP ipFamilyPolicy=unset ipFamilies=[] clusterIPs=0 externalIPs=0 ports=1 protocols=[unset] namedTargetPorts=0 selectorKeys=0",
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := summarizeServiceShape(tc.svc); got != tc.want {
				t.Errorf("summarizeServiceShape() =\n  %q\nwant\n  %q", got, tc.want)
			}
		})
	}
}

func TestSummarizeEndpointSlices(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		epSlices  []discoveryv1.EndpointSlice
		morePages bool
		want      string
	}{{
		name:     "no slices",
		epSlices: nil,
		want:     "slices=0 morePages=false addressTypes=[] portEntries=0 endpoints=0 addresses=0 ready=0/0/0 serving=0/0/0 terminating=0/0/0 (true/false/unset)",
	}, {
		name: "mixed conditions keep unset separate from false",
		epSlices: []discoveryv1.EndpointSlice{{
			ObjectMeta:  metav1.ObjectMeta{Name: "externalip-test-abcde"},
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Port: ptr.To(int32(9376))}},
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{"10.128.0.5"},
				Conditions: discoveryv1.EndpointConditions{
					Ready: ptr.To(true), Serving: ptr.To(true), Terminating: ptr.To(false),
				},
			}, {
				Addresses: []string{"10.128.0.6"},
				Conditions: discoveryv1.EndpointConditions{
					Ready: ptr.To(false), Serving: ptr.To(true), Terminating: ptr.To(true),
				},
			}, {
				// Conditions left entirely unset by the publisher.
				Addresses: []string{"10.128.0.7", "10.128.0.8"},
			}},
		}},
		want: "slices=1 morePages=false addressTypes=[IPv4] portEntries=1 endpoints=3 addresses=4 ready=1/1/1 serving=2/0/1 terminating=1/1/1 (true/false/unset)",
	}, {
		name: "multiple slices and address families, server had more pages",
		epSlices: []discoveryv1.EndpointSlice{{
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Port: ptr.To(int32(9376))}},
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.128.0.5"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}},
		}, {
			AddressType: discoveryv1.AddressTypeIPv6,
			Ports:       []discoveryv1.EndpointPort{{Port: ptr.To(int32(9376))}},
			Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"fd00::5"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}},
		}},
		morePages: true,
		want:      "slices=2 morePages=true addressTypes=[IPv4,IPv6] portEntries=2 endpoints=2 addresses=2 ready=2/0/0 serving=0/0/2 terminating=0/0/2 (true/false/unset)",
	}, {
		name:     "slice with an empty address type is reported as unset",
		epSlices: []discoveryv1.EndpointSlice{{}},
		want:     "slices=1 morePages=false addressTypes=[unset] portEntries=0 endpoints=0 addresses=0 ready=0/0/0 serving=0/0/0 terminating=0/0/0 (true/false/unset)",
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := summarizeEndpointSlices(tc.epSlices, tc.morePages); got != tc.want {
				t.Errorf("summarizeEndpointSlices() =\n  %q\nwant\n  %q", got, tc.want)
			}
		})
	}
}

func TestAllowlisted(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		fn   func() string
		want string
	}{
		{name: "empty service type is reported as unset", fn: func() string { return allowlisted(v1.ServiceType(""), allowedServiceTypes) }, want: "unset"},
		{name: "known service type is echoed", fn: func() string { return allowlisted(v1.ServiceTypeClusterIP, allowedServiceTypes) }, want: "ClusterIP"},
		{name: "unknown but alphanumeric service type is not echoed", fn: func() string { return allowlisted(v1.ServiceType("SuperClusterIP9"), allowedServiceTypes) }, want: "other"},
		{name: "service type carrying punctuation is not echoed", fn: func() string { return allowlisted(v1.ServiceType("ClusterIP; 10.0.0.11"), allowedServiceTypes) }, want: "other"},

		{name: "known ip family policy is echoed", fn: func() string { return allowlisted(v1.IPFamilyPolicyRequireDualStack, allowedIPFamilyPolicies) }, want: "RequireDualStack"},
		{name: "unknown but alphanumeric ip family policy is not echoed", fn: func() string { return allowlisted(v1.IPFamilyPolicy("TripleStack"), allowedIPFamilyPolicies) }, want: "other"},
		{name: "a value valid for another field is still not echoed here", fn: func() string { return allowlisted(v1.IPFamilyPolicy("ClusterIP"), allowedIPFamilyPolicies) }, want: "other"},

		{name: "known ip family is echoed", fn: func() string { return allowlisted(v1.IPv6Protocol, allowedIPFamilies) }, want: "IPv6"},
		{name: "unknown but alphanumeric ip family is not echoed", fn: func() string { return allowlisted(v1.IPFamily("IPv7"), allowedIPFamilies) }, want: "other"},

		{name: "known protocol is echoed", fn: func() string { return allowlisted(v1.ProtocolSCTP, allowedProtocols) }, want: "SCTP"},
		{name: "unknown but alphanumeric protocol is not echoed", fn: func() string { return allowlisted(v1.Protocol("QUIC"), allowedProtocols) }, want: "other"},

		{name: "known address type is echoed", fn: func() string { return allowlisted(discoveryv1.AddressTypeFQDN, allowedAddressTypes) }, want: "FQDN"},
		{name: "unknown but alphanumeric address type is not echoed", fn: func() string { return allowlisted(discoveryv1.AddressType("IPv4Secondary"), allowedAddressTypes) }, want: "other"},
		{name: "empty address type is reported as unset", fn: func() string { return allowlisted(discoveryv1.AddressType(""), allowedAddressTypes) }, want: "unset"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.fn(); got != tc.want {
				t.Errorf("allowlisted() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEndpointSliceListOptions(t *testing.T) {
	t.Parallel()

	opts := endpointSliceListOptions(testDiagServiceName)
	if want := "kubernetes.io/service-name=" + testDiagServiceName; opts.LabelSelector != want {
		t.Errorf("LabelSelector = %q, want %q", opts.LabelSelector, want)
	}
	if opts.Limit != diagnosticsMaxEndpointSlices {
		t.Errorf("Limit = %d, want %d (the list must stay bounded)", opts.Limit, diagnosticsMaxEndpointSlices)
	}
	if opts.Limit <= 0 {
		t.Errorf("Limit = %d, want a positive bound", opts.Limit)
	}
}

// TestSummarizeServiceShapeDropsUnknownEnumValues pins that an unexpected but
// otherwise innocuous-looking enumerated value from the server never reaches
// the log, in either summarizer.
func TestSummarizeServiceShapeDropsUnknownEnumValues(t *testing.T) {
	t.Parallel()

	unknowns := []string{"SuperClusterIP9", "TripleStack", "IPv7", "QUIC", "IPv4Secondary"}

	svc := &v1.Service{
		Spec: v1.ServiceSpec{
			Type:           v1.ServiceType("SuperClusterIP9"),
			IPFamilies:     []v1.IPFamily{v1.IPFamily("IPv7")},
			IPFamilyPolicy: ptr.To(v1.IPFamilyPolicy("TripleStack")),
			Ports:          []v1.ServicePort{{Port: 80, Protocol: v1.Protocol("QUIC")}},
		},
	}
	epSlices := []discoveryv1.EndpointSlice{{AddressType: discoveryv1.AddressType("IPv4Secondary")}}

	summaries := map[string]string{
		"service":        summarizeServiceShape(svc),
		"endpointslices": summarizeEndpointSlices(epSlices, false),
	}
	for which, summary := range summaries {
		for _, unknown := range unknowns {
			if strings.Contains(summary, unknown) {
				t.Errorf("%s summary %q echoes unknown enum value %q", which, summary, unknown)
			}
		}
		if !strings.Contains(summary, diagnosticsOtherValue) {
			t.Errorf("%s summary %q does not report the unknown value as %q", which, summary, diagnosticsOtherValue)
		}
	}
}

func TestGatherExternalIPFixtureDiagnostics(t *testing.T) {
	t.Parallel()

	fixtureSlice := discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "externalip-test-abcde",
			Namespace: testDiagNamespace,
			Labels:    map[string]string{discoveryv1.LabelServiceName: testDiagServiceName},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Port: ptr.To(int32(9376))}},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"10.128.0.5"},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false), Serving: ptr.To(false), Terminating: ptr.To(false)},
		}},
	}
	// A slice belonging to a different Service in the same namespace: it must
	// not be counted, because the selector scopes the list to this fixture.
	otherSlice := fixtureSlice
	otherSlice.Name = "other-service-xyz"
	otherSlice.Labels = map[string]string{discoveryv1.LabelServiceName: "other-service"}

	testCases := []struct {
		name     string
		objects  []runtime.Object
		reactors func(*fake.Clientset)
		want     []string
	}{{
		name:    "fixture present with one not-ready endpoint",
		objects: []runtime.Object{externalIPFixtureService(), &fixtureSlice, &otherSlice},
		want: []string{
			"service=available type=ClusterIP ipFamilyPolicy=SingleStack ipFamilies=[IPv4] clusterIPs=1 externalIPs=1 ports=1 protocols=[TCP] namedTargetPorts=0 selectorKeys=1",
			"endpointslices=available slices=1 morePages=false addressTypes=[IPv4] portEntries=1 endpoints=1 addresses=1 ready=0/1/0 serving=0/1/0 terminating=0/1/0 (true/false/unset)",
		},
	}, {
		name:    "service missing and no slices still produces an explicit summary",
		objects: nil,
		want: []string{
			"service=unavailable reason=NotFound",
			"endpointslices=available slices=0 morePages=false addressTypes=[] portEntries=0 endpoints=0 addresses=0 ready=0/0/0 serving=0/0/0 terminating=0/0/0 (true/false/unset)",
		},
	}, {
		name:    "a list the server did not finish serving is reported as such",
		objects: []runtime.Object{externalIPFixtureService()},
		reactors: func(cs *fake.Clientset) {
			cs.PrependReactor("list", "endpointslices", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, &discoveryv1.EndpointSliceList{
					ListMeta: metav1.ListMeta{Continue: "next-page-token"},
					Items:    []discoveryv1.EndpointSlice{fixtureSlice},
				}, nil
			})
		},
		want: []string{
			"service=available type=ClusterIP ipFamilyPolicy=SingleStack ipFamilies=[IPv4] clusterIPs=1 externalIPs=1 ports=1 protocols=[TCP] namedTargetPorts=0 selectorKeys=1",
			"endpointslices=available slices=1 morePages=true addressTypes=[IPv4] portEntries=1 endpoints=1 addresses=1 ready=0/1/0 serving=0/1/0 terminating=0/1/0 (true/false/unset)",
		},
	}, {
		name:    "both reads failing is reported as unavailable, not as an empty fixture",
		objects: nil,
		reactors: func(cs *fake.Clientset) {
			cs.PrependReactor("get", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, testDiagServiceName, errors.New("denied"))
			})
			cs.PrependReactor("list", "endpointslices", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, context.DeadlineExceeded
			})
		},
		want: []string{
			"service=unavailable reason=Forbidden",
			"endpointslices=unavailable reason=DeadlineExceeded",
		},
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cs := fake.NewSimpleClientset(tc.objects...)
			if tc.reactors != nil {
				tc.reactors(cs)
			}

			got := gatherExternalIPFixtureDiagnostics(context.Background(), cs, testDiagNamespace, testDiagServiceName)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d line(s) %q, want %d", len(got), got, len(tc.want))
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("line %d =\n  %q\nwant\n  %q", i, got[i], tc.want[i])
				}
			}
			assertListScopedToFixture(t, cs)
		})
	}
}

// assertListScopedToFixture pins the EndpointSlice list to this fixture's
// Service. A broken selector would still produce a plausible-looking summary.
func assertListScopedToFixture(t *testing.T, cs *fake.Clientset) {
	t.Helper()

	lists := 0
	for _, action := range cs.Actions() {
		listAction, ok := action.(clienttesting.ListAction)
		if !ok || action.GetResource().Resource != "endpointslices" {
			continue
		}
		lists++
		if action.GetNamespace() != testDiagNamespace {
			t.Errorf("listed EndpointSlices in namespace %q, want %q", action.GetNamespace(), testDiagNamespace)
		}
		want := discoveryv1.LabelServiceName + "=" + testDiagServiceName
		if got := listAction.GetListRestrictions().Labels.String(); got != want {
			t.Errorf("listed EndpointSlices with selector %q, want %q", got, want)
		}
	}
	if lists != 1 {
		t.Errorf("made %d EndpointSlice list call(s), want exactly 1", lists)
	}
}

// TestSummaryLinesAreStructurallyBounded is a positive counterpart to the
// leak test: every token a summary emits must be a key=value pair whose value
// is a count, a boolean, a tri-state tally, an allowlisted token, or a bracket
// list of allowlisted tokens. The expected key sets are pinned too, so adding
// a field to a summary forces a deliberate update here rather than quietly
// widening what the diagnostics log.
func TestSummaryLinesAreStructurallyBounded(t *testing.T) {
	t.Parallel()

	// digits | bool | a/b/c tally | bare token | [token,token]
	tokenRE := regexp.MustCompile(`^[a-zA-Z]+=(?:\d+|true|false|\d+/\d+/\d+|[A-Za-z0-9]+|\[[A-Za-z0-9,]*\])$`)

	testCases := []struct {
		name     string
		summary  string
		wantKeys []string
	}{{
		name:     "service",
		summary:  summarizeServiceShape(externalIPFixtureService()),
		wantKeys: []string{"type", "ipFamilyPolicy", "ipFamilies", "clusterIPs", "externalIPs", "ports", "protocols", "namedTargetPorts", "selectorKeys"},
	}, {
		name:     "endpointslices",
		summary:  summarizeEndpointSlices([]discoveryv1.EndpointSlice{{AddressType: discoveryv1.AddressTypeIPv4}}, true),
		wantKeys: []string{"slices", "morePages", "addressTypes", "portEntries", "endpoints", "addresses", "ready", "serving", "terminating"},
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// The tri-state legend is fixed prose, not data.
			body := strings.TrimSuffix(tc.summary, " (true/false/unset)")

			var gotKeys []string
			for _, token := range strings.Split(body, " ") {
				if !tokenRE.MatchString(token) {
					t.Errorf("token %q in %q is not a bounded key=value pair", token, tc.summary)
					continue
				}
				gotKeys = append(gotKeys, strings.SplitN(token, "=", 2)[0])
			}
			if !reflect.DeepEqual(gotKeys, tc.wantKeys) {
				t.Errorf("summary keys = %v, want %v (a new field must be reviewed before it is logged)", gotKeys, tc.wantKeys)
			}
		})
	}
}

// TestSummarizeServiceShapeBoundsIPFamilies pins that the one list rendered in
// API order, rather than as a set, cannot grow with a server-supplied array.
func TestSummarizeServiceShapeBoundsIPFamilies(t *testing.T) {
	t.Parallel()

	families := make([]v1.IPFamily, 0, diagnosticsMaxIPFamilies+3)
	for i := 0; i < diagnosticsMaxIPFamilies+3; i++ {
		families = append(families, v1.IPv4Protocol)
	}

	got := summarizeServiceShape(&v1.Service{Spec: v1.ServiceSpec{Type: v1.ServiceTypeClusterIP, IPFamilies: families}})
	want := "ipFamilies=[IPv4,IPv4,IPv4,IPv4,more]"
	if !strings.Contains(got, want) {
		t.Errorf("summarizeServiceShape() = %q, want it to contain %q", got, want)
	}
}

// TestLogExternalIPFixtureDiagnosticsUsesItsOwnBudget pins that the gather
// still runs when the spec's context is already cancelled, which is the exact
// situation the diagnostics exist for. Without the detached budget both reads
// would fail immediately and the summary would be useless.
func TestLogExternalIPFixtureDiagnosticsUsesItsOwnBudget(t *testing.T) {
	t.Parallel()

	cs := fake.NewSimpleClientset(externalIPFixtureService())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	logExternalIPFixtureDiagnostics(ctx, cs, testDiagNamespace, testDiagServiceName)

	var gotGet, gotList bool
	for _, action := range cs.Actions() {
		switch {
		case action.Matches("get", "services"):
			gotGet = true
		case action.Matches("list", "endpointslices"):
			gotList = true
		}
	}
	if !gotGet || !gotList {
		t.Errorf("with a cancelled caller context: service get reached the server = %t, endpointslice list reached the server = %t; want both true", gotGet, gotList)
	}
}

// TestDiagnosticSummariesOmitSensitiveValues pins the allowlist: the summaries
// must never echo names, namespaces, addresses or label values back into the
// test log.
func TestDiagnosticSummariesOmitSensitiveValues(t *testing.T) {
	t.Parallel()

	secrets := []string{
		testDiagServiceName, testDiagNamespace, "externalip-test-abcde",
		"203.0.113.250", "2001:db8::cb00:71fa", "10.0.0.11", "fd00::11",
		"10.128.0.5", "fd00::5", "my-app",
	}

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: testDiagServiceName, Namespace: testDiagNamespace},
		Spec: v1.ServiceSpec{
			Type:           v1.ServiceTypeClusterIP,
			ClusterIP:      "10.0.0.11",
			ClusterIPs:     []string{"10.0.0.11", "fd00::11"},
			ExternalIPs:    []string{"203.0.113.250", "2001:db8::cb00:71fa"},
			IPFamilies:     []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			IPFamilyPolicy: ptr.To(v1.IPFamilyPolicyRequireDualStack),
			Selector:       map[string]string{"app": "my-app"},
			Ports:          []v1.ServicePort{{Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromInt32(9376)}},
		},
	}
	epSlices := []discoveryv1.EndpointSlice{{
		ObjectMeta:  metav1.ObjectMeta{Name: "externalip-test-abcde", Namespace: testDiagNamespace},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   []discoveryv1.Endpoint{{Addresses: []string{"10.128.0.5", "fd00::5"}}},
	}}

	summaries := []string{summarizeServiceShape(svc), summarizeEndpointSlices(epSlices, false)}
	for _, summary := range summaries {
		for _, secret := range secrets {
			if strings.Contains(summary, secret) {
				t.Errorf("summary %q leaks %q", summary, secret)
			}
		}
	}
}

func TestDiagnosticErrorReason(t *testing.T) {
	t.Parallel()

	notFound := apierrors.NewNotFound(schema.GroupResource{Resource: "services"}, testDiagServiceName)
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "endpointslices"}, testDiagServiceName, errors.New("nope"))
	// An API error whose Reason the server left empty: only the code is usable.
	codeOnly := &apierrors.StatusError{ErrStatus: metav1.Status{Code: 418}}
	// A server-supplied Reason that is not a known constant must not be echoed.
	unknownReason := &apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Reason: metav1.StatusReason("SomethingTheServerMadeUp")}}
	// An error embedding a request URL and an address, as client-go produces.
	opaqueWithURL := errors.New(`Get "https://api.example.invalid:6443/api/v1/namespaces/svc-1234/services/externalip-test": dial tcp 10.0.0.1:6443: i/o timeout`)

	testCases := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", err: nil, want: "none"},
		{name: "not found", err: notFound, want: "NotFound"},
		{name: "forbidden", err: forbidden, want: "Forbidden"},
		{name: "wrapped api error", err: fmt.Errorf("get: %w", notFound), want: "NotFound"},
		{name: "timeout", err: apierrors.NewTimeoutError("too slow", 1), want: "Timeout"},
		{name: "api error with no reason falls back to the code", err: codeOnly, want: "HTTP418"},
		{name: "unrecognized server reason falls back to the code", err: unknownReason, want: "HTTP500"},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: "DeadlineExceeded"},
		{name: "wrapped deadline exceeded", err: fmt.Errorf("get: %w", context.DeadlineExceeded), want: "DeadlineExceeded"},
		{name: "canceled", err: context.Canceled, want: "Canceled"},
		{name: "opaque transport error carrying a url and an address", err: opaqueWithURL, want: "Unknown"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := diagnosticErrorReason(tc.err); got != tc.want {
				t.Errorf("diagnosticErrorReason() = %q, want %q", got, tc.want)
			}
		})
	}
}

// externalIPFixtureService returns a Service matching the one the ExternalIP
// reachability test creates.
func externalIPFixtureService() *v1.Service {
	return &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: testDiagServiceName, Namespace: testDiagNamespace},
		Spec: v1.ServiceSpec{
			Type:           v1.ServiceTypeClusterIP,
			ClusterIP:      "10.0.0.11",
			ClusterIPs:     []string{"10.0.0.11"},
			ExternalIPs:    []string{"203.0.113.250"},
			IPFamilies:     []v1.IPFamily{v1.IPv4Protocol},
			IPFamilyPolicy: ptr.To(v1.IPFamilyPolicySingleStack),
			Selector:       map[string]string{"app": testDiagServiceName},
			Ports: []v1.ServicePort{{
				Name: "http", Port: 80, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromInt32(9376),
			}},
		},
	}
}
