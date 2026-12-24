package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"

	"github.com/linode/linodego/v3"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/cloud/scope"
	"github.com/linode/cluster-api-provider-linode/util"
	rutil "github.com/linode/cluster-api-provider-linode/util/reconciler"
)

const (
	// EndpointInventoryLabel and EndpointInventoryLabelValue mark the Service and
	// EndpointSlices created to mirror the DNS-based control plane endpoint inside the
	// management cluster. The manager only caches Services and EndpointSlices with this
	// label, so every object CAPL reads back must carry it.
	EndpointInventoryLabel      = "app.kubernetes.io/managed-by"
	EndpointInventoryLabelValue = "cluster-api-provider-linode"

	// endpointSliceManagedByValue is the endpointslice.kubernetes.io/managed-by value. It must
	// not be the built-in EndpointSlice controller's value, or kube-controller-manager would
	// garbage collect the slices because the Service has no selector.
	endpointSliceManagedByValue = "cluster-api-provider-linode.infrastructure.cluster.x-k8s.io"

	headlessServicePortName = "apiserver"

	headlessServiceNameHashLength = 8

	// ControlPlaneEndpointHostAnnotation records, on the headless Service, the control
	// plane endpoint hostname that the Service's EndpointSlices answer for.
	ControlPlaneEndpointHostAnnotation = "infrastructure.cluster.x-k8s.io/control-plane-endpoint-host"
)

// ControlPlaneBackends are the addresses the control plane endpoint hostname resolves to.
type ControlPlaneBackends struct {
	IPv4 []string
	IPv6 []string
	// Pending is true when at least one control plane machine was left out because it
	// has not passed its readiness checks yet.
	Pending bool
}

// GetControlPlaneBackends selects the control plane addresses that the DNS endpoint
// hostname should resolve to. It applies the same selection as public DNS publication,
// so the in-cluster answer matches the public answer once it propagates:
//
//   - only ExternalIP addresses are used: they are the addresses public DNS publishes and
//     the only ones reachable from a management cluster outside the workload VPC;
//   - a LinodeMachine or Machine that is being deleted is left out, so draining and
//     deleted control plane nodes stop receiving new connections at once;
//   - the oldest remaining control plane machine is published as soon as it has an
//     address, because every API-based readiness signal (KCP machine conditions, Node
//     readiness) needs a client to reach the apiserver through this hostname first;
//   - any other machine is published only after its CAPI readiness checks pass, so a
//     replacement node is not handed out before its apiserver is serving.
//
// It does not call any DNS provider.
func GetControlPlaneBackends(ctx context.Context, cscope *scope.ClusterScope) (ControlPlaneBackends, error) {
	var backends ControlPlaneBackends

	dnsTTLSec := rutil.DefaultDNSTTLSec
	subDomain := getSubDomain(cscope.LinodeCluster)

	machines := slices.Clone(cscope.LinodeMachines.Items)
	sortLinodeMachinesByAge(machines)

	firstMachine := true
	var errs []error
	for _, machine := range machines {
		isFirst := firstMachine
		firstMachine = false

		if !machine.DeletionTimestamp.IsZero() {
			continue
		}

		options, err := processLinodeMachine(ctx, cscope, machine, dnsTTLSec, subDomain, isFirst)
		if errors.Is(err, util.ErrReconcileAgain) {
			backends.Pending = true
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to process LinodeMachine %s: %w", machine.Name, err))
			continue
		}

		for _, option := range options {
			if option.DNSRecordType == linodego.RecordTypeAAAA {
				backends.IPv6 = append(backends.IPv6, option.Target)
			} else {
				backends.IPv4 = append(backends.IPv4, option.Target)
			}
		}
	}

	if len(errs) > 0 {
		return ControlPlaneBackends{}, errors.Join(errs...)
	}

	backends.IPv4 = normalizeIPs(backends.IPv4)
	backends.IPv6 = normalizeIPs(backends.IPv6)

	return backends, nil
}

// EnsureDNSHeadlessService mirrors the control plane backends of a DNS load-balanced
// LinodeCluster into a headless Service and matching EndpointSlices in the management
// cluster. A management cluster can serve the control plane endpoint hostname from these
// objects through CoreDNS, so clients there can reach the apiserver before public DNS
// records exist or propagate.
//
// This inventory is reconciled independently of public DNS publication: it never calls a
// DNS provider, and a DNS provider failure must not prevent it from being reconciled.
//
// The resources are inert: a headless Service (clusterIP: None) provisions no kube-proxy
// rules and only resolves if CoreDNS is configured to read it. The Service is owned by the
// LinodeCluster and the EndpointSlices by the Service, so they are garbage collected when
// the cluster is deleted.
//
// It returns util.ErrReconcileAgain, after updating the inventory, when a control plane
// machine is still waiting for its readiness checks.
func EnsureDNSHeadlessService(ctx context.Context, cscope *scope.ClusterScope) error {
	backends, err := GetControlPlaneBackends(ctx, cscope)
	if err != nil {
		return fmt.Errorf("select control plane backends: %w", err)
	}

	port := int32(DetermineAPIServerLBPort(cscope)) // #nosec G115: valid port range
	name := HeadlessServiceName(cscope.LinodeCluster)
	namespace := cscope.LinodeCluster.Namespace

	svc, err := ensureHeadlessService(ctx, cscope, name, namespace, port)
	if err != nil {
		return fmt.Errorf("ensure headless service: %w", err)
	}

	// The DNS subdomain fields can change, which renames the Service. A Service left
	// under the old name would keep answering for a hostname this cluster no longer uses.
	if err := deleteStaleHeadlessServices(ctx, cscope, name); err != nil {
		return fmt.Errorf("delete stale headless services: %w", err)
	}

	if err := ensureEndpointSlice(ctx, cscope, svc, discoveryv1.AddressTypeIPv4, backends.IPv4, port); err != nil {
		return fmt.Errorf("ensure IPv4 endpointslice: %w", err)
	}
	if err := ensureEndpointSlice(ctx, cscope, svc, discoveryv1.AddressTypeIPv6, backends.IPv6, port); err != nil {
		return fmt.Errorf("ensure IPv6 endpointslice: %w", err)
	}

	if backends.Pending {
		return util.ErrReconcileAgain
	}
	return nil
}

// HeadlessServiceName returns the name of the headless Service that mirrors the control
// plane endpoint of a DNS load-balanced LinodeCluster.
//
// The name is "capl-", the DNS subdomain mapped to DNS label characters, and a hash of the
// endpoint hostname: each run of characters other than letters and digits becomes a single
// '-', letters are lowercased, and the subdomain is shortened to fit when needed. For
// example, "api.prod" becomes "capl-api-prod-<hash>". The prefix guarantees the leading
// letter a Service name needs. The hash is always added because the subdomain alone does
// not identify the endpoint: "api.zone-a.example" and "api.zone-b.example" share the
// subdomain "api", and "api.prod" maps to the same characters as "api-prod". The hostname
// is recorded in the ControlPlaneEndpointHostAnnotation of the Service.
func HeadlessServiceName(lc *v1alpha2.LinodeCluster) string {
	words := strings.FieldsFunc(strings.ToLower(getSubDomain(lc)), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	name := strings.Join(append([]string{"capl"}, words...), "-")

	sum := sha256.Sum256([]byte(endpointHost(lc)))
	suffix := hex.EncodeToString(sum[:])[:headlessServiceNameHashLength]
	if maxLen := validation.DNS1035LabelMaxLength - len(suffix) - 1; len(name) > maxLen {
		name = strings.TrimRight(name[:maxLen], "-")
	}
	return name + "-" + suffix
}

// endpointHost returns the control plane endpoint hostname of a DNS load-balanced
// LinodeCluster in lower case, the form recorded in ControlPlaneEndpointHostAnnotation.
func endpointHost(lc *v1alpha2.LinodeCluster) string {
	return strings.ToLower(BuildFQDN(lc))
}

// errNotOwned is returned when an object with the inventory's name exists but is not
// controlled by this LinodeCluster. CAPL never takes over such an object.
var errNotOwned = errors.New("object exists and is not controlled by this LinodeCluster")

func ensureHeadlessService(ctx context.Context, cscope *scope.ClusterScope, name, namespace string, port int32) (*corev1.Service, error) {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}

	_, err := controllerutil.CreateOrUpdate(ctx, cscope.Client, svc, func() error {
		if svc.ResourceVersion != "" && !metav1.IsControlledBy(svc, cscope.LinodeCluster) {
			return fmt.Errorf("service %s/%s: %w", namespace, name, errNotOwned)
		}
		setInventoryLabels(cscope, svc)
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		svc.Annotations[ControlPlaneEndpointHostAnnotation] = endpointHost(cscope.LinodeCluster)

		svc.Spec.ClusterIP = corev1.ClusterIPNone
		svc.Spec.Type = corev1.ServiceTypeClusterIP
		// No selector: endpoints are managed by CAPL directly via EndpointSlices.
		svc.Spec.Selector = nil
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:     headlessServicePortName,
			Port:     port,
			Protocol: corev1.ProtocolTCP,
			// Set what the API server would default, so an unchanged Service is not updated
			// on every reconcile.
			TargetPort: intstr.FromInt32(port),
		}}

		return controllerutil.SetControllerReference(cscope.LinodeCluster, svc, cscope.Client.Scheme())
	})
	if apierrors.IsAlreadyExists(err) {
		// The cache only holds labelled objects, so an unlabelled Service of the same name
		// looks absent until the create is refused.
		return nil, fmt.Errorf("service %s/%s: %w", namespace, name, errNotOwned)
	}
	if err != nil {
		return nil, err
	}

	return svc, nil
}

// DeleteDNSHeadlessServices deletes every headless Service this LinodeCluster controls,
// for a cluster that no longer uses DNS load balancing. loadBalancerType can change after
// creation, and an inventory left behind would keep answering for the old hostname.
func DeleteDNSHeadlessServices(ctx context.Context, cscope *scope.ClusterScope) error {
	return deleteStaleHeadlessServices(ctx, cscope, "")
}

// deleteStaleHeadlessServices deletes the headless Services this LinodeCluster controls
// under any name other than the current one. Their EndpointSlices are owned by them and
// are garbage collected.
func deleteStaleHeadlessServices(ctx context.Context, cscope *scope.ClusterScope, currentName string) error {
	services := &corev1.ServiceList{}
	if err := cscope.Client.List(ctx, services,
		client.InNamespace(cscope.LinodeCluster.Namespace),
		client.MatchingLabels{EndpointInventoryLabel: EndpointInventoryLabelValue},
	); err != nil {
		return err
	}
	for i := range services.Items {
		svc := &services.Items[i]
		if svc.Name == currentName || !metav1.IsControlledBy(svc, cscope.LinodeCluster) {
			continue
		}
		if err := cscope.Client.Delete(ctx, svc, client.Preconditions{UID: &svc.UID}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// setInventoryLabels sets the labels every inventory object carries.
func setInventoryLabels(cscope *scope.ClusterScope, obj metav1.Object) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[EndpointInventoryLabel] = EndpointInventoryLabelValue
	// Keep the objects visible to a LinodeCluster controller that runs with a watch filter.
	if value, ok := cscope.LinodeCluster.Labels[clusterv1.WatchLabel]; ok {
		labels[clusterv1.WatchLabel] = value
	}
	obj.SetLabels(labels)
}

func endpointSliceName(serviceName string, addressType discoveryv1.AddressType) string {
	if addressType == discoveryv1.AddressTypeIPv6 {
		return serviceName + "-ipv6"
	}
	return serviceName + "-ipv4"
}

func ensureEndpointSlice(ctx context.Context, cscope *scope.ClusterScope, svc *corev1.Service, addressType discoveryv1.AddressType, ips []string, port int32) error {
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      endpointSliceName(svc.Name, addressType),
			Namespace: svc.Namespace,
		},
	}

	// When no addresses of this family exist, remove any slice we own so that a deleted
	// backend is no longer served.
	if len(ips) == 0 {
		if err := cscope.Client.Get(ctx, client.ObjectKeyFromObject(slice), slice); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !metav1.IsControlledBy(slice, svc) {
			return fmt.Errorf("endpointslice %s/%s: %w", slice.Namespace, slice.Name, errNotOwned)
		}
		if err := cscope.Client.Delete(ctx, slice, client.Preconditions{UID: &slice.UID}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		return nil
	}

	endpoints := make([]discoveryv1.Endpoint, 0, len(ips))
	for _, ip := range ips {
		endpoints = append(endpoints, discoveryv1.Endpoint{
			Addresses: []string{ip},
			Conditions: discoveryv1.EndpointConditions{
				Ready:       new(true),
				Serving:     new(true),
				Terminating: new(false),
			},
		})
	}

	_, err := controllerutil.CreateOrUpdate(ctx, cscope.Client, slice, func() error {
		if slice.ResourceVersion != "" && !metav1.IsControlledBy(slice, svc) {
			return fmt.Errorf("endpointslice %s/%s: %w", slice.Namespace, slice.Name, errNotOwned)
		}
		setInventoryLabels(cscope, slice)
		// Required so the kubernetes/k8s_external plugin associates the slice with the Service.
		slice.Labels[discoveryv1.LabelServiceName] = svc.Name
		slice.Labels[discoveryv1.LabelManagedBy] = endpointSliceManagedByValue

		slice.AddressType = addressType
		slice.Endpoints = endpoints
		slice.Ports = []discoveryv1.EndpointPort{{
			Name:     new(headlessServicePortName),
			Port:     new(port),
			Protocol: new(corev1.ProtocolTCP),
		}}

		return controllerutil.SetControllerReference(svc, slice, cscope.Client.Scheme())
	})
	if apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("endpointslice %s/%s: %w", slice.Namespace, slice.Name, errNotOwned)
	}
	return err
}

// normalizeIPs returns the unique addresses in canonical form, in a stable order, so that
// repeated reconciles do not rewrite an unchanged EndpointSlice.
func normalizeIPs(ips []string) []string {
	if len(ips) == 0 {
		return nil
	}
	seen := make(map[netip.Addr]struct{}, len(ips))
	addrs := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			continue
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		addrs = append(addrs, addr)
	}
	sort.Slice(addrs, func(i, j int) bool { return addrs[i].Less(addrs[j]) })
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, addr.String())
	}
	return out
}
