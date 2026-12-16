package globalpullcredential

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func newGlobalPullCredential(name, hostname string) *unstructured.Unstructured {
	gpc := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": globalPullCredentials.GroupVersion().String(),
			"kind":       globalPullCredentialKind.Kind,
			"metadata":   map[string]interface{}{"name": name},
		},
	}
	if hostname != "" {
		if err := unstructured.SetNestedField(gpc.Object, hostname, "spec", "hostname"); err != nil {
			panic(err)
		}
	}
	return gpc
}

func newFakeDynamicClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			globalPullCredentials: "GlobalPullCredentialList",
		},
		objects...)
}

func TestAdmissionPlugin_Validate(t *testing.T) {
	tests := []struct {
		name        string
		crName      string
		objects     []runtime.Object
		operation   admission.Operation
		object      runtime.Object
		oldObject   runtime.Object
		subresource string
		resource    schema.GroupVersionResource
		wantErr     string
	}{
		{
			name:      "create with an unclaimed hostname is allowed",
			crName:    "team-b-quay",
			operation: admission.Create,
			object:    newGlobalPullCredential("team-b-quay", "quay.io"),
			objects:   []runtime.Object{newGlobalPullCredential("team-a-registry", "registry.example.com")},
		},
		{
			name:      "create with no existing instances is allowed",
			crName:    "team-a-quay",
			operation: admission.Create,
			object:    newGlobalPullCredential("team-a-quay", "quay.io"),
		},
		{
			name:      "create with a hostname claimed by another instance is rejected",
			crName:    "team-b-quay",
			operation: admission.Create,
			object:    newGlobalPullCredential("team-b-quay", "quay.io"),
			objects:   []runtime.Object{newGlobalPullCredential("team-a-quay", "quay.io")},
			wantErr:   `hostname is already claimed by GlobalPullCredential "team-a-quay"`,
		},
		{
			name:      "create with a partially matching hostname is allowed",
			crName:    "team-b-quay",
			operation: admission.Create,
			object:    newGlobalPullCredential("team-b-quay", "quay.io:5000"),
			objects:   []runtime.Object{newGlobalPullCredential("team-a-quay", "quay.io")},
		},
		{
			name:      "update that rotates credentials without changing the hostname is allowed",
			crName:    "team-a-quay",
			operation: admission.Update,
			object:    newGlobalPullCredential("team-a-quay", "quay.io"),
			oldObject: newGlobalPullCredential("team-a-quay", "quay.io"),
			objects: []runtime.Object{
				newGlobalPullCredential("team-a-quay", "quay.io"),
				newGlobalPullCredential("team-b-quay", "quay.io"),
			},
		},
		{
			name:      "update that changes the hostname to an unclaimed hostname is allowed",
			crName:    "team-a-quay",
			operation: admission.Update,
			object:    newGlobalPullCredential("team-a-quay", "quay.io"),
			oldObject: newGlobalPullCredential("team-a-quay", "registry.example.com"),
			objects: []runtime.Object{
				newGlobalPullCredential("team-a-quay", "registry.example.com"),
				newGlobalPullCredential("team-b-registry", "registry.example.com:5000"),
			},
		},
		{
			name:      "update that changes the hostname to a claimed hostname is rejected",
			crName:    "team-a-quay",
			operation: admission.Update,
			object:    newGlobalPullCredential("team-a-quay", "registry.example.com"),
			oldObject: newGlobalPullCredential("team-a-quay", "quay.io"),
			objects: []runtime.Object{
				newGlobalPullCredential("team-a-quay", "quay.io"),
				newGlobalPullCredential("team-b-registry", "registry.example.com"),
			},
			wantErr: `hostname is already claimed by GlobalPullCredential "team-b-registry"`,
		},
		{
			name:        "status updates are not validated",
			crName:      "team-b-quay",
			operation:   admission.Update,
			subresource: "status",
			object:      newGlobalPullCredential("team-b-quay", "quay.io"),
			objects:     []runtime.Object{newGlobalPullCredential("team-a-quay", "quay.io")},
		},
		{
			name:      "a missing hostname is left to the CRD schema",
			crName:    "team-a-quay",
			operation: admission.Create,
			object:    newGlobalPullCredential("team-a-quay", ""),
		},
		{
			name:      "other resources are not validated",
			crName:    "cluster",
			operation: admission.Create,
			resource:  schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "featuregates"},
			object:    newGlobalPullCredential("cluster", "quay.io"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plugin := newAdmissionPlugin()
			plugin.SetDynamicClient(newFakeDynamicClient(test.objects...))

			resource := test.resource
			if resource.Empty() {
				resource = globalPullCredentials
			}
			err := plugin.Validate(context.TODO(), admission.NewAttributesRecord(
				test.object, test.oldObject, globalPullCredentials.GroupVersion().WithKind(globalPullCredentialKind.Kind), "",
				test.crName, resource, test.subresource, test.operation, nil, false, nil), nil)

			if test.wantErr == "" {
				if err != nil {
					t.Errorf("expected no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("expected error containing %q, got %v", test.wantErr, err)
			}
		})
	}
}

func TestAdmissionPlugin_ValidateListFailure(t *testing.T) {
	client := newFakeDynamicClient()
	client.PrependReactor("list", "globalpullcredentials", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("etcd is unavailable")
	})
	plugin := newAdmissionPlugin()
	plugin.SetDynamicClient(client)

	err := plugin.Validate(context.TODO(), admission.NewAttributesRecord(
		newGlobalPullCredential("team-a-quay", "quay.io"), nil, globalPullCredentials.GroupVersion().WithKind(globalPullCredentialKind.Kind), "",
		"team-a-quay", globalPullCredentials, "", admission.Create, nil, false, nil), nil)
	if !apierrors.IsInternalError(err) {
		t.Errorf("expected internal error, got %v", err)
	}
}

func TestAdmissionPlugin_Handles(t *testing.T) {
	plugin := newAdmissionPlugin()
	if !plugin.Handles(admission.Create) || !plugin.Handles(admission.Update) {
		t.Error("plugin must handle create and update")
	}
	if plugin.Handles(admission.Delete) {
		t.Error("plugin must not handle delete")
	}
}

func TestAdmissionPlugin_ValidateInitialization(t *testing.T) {
	plugin := newAdmissionPlugin()
	if err := plugin.ValidateInitialization(); err == nil {
		t.Error("expected an error when the dynamic client is missing")
	}
	plugin.SetDynamicClient(newFakeDynamicClient())
	if err := plugin.ValidateInitialization(); err != nil {
		t.Error(err)
	}
}
