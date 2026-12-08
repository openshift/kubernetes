package managednode

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	configv1listers "github.com/openshift/client-go/config/listers/config/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	coreapi "k8s.io/kubernetes/pkg/apis/core"
)

const (
	managedCapacityLabel       = "management.workload.openshift.io/cores"
	unsyncedErrSubstring       = "infra config cache not synchronized"
	missingWorkloadResourceMsg = "node does not contain resource information"
)

func TestAdmit(t *testing.T) {
	tests := []struct {
		name          string
		node          *coreapi.Node
		infra         *configv1.Infrastructure
		expectSuccess bool
		errContains   string
	}{
		{
			name:          "should succeed when CPU partitioning is set to AllNodes",
			node:          testCoreNodeWithManagementResource(true),
			infra:         testClusterInfra(configv1.CPUPartitioningAllNodes),
			expectSuccess: true,
		},
		{
			name:          "should succeed when CPU partitioning is set to None",
			node:          testCoreNodeWithManagementResource(true),
			infra:         testClusterInfra(configv1.CPUPartitioningNone),
			expectSuccess: true,
		},
		{
			name:          "should fail when nodes don't have capacity",
			node:          testCoreNodeWithManagementResource(false),
			infra:         testClusterInfra(configv1.CPUPartitioningAllNodes),
			expectSuccess: false,
			errContains:   missingWorkloadResourceMsg,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := newValidator(t, test.infra, func() bool { return true })

			attrs := nodeAttributes(test.node, nil, test.node.Name, admission.Create, &metav1.CreateOptions{})
			err := m.Validate(context.TODO(), attrs, nil)

			if test.expectSuccess {
				if err != nil {
					t.Fatalf("expected success, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", test.errContains)
			}
			if !apierrors.IsInvalid(err) {
				t.Fatalf("expected Invalid error, got reason %q: %v", apierrors.ReasonForError(err), err)
			}
			if !strings.Contains(err.Error(), test.errContains) {
				t.Fatalf("expected error to contain %q, got: %v", test.errContains, err)
			}
		})
	}
}

// TestWaitForReadyAdmitsWhenInformerSyncsSoon covers OCPBUGS-140676: while the
// Infrastructure informer is initially unsynced, Validate should wait and admit
// once the informer syncs within the ready timeout — including label-only
// updates and creates.
func TestWaitForReadyAdmitsWhenInformerSyncsSoon(t *testing.T) {
	type tc struct {
		name  string
		attrs func(t *testing.T) admission.Attributes
	}
	tests := []tc{
		{
			name: "label-only update",
			attrs: func(t *testing.T) admission.Attributes {
				oldNode, newNode := labelOnlyUpdatePair(t)
				return nodeAttributes(newNode, oldNode, newNode.Name, admission.Update, &metav1.UpdateOptions{})
			},
		},
		{
			name: "create",
			attrs: func(t *testing.T) admission.Attributes {
				n := testCoreNodeWithManagementResource(true)
				n.Labels = map[string]string{"example.com/team": "blue"}
				return nodeAttributes(n, nil, n.Name, admission.Create, &metav1.CreateOptions{})
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var synced atomic.Bool
			m := newValidator(t, testClusterInfra(configv1.CPUPartitioningNone), synced.Load)

			go func() {
				time.Sleep(200 * time.Millisecond)
				synced.Store(true)
			}()

			err := m.Validate(context.TODO(), test.attrs(t), nil)
			if err != nil {
				t.Fatalf("expected admission after delayed sync, got: %v", err)
			}
			if !synced.Load() {
				t.Fatalf("expected informer to have synced before admission returned")
			}
		})
	}
}

// TestWaitForReadyRejectsWhenInformerNeverSyncs ensures we do not fail open:
// if the informer never becomes ready, Validate still returns Forbidden after
// the readiness timeout (~10s).
func TestWaitForReadyRejectsWhenInformerNeverSyncs(t *testing.T) {
	m := newValidator(t, testClusterInfra(configv1.CPUPartitioningNone), func() bool { return false })
	oldNode, newNode := labelOnlyUpdatePair(t)

	start := time.Now()
	err := m.Validate(context.TODO(),
		nodeAttributes(newNode, oldNode, newNode.Name, admission.Update, &metav1.UpdateOptions{}), nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected Forbidden %q, got nil", unsyncedErrSubstring)
	}
	if !apierrors.IsForbidden(err) {
		t.Fatalf("expected IsForbidden(err)==true, got reason %q: %v", apierrors.ReasonForError(err), err)
	}
	if !strings.Contains(err.Error(), unsyncedErrSubstring) {
		t.Fatalf("expected error to contain %q, got: %v", unsyncedErrSubstring, err)
	}
	// Readiness wait times out at 10s; allow a little slack for scheduling.
	if elapsed < 9*time.Second {
		t.Fatalf("expected readiness wait ~10s before Forbidden, elapsed %v", elapsed)
	}
}

// TestWaitForReadyStopsOnContextCancel ensures the readiness wait honors request
// cancellation instead of blocking until the full readiness timeout.
func TestWaitForReadyStopsOnContextCancel(t *testing.T) {
	m := newValidator(t, testClusterInfra(configv1.CPUPartitioningNone), func() bool { return false })
	oldNode, newNode := labelOnlyUpdatePair(t)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := m.Validate(ctx,
		nodeAttributes(newNode, oldNode, newNode.Name, admission.Update, &metav1.UpdateOptions{}), nil)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected context cancellation error, got nil")
	}
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("expected cancel to stop wait quickly, elapsed %v", elapsed)
	}
}

func TestSyncedInformerAllowsLabelUpdate(t *testing.T) {
	m := newValidator(t, testClusterInfra(configv1.CPUPartitioningNone), func() bool { return true })
	oldNode, newNode := labelOnlyUpdatePair(t)

	err := m.Validate(context.TODO(),
		nodeAttributes(newNode, oldNode, newNode.Name, admission.Update, &metav1.UpdateOptions{}), nil)
	if err != nil {
		t.Fatalf("expected label-only update to be admitted with a synced informer, got: %v", err)
	}
}

func TestAllNodesWithoutCapacityStillInvalidWhenSynced(t *testing.T) {
	m := newValidator(t, testClusterInfra(configv1.CPUPartitioningAllNodes), func() bool { return true })
	n := &coreapi.Node{ObjectMeta: metav1.ObjectMeta{Name: "managed-node"}}

	err := m.Validate(context.TODO(),
		nodeAttributes(n, nil, n.Name, admission.Create, &metav1.CreateOptions{}), nil)
	if err == nil {
		t.Fatalf("expected Invalid error containing %q, got nil", missingWorkloadResourceMsg)
	}
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), missingWorkloadResourceMsg) {
		t.Fatalf("expected Invalid error containing %q, got: %v", missingWorkloadResourceMsg, err)
	}
}

func newValidator(t *testing.T, infra *configv1.Infrastructure, ready func() bool) *managedNodeValidate {
	t.Helper()
	m := &managedNodeValidate{
		Handler:               admission.NewHandler(admission.Create, admission.Update),
		client:                &fake.Clientset{},
		infraConfigLister:     fakeInfraConfigLister(infra),
		infraConfigListSynced: ready,
	}
	m.SetReadyFunc(ready)
	if err := m.ValidateInitialization(); err != nil {
		t.Fatalf("ValidateInitialization: %v", err)
	}
	return m
}

func testCoreNodeWithManagementResource(capacity bool) *coreapi.Node {
	q := resource.NewQuantity(16000, resource.DecimalSI)
	node := &coreapi.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "managed-node",
		},
	}
	if capacity {
		node.Status.Capacity = coreapi.ResourceList{
			coreapi.ResourceName(managedCapacityLabel): *q,
		}
		node.Status.Allocatable = coreapi.ResourceList{
			coreapi.ResourceName(managedCapacityLabel): *q,
		}
	}
	return node
}

func labelOnlyUpdatePair(t *testing.T) (oldNode, newNode *coreapi.Node) {
	t.Helper()
	oldNode = testCoreNodeWithManagementResource(true)
	oldNode.Labels = map[string]string{"example.com/team": "blue"}
	newNode = oldNode.DeepCopy()
	newNode.Labels = map[string]string{"example.com/team": "green"}
	return oldNode, newNode
}

func nodeAttributes(obj, oldObj runtime.Object, name string, op admission.Operation, opts runtime.Object) admission.Attributes {
	return admission.NewAttributesRecord(
		obj, oldObj, schema.GroupVersionKind{},
		"", name, coreapi.Resource("nodes").WithVersion("version"), "",
		op, opts, false, fakeUser())
}

func testClusterInfra(mode configv1.CPUPartitioningMode) *configv1.Infrastructure {
	return &configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: infraClusterName,
		},
		Status: configv1.InfrastructureStatus{
			APIServerURL:           "test",
			ControlPlaneTopology:   configv1.HighlyAvailableTopologyMode,
			InfrastructureTopology: configv1.HighlyAvailableTopologyMode,
			CPUPartitioning:        mode,
		},
	}
}

func fakeUser() user.Info {
	return &user.DefaultInfo{
		Name: "testuser",
	}
}

func fakeInfraConfigLister(infra *configv1.Infrastructure) configv1listers.InfrastructureLister {
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if infra != nil {
		_ = indexer.Add(infra)
	}
	return configv1listers.NewInfrastructureLister(indexer)
}
