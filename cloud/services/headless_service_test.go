package services

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/cloud/scope"
)

func headlessTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, infrav1alpha2.AddToScheme(scheme))
	return scheme
}

func readyControlPlaneMachine(name string, ips ...string) infrav1alpha2.LinodeMachine {
	addrs := make([]clusterv1.MachineAddress, 0, len(ips))
	for _, ip := range ips {
		addrs = append(addrs, clusterv1.MachineAddress{Type: clusterv1.MachineExternalIP, Address: ip})
	}
	return infrav1alpha2.LinodeMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: infrav1alpha2.LinodeMachineStatus{
			Ready:     true,
			Addresses: addrs,
		},
	}
}

func dnsClusterScope(fakeClient client.Client, machines ...infrav1alpha2.LinodeMachine) *scope.ClusterScope {
	return &scope.ClusterScope{
		Client: fakeClient,
		LinodeCluster: &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
				UID:       "test-uid",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "dns",
					DNSRootDomain:    "example.com",
				},
			},
		},
		LinodeMachines: infrav1alpha2.LinodeMachineList{Items: machines},
	}
}

func TestEnsureDNSHeadlessService_CreatesServiceAndSlices(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := headlessTestScheme(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	cscope := dnsClusterScope(fakeClient,
		readyControlPlaneMachine("m1", "192.0.2.10", "2001:db8::1"),
		readyControlPlaneMachine("m2", "192.0.2.11"),
	)

	require.NoError(t, EnsureDNSHeadlessService(ctx, cscope))

	// Headless Service exists and is configured correctly.
	svc := &corev1.Service{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "test-cluster", Namespace: "default"}, svc))
	assert.Equal(t, corev1.ClusterIPNone, svc.Spec.ClusterIP)
	assert.Nil(t, svc.Spec.Selector)
	require.Len(t, svc.Spec.Ports, 1)
	assert.Equal(t, int32(DefaultApiserverLBPort), svc.Spec.Ports[0].Port)
	assert.Equal(t, headlessServiceManagedByValue, svc.Labels[headlessServiceManagedByLabel])
	require.Len(t, svc.OwnerReferences, 1)
	assert.Equal(t, "test-cluster", svc.OwnerReferences[0].Name)

	// IPv4 EndpointSlice has both IPv4 addresses.
	v4 := &discoveryv1.EndpointSlice{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "test-cluster-ipv4", Namespace: "default"}, v4))
	assert.Equal(t, discoveryv1.AddressTypeIPv4, v4.AddressType)
	assert.Equal(t, "test-cluster", v4.Labels[discoveryv1.LabelServiceName])
	assert.ElementsMatch(t, []string{"192.0.2.10", "192.0.2.11"}, flattenSliceAddresses(v4))
	require.Len(t, v4.OwnerReferences, 1)
	assert.Equal(t, "test-cluster", v4.OwnerReferences[0].Name)

	// IPv6 EndpointSlice has the single IPv6 address.
	v6 := &discoveryv1.EndpointSlice{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "test-cluster-ipv6", Namespace: "default"}, v6))
	assert.Equal(t, discoveryv1.AddressTypeIPv6, v6.AddressType)
	assert.ElementsMatch(t, []string{"2001:db8::1"}, flattenSliceAddresses(v6))
}

func TestEnsureDNSHeadlessService_UsesSubDomainOverride(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := headlessTestScheme(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	cscope := dnsClusterScope(fakeClient, readyControlPlaneMachine("m1", "192.0.2.10"))
	cscope.LinodeCluster.Spec.Network.DNSSubDomainOverride = "custom-host"

	require.NoError(t, EnsureDNSHeadlessService(ctx, cscope))

	svc := &corev1.Service{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "custom-host", Namespace: "default"}, svc))

	v4 := &discoveryv1.EndpointSlice{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "custom-host-ipv4", Namespace: "default"}, v4))
	assert.Equal(t, "custom-host", v4.Labels[discoveryv1.LabelServiceName])
}

func TestEnsureDNSHeadlessService_PrunesStaleIPv6Slice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := headlessTestScheme(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	// First pass: a machine with an IPv6 address creates an IPv6 slice.
	cscope := dnsClusterScope(fakeClient, readyControlPlaneMachine("m1", "192.0.2.10", "2001:db8::1"))
	require.NoError(t, EnsureDNSHeadlessService(ctx, cscope))
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "test-cluster-ipv6", Namespace: "default"}, &discoveryv1.EndpointSlice{}))

	// Second pass: IPv6 address is gone, the stale slice should be removed.
	cscope.LinodeMachines.Items = []infrav1alpha2.LinodeMachine{readyControlPlaneMachine("m1", "192.0.2.10")}
	require.NoError(t, EnsureDNSHeadlessService(ctx, cscope))

	err := fakeClient.Get(ctx, types.NamespacedName{Name: "test-cluster-ipv6", Namespace: "default"}, &discoveryv1.EndpointSlice{})
	assert.True(t, apierrors.IsNotFound(err), "expected IPv6 slice to be deleted, got %v", err)

	// IPv4 slice is updated in place and still present.
	v4 := &discoveryv1.EndpointSlice{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "test-cluster-ipv4", Namespace: "default"}, v4))
	assert.ElementsMatch(t, []string{"192.0.2.10"}, flattenSliceAddresses(v4))
}

func TestEnsureDNSHeadlessService_SkipsNotReadyMachines(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := headlessTestScheme(t)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	notReady := readyControlPlaneMachine("m2", "192.0.2.11")
	notReady.Status.Ready = false

	cscope := dnsClusterScope(fakeClient, readyControlPlaneMachine("m1", "192.0.2.10"), notReady)
	require.NoError(t, EnsureDNSHeadlessService(ctx, cscope))

	v4 := &discoveryv1.EndpointSlice{}
	require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Name: "test-cluster-ipv4", Namespace: "default"}, v4))
	assert.ElementsMatch(t, []string{"192.0.2.10"}, flattenSliceAddresses(v4))
}

func flattenSliceAddresses(slice *discoveryv1.EndpointSlice) []string {
	out := make([]string, 0, len(slice.Endpoints))
	for _, ep := range slice.Endpoints {
		out = append(out, ep.Addresses...)
	}
	return out
}
