package services

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	kcpv1beta2 "sigs.k8s.io/cluster-api/api/controlplane/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/cloud/scope"
	"github.com/linode/cluster-api-provider-linode/util"
)

const headlessTestNamespace = "default"

var headlessTestEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func headlessTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, infrav1alpha2.AddToScheme(scheme))
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, kcpv1beta2.AddToScheme(scheme))
	return scheme
}

// controlPlaneMachine is a LinodeMachine and the CAPI Machine that owns it.
type controlPlaneMachine struct {
	linodeMachine *infrav1alpha2.LinodeMachine
	machine       *clusterv1.Machine
}

// newControlPlaneMachine builds a control plane machine created ageIndex minutes after the
// test epoch. ready sets the CAPI Machine Ready condition, which is the readiness check
// for control plane machines that are not owned by a KubeadmControlPlane.
func newControlPlaneMachine(name string, ageIndex int, ready bool, addrs ...clusterv1.MachineAddress) controlPlaneMachine {
	created := metav1.NewTime(headlessTestEpoch.Add(time.Duration(ageIndex) * time.Minute))
	readyStatus := metav1.ConditionFalse
	if ready {
		readyStatus = metav1.ConditionTrue
	}
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         headlessTestNamespace,
			CreationTimestamp: created,
		},
		Status: clusterv1.MachineStatus{
			Conditions: []metav1.Condition{{
				Type:               clusterv1.ReadyCondition,
				Status:             readyStatus,
				Reason:             "Test",
				LastTransitionTime: created,
			}},
		},
	}
	linodeMachine := &infrav1alpha2.LinodeMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         headlessTestNamespace,
			CreationTimestamp: created,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: clusterv1.GroupVersion.String(),
				Kind:       "Machine",
				Name:       name,
			}},
		},
		Status: infrav1alpha2.LinodeMachineStatus{
			Ready:     true,
			Addresses: addrs,
		},
	}
	return controlPlaneMachine{linodeMachine: linodeMachine, machine: machine}
}

func externalIP(ip string) clusterv1.MachineAddress {
	return clusterv1.MachineAddress{Type: clusterv1.MachineExternalIP, Address: ip}
}

func internalIP(ip string) clusterv1.MachineAddress {
	return clusterv1.MachineAddress{Type: clusterv1.MachineInternalIP, Address: ip}
}

type headlessTestEnv struct {
	t      *testing.T
	client client.Client
	scope  *scope.ClusterScope
}

func newHeadlessTestEnv(t *testing.T, objs ...client.Object) *headlessTestEnv {
	t.Helper()
	fakeClient := fake.NewClientBuilder().WithScheme(headlessTestScheme(t)).WithObjects(objs...).Build()
	return &headlessTestEnv{
		t:      t,
		client: fakeClient,
		scope: &scope.ClusterScope{
			Client: fakeClient,
			LinodeCluster: &infrav1alpha2.LinodeCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: headlessTestNamespace,
					UID:       "test-uid",
				},
				Spec: infrav1alpha2.LinodeClusterSpec{
					Network: infrav1alpha2.NetworkSpec{
						LoadBalancerType: "dns",
						DNSRootDomain:    "example.com",
					},
				},
			},
		},
	}
}

// add stores the machines in the fake API server and in the cluster scope, the way the
// LinodeCluster reconciler lists them.
func (e *headlessTestEnv) add(machines ...controlPlaneMachine) {
	e.t.Helper()
	ctx := context.Background()
	for _, m := range machines {
		require.NoError(e.t, e.client.Create(ctx, m.machine))
		require.NoError(e.t, e.client.Create(ctx, m.linodeMachine))
	}
	e.relist()
}

func (e *headlessTestEnv) relist() {
	e.t.Helper()
	list := infrav1alpha2.LinodeMachineList{}
	require.NoError(e.t, e.client.List(context.Background(), &list, client.InNamespace(headlessTestNamespace)))
	e.scope.LinodeMachines = list
}

func (e *headlessTestEnv) setMachineReady(name string, ready bool) {
	e.t.Helper()
	ctx := context.Background()
	machine := &clusterv1.Machine{}
	require.NoError(e.t, e.client.Get(ctx, types.NamespacedName{Name: name, Namespace: headlessTestNamespace}, machine))
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	machine.Status.Conditions[0].Status = status
	require.NoError(e.t, e.client.Update(ctx, machine))
}

// startDeletingMachine marks the CAPI Machine as being deleted. CAPI drains the node while
// the Machine has a deletion timestamp, so this is also the draining state.
func (e *headlessTestEnv) startDeletingMachine(name string) {
	e.t.Helper()
	ctx := context.Background()
	machine := &clusterv1.Machine{}
	require.NoError(e.t, e.client.Get(ctx, types.NamespacedName{Name: name, Namespace: headlessTestNamespace}, machine))
	machine.Finalizers = append(machine.Finalizers, "test.example.com/hold")
	require.NoError(e.t, e.client.Update(ctx, machine))
	require.NoError(e.t, e.client.Delete(ctx, machine))
}

func (e *headlessTestEnv) deleteLinodeMachine(name string) {
	e.t.Helper()
	ctx := context.Background()
	require.NoError(e.t, e.client.Delete(ctx, &infrav1alpha2.LinodeMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: headlessTestNamespace}}))
	e.relist()
}

// sliceAddresses returns the addresses in the EndpointSlice, or nil when it does not exist.
// serviceKey is the key of the inventory Service for the cluster's current hostname.
func (e *headlessTestEnv) serviceKey() types.NamespacedName {
	return types.NamespacedName{Name: HeadlessServiceName(e.scope.LinodeCluster), Namespace: headlessTestNamespace}
}

// sliceKey is the key of the inventory EndpointSlice for an address family, "ipv4" or "ipv6".
func (e *headlessTestEnv) sliceKey(family string) types.NamespacedName {
	key := e.serviceKey()
	key.Name += "-" + family
	return key
}

// sliceAddresses returns the addresses in the EndpointSlice of an address family, or nil
// when there is no such slice.
func (e *headlessTestEnv) sliceAddresses(family string) []string {
	e.t.Helper()
	slice := &discoveryv1.EndpointSlice{}
	err := e.client.Get(context.Background(), e.sliceKey(family), slice)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(e.t, err)
	return flattenSliceAddresses(slice)
}

func TestEnsureDNSHeadlessService_CreatesServiceAndSlices(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)
	env.add(
		newControlPlaneMachine("m1", 0, true, externalIP("192.0.2.10"), externalIP("2001:db8::1")),
		newControlPlaneMachine("m2", 1, true, externalIP("192.0.2.11")),
	)

	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))

	// Headless Service exists and is configured correctly.
	svc := &corev1.Service{}
	require.NoError(t, env.client.Get(ctx, env.serviceKey(), svc))
	assert.Regexp(t, `^capl-test-cluster-[0-9a-f]{8}$`, svc.Name)
	assert.Equal(t, corev1.ClusterIPNone, svc.Spec.ClusterIP)
	assert.Nil(t, svc.Spec.Selector)
	require.Len(t, svc.Spec.Ports, 1)
	assert.Equal(t, int32(DefaultApiserverLBPort), svc.Spec.Ports[0].Port)
	assert.Equal(t, EndpointInventoryLabelValue, svc.Labels[EndpointInventoryLabel])
	require.Len(t, svc.OwnerReferences, 1)
	assert.Equal(t, "test-cluster", svc.OwnerReferences[0].Name)

	// IPv4 EndpointSlice has both IPv4 addresses.
	v4 := &discoveryv1.EndpointSlice{}
	require.NoError(t, env.client.Get(ctx, env.sliceKey("ipv4"), v4))
	assert.Equal(t, discoveryv1.AddressTypeIPv4, v4.AddressType)
	assert.Equal(t, svc.Name, v4.Labels[discoveryv1.LabelServiceName])
	assert.Equal(t, endpointSliceManagedByValue, v4.Labels[discoveryv1.LabelManagedBy])
	assert.Equal(t, []string{"192.0.2.10", "192.0.2.11"}, flattenSliceAddresses(v4))
	require.Len(t, v4.OwnerReferences, 1)
	assert.Equal(t, svc.Name, v4.OwnerReferences[0].Name)

	// IPv6 EndpointSlice has the single IPv6 address.
	assert.Equal(t, []string{"2001:db8::1"}, env.sliceAddresses("ipv6"))
}

func TestEnsureDNSHeadlessService_UsesSubDomainOverride(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)
	env.add(newControlPlaneMachine("m1", 0, true, externalIP("192.0.2.10")))
	env.scope.LinodeCluster.Spec.Network.DNSSubDomainOverride = "custom-host"

	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))

	svc := &corev1.Service{}
	require.NoError(t, env.client.Get(ctx, env.serviceKey(), svc))

	v4 := &discoveryv1.EndpointSlice{}
	require.NoError(t, env.client.Get(ctx, env.sliceKey("ipv4"), v4))
	assert.Regexp(t, `^capl-custom-host-[0-9a-f]{8}$`, svc.Name)
	assert.Equal(t, svc.Name, v4.Labels[discoveryv1.LabelServiceName])
}

// The first control plane machine must be published before any API-based readiness check
// passes: those checks, and clients such as Flux, reach the apiserver through this
// hostname, so waiting for them would be a cycle.
func TestEnsureDNSHeadlessService_PublishesFirstMachineBeforeItIsReady(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)
	first := newControlPlaneMachine("m1", 0, false, externalIP("192.0.2.10"))
	first.linodeMachine.Status.Ready = false
	env.add(first)

	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))
	assert.Equal(t, []string{"192.0.2.10"}, env.sliceAddresses("ipv4"))
}

// Only ExternalIP addresses are published: they match the public records, and VPC or
// private addresses are not routable from a management cluster outside the VPC.
func TestEnsureDNSHeadlessService_PublishesOnlyExternalAddresses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)
	env.add(newControlPlaneMachine("m1", 0, true,
		externalIP("192.0.2.10"),
		internalIP("10.0.0.2"),
		internalIP("192.168.128.10"),
		internalIP("fd00::2"),
	))

	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))
	assert.Equal(t, []string{"192.0.2.10"}, env.sliceAddresses("ipv4"))
	assert.Nil(t, env.sliceAddresses("ipv6"))
}

func TestEnsureDNSHeadlessService_NodeReplacement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)

	// A single control plane node serves the endpoint.
	env.add(newControlPlaneMachine("old", 0, true, externalIP("192.0.2.10"), externalIP("2001:db8::10")))
	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))
	assert.Equal(t, []string{"192.0.2.10"}, env.sliceAddresses("ipv4"))
	assert.Equal(t, []string{"2001:db8::10"}, env.sliceAddresses("ipv6"))

	// The replacement is still provisioning: it has no addresses yet. This must not stop
	// the inventory from being reconciled.
	env.add(newControlPlaneMachine("new", 1, false))
	require.ErrorIs(t, EnsureDNSHeadlessService(ctx, env.scope), util.ErrReconcileAgain)
	assert.Equal(t, []string{"192.0.2.10"}, env.sliceAddresses("ipv4"))

	// The replacement has addresses but has not passed its readiness checks, so it is not
	// handed out yet and the reconcile asks to be retried.
	newMachine := &infrav1alpha2.LinodeMachine{}
	require.NoError(t, env.client.Get(ctx, types.NamespacedName{Name: "new", Namespace: headlessTestNamespace}, newMachine))
	newMachine.Status.Addresses = []clusterv1.MachineAddress{externalIP("192.0.2.20")}
	require.NoError(t, env.client.Update(ctx, newMachine))
	env.relist()
	err := EnsureDNSHeadlessService(ctx, env.scope)
	require.ErrorIs(t, err, util.ErrReconcileAgain)
	assert.Equal(t, []string{"192.0.2.10"}, env.sliceAddresses("ipv4"))

	// Once ready, both nodes serve the endpoint.
	env.setMachineReady("new", true)
	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))
	assert.Equal(t, []string{"192.0.2.10", "192.0.2.20"}, env.sliceAddresses("ipv4"))

	// The old Machine starts deleting (and draining): it is removed at once, while its
	// LinodeMachine and Linode still exist. The IPv6 slice only had the old node and goes.
	env.startDeletingMachine("old")
	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))
	assert.Equal(t, []string{"192.0.2.20"}, env.sliceAddresses("ipv4"))
	assert.Nil(t, env.sliceAddresses("ipv6"))

	// After the old LinodeMachine is gone, the replacement stays the only backend.
	env.deleteLinodeMachine("old")
	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))
	assert.Equal(t, []string{"192.0.2.20"}, env.sliceAddresses("ipv4"))
}

func TestEnsureDNSHeadlessService_SkipsDeletingLinodeMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	deleting := newControlPlaneMachine("m1", 0, true, externalIP("192.0.2.10"))
	deleting.linodeMachine.Finalizers = []string{infrav1alpha2.MachineFinalizer}
	deleting.linodeMachine.DeletionTimestamp = &metav1.Time{Time: headlessTestEpoch}
	kept := newControlPlaneMachine("m2", 1, true, externalIP("192.0.2.11"))

	env := newHeadlessTestEnv(t, deleting.machine, deleting.linodeMachine)
	env.add(kept)

	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))
	assert.Equal(t, []string{"192.0.2.11"}, env.sliceAddresses("ipv4"))
}

func TestEnsureDNSHeadlessService_RefusesToTakeOverService(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)
	existing := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: env.serviceKey().Name, Namespace: headlessTestNamespace},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: "10.96.0.10",
			Ports:     []corev1.ServicePort{{Port: 80}},
		},
	}
	require.NoError(t, env.client.Create(ctx, existing))
	env.add(newControlPlaneMachine("m1", 0, true, externalIP("192.0.2.10")))

	err := EnsureDNSHeadlessService(ctx, env.scope)
	require.ErrorIs(t, err, errNotOwned)

	svc := &corev1.Service{}
	require.NoError(t, env.client.Get(ctx, env.serviceKey(), svc))
	assert.Equal(t, "10.96.0.10", svc.Spec.ClusterIP)
	assert.Empty(t, svc.OwnerReferences)
	assert.Nil(t, env.sliceAddresses("ipv4"))
}

func TestEnsureDNSHeadlessService_MultiLabelSubDomain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)
	env.add(newControlPlaneMachine("m1", 0, true, externalIP("192.0.2.10")))
	env.scope.LinodeCluster.Spec.Network.DNSSubDomainOverride = "API.Prod"

	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))

	svc := &corev1.Service{}
	name := HeadlessServiceName(env.scope.LinodeCluster)
	assert.Regexp(t, `^capl-api-prod-[0-9a-f]{8}$`, name)
	require.NoError(t, env.client.Get(ctx, types.NamespacedName{Name: name, Namespace: headlessTestNamespace}, svc))
	// The hostname is recorded in lower case, so a lookup by annotation matches any spelling.
	assert.Equal(t, "api.prod.example.com", svc.Annotations[ControlPlaneEndpointHostAnnotation])
	assert.Equal(t, []string{"192.0.2.10"}, env.sliceAddresses("ipv4"))
}

func TestEnsureDNSHeadlessService_DeletesStaleServiceAfterRename(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// A labelled Service this LinodeCluster does not control must be left alone.
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name:      "foreign",
		Namespace: headlessTestNamespace,
		Labels:    map[string]string{EndpointInventoryLabel: EndpointInventoryLabelValue},
	}}
	env := newHeadlessTestEnv(t, foreign)
	env.add(newControlPlaneMachine("m1", 0, true, externalIP("192.0.2.10")))

	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))
	oldKey := env.serviceKey()
	require.NoError(t, env.client.Get(ctx, oldKey, &corev1.Service{}))

	env.scope.LinodeCluster.Spec.Network.DNSSubDomainOverride = "renamed"
	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))

	err := env.client.Get(ctx, oldKey, &corev1.Service{})
	assert.True(t, apierrors.IsNotFound(err), "expected the old Service to be deleted, got %v", err)
	require.NoError(t, env.client.Get(ctx, env.serviceKey(), &corev1.Service{}))
	require.NoError(t, env.client.Get(ctx, types.NamespacedName{Name: "foreign", Namespace: headlessTestNamespace}, &corev1.Service{}))
}

func TestEnsureDNSHeadlessService_CopiesWatchFilterLabel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)
	env.add(newControlPlaneMachine("m1", 0, true, externalIP("192.0.2.10")))
	env.scope.LinodeCluster.Labels = map[string]string{clusterv1.WatchLabel: "shard-a"}

	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))

	svc := &corev1.Service{}
	require.NoError(t, env.client.Get(ctx, env.serviceKey(), svc))
	assert.Equal(t, "shard-a", svc.Labels[clusterv1.WatchLabel])
	v4 := &discoveryv1.EndpointSlice{}
	require.NoError(t, env.client.Get(ctx, env.sliceKey("ipv4"), v4))
	assert.Equal(t, "shard-a", v4.Labels[clusterv1.WatchLabel])
}

func TestDeleteDNSHeadlessServices(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name:      "foreign",
		Namespace: headlessTestNamespace,
		Labels:    map[string]string{EndpointInventoryLabel: EndpointInventoryLabelValue},
	}}
	env := newHeadlessTestEnv(t, foreign)
	env.add(newControlPlaneMachine("m1", 0, true, externalIP("192.0.2.10")))
	require.NoError(t, EnsureDNSHeadlessService(ctx, env.scope))
	key := env.serviceKey()

	// The cluster switches away from DNS load balancing.
	env.scope.LinodeCluster.Spec.Network.LoadBalancerType = "NodeBalancer"
	require.NoError(t, DeleteDNSHeadlessServices(ctx, env.scope))

	err := env.client.Get(ctx, key, &corev1.Service{})
	assert.True(t, apierrors.IsNotFound(err), "expected the inventory Service to be deleted, got %v", err)
	require.NoError(t, env.client.Get(ctx, types.NamespacedName{Name: "foreign", Namespace: headlessTestNamespace}, &corev1.Service{}))
}

// The manager only caches labelled Services and EndpointSlices, so an unlabelled object of
// the same name is invisible to the reconciler until the create is refused.
func TestEnsureDNSHeadlessService_ReportsUncachedNameCollision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)
	env.add(newControlPlaneMachine("m1", 0, true, externalIP("192.0.2.10")))
	withWatch, ok := env.client.(client.WithWatch)
	require.True(t, ok)
	collideOn := func(kind string) interceptor.Funcs {
		return interceptor.Funcs{
			Create: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				switch obj.(type) {
				case *corev1.Service:
					if kind == "service" {
						return apierrors.NewAlreadyExists(corev1.Resource("services"), obj.GetName())
					}
				case *discoveryv1.EndpointSlice:
					if kind == "endpointslice" {
						return apierrors.NewAlreadyExists(discoveryv1.Resource("endpointslices"), obj.GetName())
					}
				}
				return inner.Create(ctx, obj, opts...)
			},
		}
	}

	env.scope.Client = interceptor.NewClient(withWatch, collideOn("service"))
	require.ErrorIs(t, EnsureDNSHeadlessService(ctx, env.scope), errNotOwned)

	env.scope.Client = interceptor.NewClient(withWatch, collideOn("endpointslice"))
	require.ErrorIs(t, EnsureDNSHeadlessService(ctx, env.scope), errNotOwned)
}

// Machines created in the same second are ordered by name, so the machine published before
// it is ready does not change between reconciles.
func TestEnsureDNSHeadlessService_OrdersSameSecondMachinesByName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	env := newHeadlessTestEnv(t)
	env.add(
		newControlPlaneMachine("cp-b", 0, false, externalIP("192.0.2.11")),
		newControlPlaneMachine("cp-a", 0, false, externalIP("192.0.2.10")),
	)

	for range 3 {
		require.ErrorIs(t, EnsureDNSHeadlessService(ctx, env.scope), util.ErrReconcileAgain)
		assert.Equal(t, []string{"192.0.2.10"}, env.sliceAddresses("ipv4"))
		slices.Reverse(env.scope.LinodeMachines.Items)
	}
}

func TestHeadlessServiceName(t *testing.T) {
	t.Parallel()
	cluster := func(subDomain, rootDomain string) *infrav1alpha2.LinodeCluster {
		return &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{Name: "unused"},
			Spec: infrav1alpha2.LinodeClusterSpec{Network: infrav1alpha2.NetworkSpec{
				DNSRootDomain:        rootDomain,
				DNSSubDomainOverride: subDomain,
			}},
		}
	}
	longLabel := strings.Repeat("a", 70)
	tests := []struct {
		name      string
		subDomain string
		// pattern is matched against the whole name.
		pattern string
	}{
		{name: "valid label", subDomain: "test-cluster", pattern: `capl-test-cluster-[0-9a-f]{8}`},
		{name: "dots become dashes", subDomain: "api.prod", pattern: `capl-api-prod-[0-9a-f]{8}`},
		{name: "upper case and underscores", subDomain: "Admin_API.Example", pattern: `capl-admin-api-example-[0-9a-f]{8}`},
		{name: "runs of separators become one dash", subDomain: "a__.b--c", pattern: `capl-a-b-c-[0-9a-f]{8}`},
		{name: "leading digit", subDomain: "1st.cluster", pattern: `capl-1st-cluster-[0-9a-f]{8}`},
		{name: "no letters or digits", subDomain: "_._", pattern: `capl-[0-9a-f]{8}`},
		{name: "too long is shortened", subDomain: longLabel + ".x", pattern: `capl-a{49}-[0-9a-f]{8}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := HeadlessServiceName(cluster(tc.subDomain, "example.com"))
			assert.Empty(t, validation.IsDNS1035Label(got), "invalid service name %q", got)
			assert.Regexp(t, "^"+tc.pattern+"$", got)
		})
	}

	t.Run("distinct hostnames get distinct names", func(t *testing.T) {
		t.Parallel()
		names := map[string]string{}
		for _, lc := range []*infrav1alpha2.LinodeCluster{
			cluster("api.prod", "example.com"),
			cluster("api-prod", "example.com"),
			cluster("api.prod", "example.net"),
			cluster("api", "zone-a.example"),
			cluster("api", "zone-b.example"),
			cluster(longLabel+".x", "example.com"),
			cluster(longLabel+".y", "example.com"),
		} {
			name := HeadlessServiceName(lc)
			fqdn := BuildFQDN(lc)
			assert.NotContains(t, names, name, "%s and %s share the Service name %s", names[name], fqdn, name)
			names[name] = fqdn
		}
	})
}

func TestNormalizeIPs(t *testing.T) {
	t.Parallel()
	assert.Nil(t, normalizeIPs(nil))
	assert.Equal(t,
		[]string{"192.0.2.1", "192.0.2.10"},
		normalizeIPs([]string{"192.0.2.10", "192.0.2.1", "192.0.2.1", "not-an-ip"}),
	)
	assert.Equal(t,
		[]string{"2001:db8::1", "2001:db8::2"},
		normalizeIPs([]string{"2001:db8:0:0::2", "2001:db8::1"}),
	)
}

func flattenSliceAddresses(slice *discoveryv1.EndpointSlice) []string {
	out := make([]string, 0, len(slice.Endpoints))
	for _, ep := range slice.Endpoints {
		out = append(out, ep.Addresses...)
	}
	return out
}
