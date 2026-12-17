package services

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/linode/cluster-api-provider-linode/cloud/scope"
	"github.com/linode/cluster-api-provider-linode/util"
)

const (
	// headlessServiceManagedByLabel marks the Service/EndpointSlices created to mirror
	// the DNS-based control plane endpoint inside the management cluster.
	headlessServiceManagedByLabel = "app.kubernetes.io/managed-by"
	headlessServiceManagedByValue = "cluster-api-provider-linode"
)

// EnsureDNSHeadlessService mirrors the control plane node IPs of a DNS load-balanced
// LinodeCluster into a headless Service and matching EndpointSlices in the management
// cluster. This lets operators opt-in to serving the control plane endpoint locally via
// CoreDNS's k8s_external/kubernetes plugin (with the "headless" directive), bypassing the
// propagation delay of the externally managed A/AAAA records.
//
// The resources are inert: a headless Service (clusterIP: None) provisions no kube-proxy
// rules and only ever resolves if an operator wires up CoreDNS to read it. They are owned
// by the LinodeCluster so they are garbage collected when the cluster is deleted.
func EnsureDNSHeadlessService(ctx context.Context, cscope *scope.ClusterScope) error {
	ipv4IPs, ipv6IPs, err := getMachineIPs(cscope)
	if err != nil {
		return err
	}

	port := int32(DetermineAPIServerLBPort(cscope)) // #nosec G115: valid port range
	name := getSubDomain(cscope)
	namespace := cscope.LinodeCluster.Namespace

	svc, err := ensureHeadlessService(ctx, cscope, name, namespace, port)
	if err != nil {
		return fmt.Errorf("ensure headless service: %w", err)
	}

	if err := ensureEndpointSlice(ctx, cscope, svc, discoveryv1.AddressTypeIPv4, ipv4IPs, port); err != nil {
		return fmt.Errorf("ensure IPv4 endpointslice: %w", err)
	}
	if err := ensureEndpointSlice(ctx, cscope, svc, discoveryv1.AddressTypeIPv6, ipv6IPs, port); err != nil {
		return fmt.Errorf("ensure IPv6 endpointslice: %w", err)
	}

	return nil
}

func ensureHeadlessService(ctx context.Context, cscope *scope.ClusterScope, name, namespace string, port int32) (*corev1.Service, error) {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, cscope.Client, svc, func() error {
		if svc.Labels == nil {
			svc.Labels = map[string]string{}
		}
		svc.Labels[headlessServiceManagedByLabel] = headlessServiceManagedByValue

		svc.Spec.ClusterIP = corev1.ClusterIPNone
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		// No selector: endpoints are managed by CAPL directly via EndpointSlices.
		svc.Spec.Selector = nil
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:     "apiserver",
			Port:     port,
			Protocol: corev1.ProtocolTCP,
		}}

		return controllerutil.SetControllerReference(cscope.LinodeCluster, svc, cscope.Client.Scheme())
	})
	if err != nil {
		return nil, err
	}

	return svc, nil
}

func ensureEndpointSlice(ctx context.Context, cscope *scope.ClusterScope, svc *corev1.Service, addressType discoveryv1.AddressType, ips []string, port int32) error {
	suffix := "ipv4"
	if addressType == discoveryv1.AddressTypeIPv6 {
		suffix = "ipv6"
	}
	name := fmt.Sprintf("%s-%s", svc.Name, suffix)

	// When no addresses of this family exist, ensure any stale slice is removed.
	if len(ips) == 0 {
		slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: svc.Namespace}}
		if err := cscope.Client.Delete(ctx, slice); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		return nil
	}

	endpoints := make([]discoveryv1.Endpoint, 0, len(ips))
	for _, ip := range ips {
		endpoints = append(endpoints, discoveryv1.Endpoint{
			Addresses:  []string{ip},
			Conditions: discoveryv1.EndpointConditions{Ready: util.Pointer(true)},
		})
	}

	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: svc.Namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, cscope.Client, slice, func() error {
		if slice.Labels == nil {
			slice.Labels = map[string]string{}
		}
		// Required so the kubernetes/k8s_external plugin associates the slice with the Service.
		slice.Labels[discoveryv1.LabelServiceName] = svc.Name
		slice.Labels[headlessServiceManagedByLabel] = headlessServiceManagedByValue

		slice.AddressType = addressType
		slice.Endpoints = endpoints
		slice.Ports = []discoveryv1.EndpointPort{{
			Name:     util.Pointer("apiserver"),
			Port:     util.Pointer(port),
			Protocol: util.Pointer(corev1.ProtocolTCP),
		}}

		return controllerutil.SetControllerReference(svc, slice, cscope.Client.Scheme())
	})
	return err
}
