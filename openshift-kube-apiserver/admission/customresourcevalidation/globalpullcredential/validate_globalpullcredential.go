package globalpullcredential

import (
	"context"
	"fmt"
	"io"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/initializer"
	"k8s.io/client-go/dynamic"
)

const PluginName = "config.openshift.io/ValidateGlobalPullCredential"

var (
	globalPullCredentials = schema.GroupVersionResource{
		Group:    "config.openshift.io",
		Version:  "v1alpha1",
		Resource: "globalpullcredentials",
	}
	globalPullCredentialKind = schema.GroupKind{Group: "config.openshift.io", Kind: "GlobalPullCredential"}
)

// Register registers a plugin that rejects GlobalPullCredential create and
// update requests whose spec.hostname is already claimed by another
// GlobalPullCredential instance.
func Register(plugins *admission.Plugins) {
	plugins.Register(PluginName, func(config io.Reader) (admission.Interface, error) {
		return newAdmissionPlugin(), nil
	})
}

type admissionPlugin struct {
	*admission.Handler

	client dynamic.Interface
}

func newAdmissionPlugin() *admissionPlugin {
	return &admissionPlugin{Handler: admission.NewHandler(admission.Create, admission.Update)}
}

var (
	_ initializer.WantsDynamicClient = &admissionPlugin{}
	_ admission.ValidationInterface  = &admissionPlugin{}
)

func (p *admissionPlugin) SetDynamicClient(client dynamic.Interface) {
	p.client = client
}

func (p *admissionPlugin) ValidateInitialization() error {
	if p.client == nil {
		return fmt.Errorf("%s needs a dynamic client", PluginName)
	}
	return nil
}

// Validate rejects the request when another GlobalPullCredential already
// claims the same spec.hostname. The check is best-effort: a list-then-admit
// check cannot be atomic, so two concurrent requests for the same hostname
// can both be stored. The merge controller in machine-config-operator
// resolves such duplicates deterministically, the lexicographically first
// instance name wins. A hostname that only exists in the
// openshift-config/pull-secret baseline is not rejected here; the controller
// reports that case in the instance status.
func (p *admissionPlugin) Validate(ctx context.Context, attributes admission.Attributes, _ admission.ObjectInterfaces) error {
	if attributes.GetResource().GroupResource() != globalPullCredentials.GroupResource() {
		return nil
	}
	// subresource requests (e.g. status updates) never change spec.hostname
	if len(attributes.GetSubresource()) > 0 {
		return nil
	}

	hostname, ok := specHostname(attributes.GetObject())
	if !ok {
		// a missing or empty hostname is rejected by the CRD schema
		return nil
	}

	switch attributes.GetOperation() {
	case admission.Create:
		return p.validateHostnameUniqueness(ctx, attributes.GetName(), hostname)
	case admission.Update:
		if oldHostname, ok := specHostname(attributes.GetOldObject()); ok && oldHostname == hostname {
			// only updates that change spec.hostname can introduce a new claim
			return nil
		}
		return p.validateHostnameUniqueness(ctx, attributes.GetName(), hostname)
	}
	return nil
}

func (p *admissionPlugin) validateHostnameUniqueness(ctx context.Context, name, hostname string) error {
	existing, err := p.client.Resource(globalPullCredentials).List(ctx, metav1.ListOptions{})
	if err != nil {
		return apierrors.NewInternalError(fmt.Errorf("unable to list GlobalPullCredentials to validate spec.hostname uniqueness: %w", err))
	}
	for i := range existing.Items {
		item := &existing.Items[i]
		if item.GetName() == name {
			// the object being created or updated never conflicts with itself
			continue
		}
		if claimed, ok := specHostname(item); ok && claimed == hostname {
			return apierrors.NewInvalid(globalPullCredentialKind, name, field.ErrorList{
				field.Invalid(field.NewPath("spec", "hostname"), hostname, fmt.Sprintf("hostname is already claimed by GlobalPullCredential %q", item.GetName())),
			})
		}
	}
	return nil
}

func specHostname(obj runtime.Object) (string, bool) {
	unstructuredObj, ok := obj.(runtime.Unstructured)
	if !ok {
		return "", false
	}
	hostname, found, err := unstructured.NestedString(unstructuredObj.UnstructuredContent(), "spec", "hostname")
	if err != nil || !found || hostname == "" {
		return "", false
	}
	return hostname, true
}
