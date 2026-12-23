/*
Copyright 2023 Akamai Technologies, Inc.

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

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/events"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	kutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/cloud/scope"
	wrappedruntimeclient "github.com/linode/cluster-api-provider-linode/observability/wrappers/runtimeclient"
	wrappedruntimereconciler "github.com/linode/cluster-api-provider-linode/observability/wrappers/runtimereconciler"
	"github.com/linode/cluster-api-provider-linode/util"
	"github.com/linode/cluster-api-provider-linode/util/reconciler"
)

const (
	lbTypeDNS                               string = "dns"
	lbTypeExternal                          string = "external"
	lbTypeNB                                string = "NodeBalancer"
	ConditionPreflightLinodeVPCReady        string = "PreflightLinodeVPCReady"
	ConditionPreflightLinodeNBFirewallReady string = "PreflightLinodeNBFirewallReady"
)

// LinodeClusterReconciler reconciles a LinodeCluster object
type LinodeClusterReconciler struct {
	client.Client
	Recorder           events.EventRecorder
	LinodeClientConfig scope.ClientConfig
	DnsClientConfig    scope.ClientConfig
	WatchFilterValue   string
	ReconcileTimeout   time.Duration
}

// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=linodeclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=linodeclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=linodeclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch;create;update;patch;delete

// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=kubeadmcontrolplanes,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.

func (r *LinodeClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, reconciler.DefaultedLoopTimeout(r.ReconcileTimeout))
	defer cancel()

	logger := ctrl.LoggerFrom(ctx).WithName("LinodeClusterReconciler").WithValues("name", req.String())
	linodeCluster := &infrav1alpha2.LinodeCluster{}
	if err := r.TracedClient().Get(ctx, req.NamespacedName, linodeCluster); err != nil {
		logger.Info("Failed to fetch Linode cluster", "error", err.Error())

		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	cluster, err := kutil.GetOwnerCluster(ctx, r.TracedClient(), linodeCluster.ObjectMeta)
	if err != nil {
		logger.Info("Failed to get owner cluster", "error", err.Error())

		return ctrl.Result{}, client.IgnoreNotFound(err)
	} else if cluster == nil {
		logger.Info("Cluster Controller has not yet set OwnerRef, skipping reconciliation")

		return ctrl.Result{}, nil
	}

	// Create the cluster scope.
	clusterScope, err := scope.NewClusterScope(
		ctx,
		r.LinodeClientConfig,
		r.DnsClientConfig,
		scope.ClusterScopeParams{
			Client:            r.TracedClient(),
			Cluster:           cluster,
			LinodeCluster:     linodeCluster,
			LinodeMachineList: infrav1alpha2.LinodeMachineList{},
		},
	)
	if err != nil {
		logger.Info("Failed to create cluster scope", "error", err.Error())
		return ctrl.Result{}, fmt.Errorf("failed to create cluster scope: %w", err)
	}

	isPaused, _, err := paused.EnsurePausedCondition(ctx, clusterScope.Client, clusterScope.Cluster, clusterScope.LinodeCluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if isPaused {
		logger.Info("linodeCluster or linked cluster is marked as paused, won't reconcile.")
		return ctrl.Result{}, nil
	}

	return r.reconcile(ctx, clusterScope, logger)
}

//nolint:cyclop // can't make it simpler with existing API
func (r *LinodeClusterReconciler) reconcile(
	ctx context.Context,
	clusterScope *scope.ClusterScope,
	logger logr.Logger,
) (res ctrl.Result, reterr error) {
	res = ctrl.Result{}
	clusterScope.LinodeCluster.Status.Ready = false
	clusterScope.LinodeCluster.Status.FailureReason = nil
	clusterScope.LinodeCluster.Status.FailureMessage = new("")

	// Always close the scope when exiting this function so we can persist any LinodeCluster changes.
	defer func() {
		// Filter out any IsNotFound message since client.IgnoreNotFound does not handle aggregate errors
		if err := clusterScope.Close(ctx); utilerrors.FilterOut(util.UnwrapError(err), apierrors.IsNotFound) != nil && reterr == nil {
			logger.Error(err, "failed to patch LinodeCluster")
			reterr = err
		}
	}()

	labels := map[string]string{
		clusterv1.MachineControlPlaneLabel: "",
	}
	if clusterScope.Cluster != nil {
		labels[clusterv1.ClusterNameLabel] = clusterScope.Cluster.Name
	}
	if err := r.TracedClient().List(ctx, &clusterScope.LinodeMachines, client.InNamespace(clusterScope.LinodeCluster.Namespace), client.MatchingLabels(labels)); err != nil {
		return res, err
	}

	if err := clusterScope.SetCredentialRefTokenForLinodeClients(ctx); err != nil {
		logger.Error(err, "failed to update linode client token from Credential Ref")
		return res, err
	}

	// Handle deleted clusters
	if !clusterScope.LinodeCluster.DeletionTimestamp.IsZero() {
		if err := r.reconcileDelete(ctx, logger, clusterScope); err != nil {
			if !reconciler.HasStaleCondition(clusterScope.LinodeCluster.GetCondition(string(clusterv1.ReadyCondition)),
				reconciler.DefaultTimeout(r.ReconcileTimeout, reconciler.DefaultClusterControllerReconcileTimeout)) {
				logger.Info("re-queuing cluster/nb deletion")
				return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultClusterControllerReconcileDelay)}, nil
			}
			return res, err
		}
		return res, nil
	}

	if err := clusterScope.AddFinalizer(ctx); err != nil {
		logger.Error(err, "failed to update cluster finalizer")
		return res, err
	}

	// Perform preflight checks - check if the NB firewall and VPC are created successfully
	if res, err := r.performPreflightChecks(ctx, logger, clusterScope); err != nil || !res.IsZero() {
		return res, err
	}

	// Create
	if clusterScope.LinodeCluster.Spec.ControlPlaneEndpoint.Host == "" {
		if err := r.reconcileCreate(ctx, logger, clusterScope); err != nil {
			if !reconciler.HasStaleCondition(clusterScope.LinodeCluster.GetCondition(clusterv1.ReadyCondition),
				reconciler.DefaultTimeout(r.ReconcileTimeout, reconciler.DefaultClusterControllerReconcileTimeout)) {
				logger.Info("re-queuing cluster/load-balancer creation")
				return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultClusterControllerReconcileDelay)}, nil
			}
			return res, err
		}
	}

	clusterScope.LinodeCluster.Status.Ready = true
	clusterScope.LinodeCluster.Status.Initialization.Provisioned = new(true)
	clusterScope.LinodeCluster.SetCondition(metav1.Condition{
		Type:   clusterv1.ReadyCondition,
		Status: metav1.ConditionTrue,
		Reason: "LoadBalancerReady", // We have to set the reason to not fail object patching
	})

	// The in-cluster endpoint inventory is reconciled first and on its own: neither a
	// machine that is still waiting for addresses nor a public DNS provider failure below
	// may hold back adding a ready backend or removing a deleted one.
	inventoryRes, inventoryErr := reconcileEndpointInventory(ctx, logger, clusterScope)

	lbRes, lbErr := r.reconcileLoadBalancerBackends(ctx, logger, clusterScope)
	if inventoryErr != nil {
		return ctrl.Result{}, inventoryErr
	}
	if lbErr != nil {
		return lbRes, lbErr
	}

	return lowestNonZeroResult(inventoryRes, lbRes), nil
}

func (r *LinodeClusterReconciler) reconcileLoadBalancerBackends(ctx context.Context, logger logr.Logger, clusterScope *scope.ClusterScope) (ctrl.Result, error) {
	for _, eachMachine := range clusterScope.LinodeMachines.Items {
		if len(eachMachine.Status.Addresses) == 0 {
			return ctrl.Result{}, nil
		}
	}

	if err := addMachineToLB(ctx, clusterScope); err != nil {
		if errors.Is(err, util.ErrReconcileAgain) {
			logger.Info("re-queuing adding machine to loadbalancer")
			return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultMachineControllerRetryDelay)}, nil
		}
		logger.Error(err, "Failed to add Linode machine to loadbalancer option")
		return retryIfTransient(err, logger)
	}

	return ctrl.Result{}, nil
}

// lowestNonZeroResult returns the result that requeues soonest.
func lowestNonZeroResult(first, second ctrl.Result) ctrl.Result {
	switch {
	case first.IsZero():
		return second
	case second.IsZero():
		return first
	case first.RequeueAfter <= second.RequeueAfter:
		return first
	default:
		return second
	}
}

func (r *LinodeClusterReconciler) performPreflightChecks(ctx context.Context, logger logr.Logger, clusterScope *scope.ClusterScope) (ctrl.Result, error) {
	// Check VPC configuration - either direct ID or reference
	if clusterScope.LinodeCluster.Spec.VPCID != nil || clusterScope.LinodeCluster.Spec.VPCRef != nil {
		if !reconciler.ConditionTrue(clusterScope.LinodeCluster.GetCondition(ConditionPreflightLinodeVPCReady)) {
			res, err := r.reconcilePreflightLinodeVPCCheck(ctx, logger, clusterScope)
			if err != nil || !res.IsZero() {
				// The condition is already set in reconcilePreflightLinodeVPCCheck, so we don't need to set it again
				return res, err
			}
		}
	}

	if res, err := r.reconcilePreflightFirewallCheck(ctx, logger, clusterScope); err != nil || !res.IsZero() {
		return res, err
	}

	return ctrl.Result{}, nil
}

func (r *LinodeClusterReconciler) reconcilePreflightFirewallCheck(ctx context.Context, logger logr.Logger, clusterScope *scope.ClusterScope) (ctrl.Result, error) {
	if reconciler.ConditionTrue(clusterScope.LinodeCluster.GetCondition(ConditionPreflightLinodeNBFirewallReady)) {
		return ctrl.Result{}, nil
	}

	if clusterScope.LinodeCluster.Spec.Network.NodeBalancerFirewallID != nil {
		return r.reconcilePreflightFirewallID(ctx, logger, clusterScope), nil
	}

	if clusterScope.LinodeCluster.Spec.NodeBalancerFirewallRef != nil {
		return r.reconcilePreflightFirewallRef(ctx, logger, clusterScope)
	}

	return ctrl.Result{}, nil
}

func (r *LinodeClusterReconciler) reconcilePreflightFirewallID(ctx context.Context, logger logr.Logger, clusterScope *scope.ClusterScope) ctrl.Result {
	firewallID := *clusterScope.LinodeCluster.Spec.Network.NodeBalancerFirewallID
	logger.Info("Verifying direct NodeBalancerFirewallID", "firewallID", firewallID)
	_, err := clusterScope.LinodeClient.GetFirewall(ctx, firewallID)
	if err != nil {
		logger.Error(err, "Failed to get NodeBalancer firewall with provided ID", "firewallID", firewallID)
		clusterScope.LinodeCluster.SetCondition(metav1.Condition{
			Type:    ConditionPreflightLinodeNBFirewallReady,
			Status:  metav1.ConditionFalse,
			Reason:  util.CreateError,
			Message: err.Error(),
		})
		return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultClusterControllerReconcileDelay)}
	}
	clusterScope.LinodeCluster.SetCondition(metav1.Condition{
		Type:   ConditionPreflightLinodeNBFirewallReady,
		Status: metav1.ConditionTrue,
		Reason: LinodeFirewallReadyReason, // We have to set the reason to not fail object patching
	})
	return ctrl.Result{}
}

func (r *LinodeClusterReconciler) reconcilePreflightFirewallRef(ctx context.Context, logger logr.Logger, clusterScope *scope.ClusterScope) (ctrl.Result, error) {
	name := clusterScope.LinodeCluster.Spec.NodeBalancerFirewallRef.Name
	namespace := clusterScope.LinodeCluster.Spec.NodeBalancerFirewallRef.Namespace
	if namespace == "" {
		namespace = clusterScope.LinodeCluster.Namespace
	}

	linodeFirewall := &infrav1alpha2.LinodeFirewall{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
	}
	objectKey := client.ObjectKeyFromObject(linodeFirewall)
	err := clusterScope.Client.Get(ctx, objectKey, linodeFirewall)
	if err != nil {
		logger.Error(err, "Failed to fetch LinodeFirewall")
		if reconciler.HasStaleCondition(clusterScope.LinodeCluster.GetCondition(ConditionPreflightLinodeNBFirewallReady),
			reconciler.DefaultTimeout(r.ReconcileTimeout, reconciler.DefaultClusterControllerReconcileTimeout)) {
			clusterScope.LinodeCluster.SetCondition(metav1.Condition{
				Type:    ConditionPreflightLinodeNBFirewallReady,
				Status:  metav1.ConditionFalse,
				Reason:  util.CreateError,
				Message: err.Error(),
			})

			return ctrl.Result{}, err
		}
		clusterScope.LinodeCluster.SetCondition(metav1.Condition{
			Type:   ConditionPreflightLinodeNBFirewallReady,
			Status: metav1.ConditionFalse,
			Reason: "LinodeFirewallNotYetAvailable", // We have to set the reason to not fail object patching
		})

		return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultClusterControllerReconcileDelay)}, nil
	}
	if linodeFirewall.Spec.FirewallID == nil {
		logger.Info("Linode firewall not yet available")
		clusterScope.LinodeCluster.SetCondition(metav1.Condition{
			Type:   ConditionPreflightLinodeNBFirewallReady,
			Status: metav1.ConditionFalse,
			Reason: "LinodeFirewallNotYetAvailable", // We have to set the reason to not fail object patching
		})

		return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultClusterControllerReconcileDelay)}, nil
	}

	// Only set to true if there was no error
	clusterScope.LinodeCluster.SetCondition(metav1.Condition{
		Type:   ConditionPreflightLinodeNBFirewallReady,
		Status: metav1.ConditionTrue,
		Reason: LinodeFirewallReadyReason, // We have to set the reason to not fail object patching
	})

	return ctrl.Result{}, nil
}

func (r *LinodeClusterReconciler) reconcilePreflightLinodeVPCCheck(ctx context.Context, logger logr.Logger, clusterScope *scope.ClusterScope) (ctrl.Result, error) {
	// If VPCID is directly specified, check if it exists
	if clusterScope.LinodeCluster.Spec.VPCID != nil {
		vpcID := *clusterScope.LinodeCluster.Spec.VPCID
		vpc, err := clusterScope.LinodeClient.GetVPC(ctx, vpcID)
		if err != nil {
			logger.Error(err, "Failed to get VPC with provided ID", "vpcID", vpcID)
			clusterScope.LinodeCluster.SetCondition(metav1.Condition{
				Type:    ConditionPreflightLinodeVPCReady,
				Status:  metav1.ConditionFalse,
				Reason:  util.CreateError,
				Message: fmt.Sprintf("VPC with ID %d not found: %v", vpcID, err),
			})
			return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultClusterControllerReconcileDelay)}, nil
		}
		// VPC exists, verify it has at least one subnet
		if len(vpc.Subnets) == 0 {
			err := fmt.Errorf("VPC with ID %d has no subnets", vpcID)
			logger.Error(err, "Failed preflight check: VPC has no subnets")
			clusterScope.LinodeCluster.SetCondition(metav1.Condition{
				Type:    ConditionPreflightLinodeVPCReady,
				Status:  metav1.ConditionFalse,
				Reason:  util.CreateError,
				Message: err.Error(),
			})
			return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultClusterControllerReconcileDelay)}, nil
		}

		// Only set to true if there was no error
		clusterScope.LinodeCluster.SetCondition(metav1.Condition{
			Type:   ConditionPreflightLinodeVPCReady,
			Status: metav1.ConditionTrue,
			Reason: "LinodeVPCReady", // We have to set the reason to not fail object patching
		})

		return ctrl.Result{}, nil
	}

	// Otherwise, check for VPCRef
	name := clusterScope.LinodeCluster.Spec.VPCRef.Name
	namespace := clusterScope.LinodeCluster.Spec.VPCRef.Namespace
	if namespace == "" {
		namespace = clusterScope.LinodeCluster.Namespace
	}
	linodeVPC := infrav1alpha2.LinodeVPC{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
		},
	}
	if err := clusterScope.Client.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "Failed to fetch LinodeVPC")
		} else {
			logger.Info("LinodeVPC not yet available", "vpc", client.ObjectKeyFromObject(&linodeVPC))
		}
		if reconciler.HasStaleCondition(clusterScope.LinodeCluster.GetCondition(ConditionPreflightLinodeVPCReady),
			reconciler.DefaultTimeout(r.ReconcileTimeout, reconciler.DefaultClusterControllerReconcileTimeout)) {
			clusterScope.LinodeCluster.SetCondition(metav1.Condition{
				Type:    ConditionPreflightLinodeVPCReady,
				Status:  metav1.ConditionFalse,
				Reason:  util.CreateError,
				Message: err.Error(),
			})
			return ctrl.Result{}, err
		}
		clusterScope.LinodeCluster.SetCondition(metav1.Condition{
			Type:   ConditionPreflightLinodeVPCReady,
			Status: metav1.ConditionFalse,
			Reason: "LinodeVPCNotYetAvailable", // We have to set the reason to not fail object patching
		})
		return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultClusterControllerReconcileDelay)}, nil
	} else if !linodeVPC.Status.Ready {
		logger.Info("LinodeVPC is not yet available")
		clusterScope.LinodeCluster.SetCondition(metav1.Condition{
			Type:   ConditionPreflightLinodeVPCReady,
			Status: metav1.ConditionFalse,
			Reason: "LinodeVPCNotYetAvailable", // We have to set the reason to not fail object patching
		})
		return ctrl.Result{RequeueAfter: reconciler.WithJitter(reconciler.DefaultClusterControllerReconcileDelay)}, nil
	}

	// Only set to true if there was no error
	clusterScope.LinodeCluster.SetCondition(metav1.Condition{
		Type:   ConditionPreflightLinodeVPCReady,
		Status: metav1.ConditionTrue,
		Reason: "LinodeVPCReady", // We have to set the reason to not fail object patching
	})
	return ctrl.Result{}, nil
}

func (r *LinodeClusterReconciler) setFailureReason(clusterScope *scope.ClusterScope, failureReason, failureMessage string) {
	clusterScope.LinodeCluster.Status.FailureReason = new(failureReason)
	clusterScope.LinodeCluster.Status.FailureMessage = new(failureMessage)

	clusterScope.LinodeCluster.SetCondition(metav1.Condition{
		Type:    clusterv1.ReadyCondition,
		Status:  metav1.ConditionFalse,
		Reason:  failureReason,
		Message: failureMessage,
	})
}

func (r *LinodeClusterReconciler) reconcileCreate(ctx context.Context, logger logr.Logger, clusterScope *scope.ClusterScope) error {
	if err := clusterScope.AddCredentialsRefFinalizer(ctx); err != nil {
		logger.Error(err, "failed to update credentials finalizer")
		r.setFailureReason(clusterScope, util.CreateError, err.Error())
		return err
	}

	// handle creation for the loadbalancer for the control plane
	if clusterScope.LinodeCluster.Spec.Network.LoadBalancerType == lbTypeDNS {
		handleDNS(clusterScope)
	} else {
		if err := handleNBCreate(ctx, logger, clusterScope); err != nil {
			return err
		}
	}

	return nil
}

func (r *LinodeClusterReconciler) reconcileDelete(ctx context.Context, logger logr.Logger, clusterScope *scope.ClusterScope) error {
	logger.Info("deleting cluster")
	switch {
	case clusterScope.LinodeCluster.Spec.Network.LoadBalancerType == lbTypeExternal:
		logger.Info("LoadBalacing managed externally, nothing to do.")
		clusterScope.LinodeCluster.SetCondition(metav1.Condition{
			Type:    clusterv1.ReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  clusterv1.DeletionCompletedReason,
			Message: "Deletion in progress",
		})

	case clusterScope.LinodeCluster.Spec.Network.LoadBalancerType == lbTypeDNS:
		if err := removeMachineFromDNS(ctx, logger, clusterScope); err != nil {
			return fmt.Errorf("remove machine from loadbalancer: %w", err)
		}
		clusterScope.LinodeCluster.SetCondition(metav1.Condition{
			Type:    clusterv1.ReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  clusterv1.DeletionCompletedReason,
			Message: "Load balancing for Type DNS deleted",
		})

	case clusterScope.LinodeCluster.Spec.Network.LoadBalancerType == lbTypeNB && clusterScope.LinodeCluster.Spec.Network.NodeBalancerID == nil:
		logger.Info("NodeBalancer ID is missing for Type NodeBalancer, nothing to do")

	case clusterScope.LinodeCluster.Spec.Network.LoadBalancerType == lbTypeNB && clusterScope.LinodeCluster.Spec.Network.NodeBalancerID != nil:
		if err := removeMachineFromNB(ctx, logger, clusterScope); err != nil {
			return fmt.Errorf("remove machine from loadbalancer: %w", err)
		}

		err := clusterScope.LinodeClient.DeleteNodeBalancer(ctx, *clusterScope.LinodeCluster.Spec.Network.NodeBalancerID)
		if util.IgnoreLinodeAPIError(err, http.StatusNotFound) != nil {
			logger.Error(err, "failed to delete NodeBalancer")
			r.setFailureReason(clusterScope, util.DeleteError, err.Error())
			r.Recorder.Eventf(
				clusterScope.LinodeCluster,
				nil,
				corev1.EventTypeWarning,
				util.DeleteError,
				"DeleteNodeBalancer",
				err.Error(),
			)
			return err
		}

		clusterScope.LinodeCluster.SetCondition(metav1.Condition{
			Type:    clusterv1.ReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  clusterv1.DeletionCompletedReason,
			Message: "Load balancer for Type NodeBalancer deleted",
		})

		clusterScope.LinodeCluster.Spec.Network.NodeBalancerID = nil
		clusterScope.LinodeCluster.Spec.Network.ApiserverNodeBalancerConfigID = nil
		clusterScope.LinodeCluster.Spec.Network.AdditionalPorts = []infrav1alpha2.LinodeNBPortConfig{}
	}
	if len(clusterScope.LinodeMachines.Items) > 0 {
		return errors.New("waiting for associated LinodeMachine objects to be deleted")
	}

	util.DeleteClusterIPs(clusterScope.Cluster.Name, clusterScope.Cluster.Namespace)

	if err := clusterScope.RemoveCredentialsRefFinalizer(ctx); err != nil {
		logger.Error(err, "failed to remove credentials finalizer")
		r.setFailureReason(clusterScope, util.DeleteError, err.Error())
		return err
	}
	controllerutil.RemoveFinalizer(clusterScope.LinodeCluster, infrav1alpha2.ClusterFinalizer)
	if controllerutil.ContainsFinalizer(clusterScope.LinodeCluster, infrav1alpha2.GroupVersion.String()) {
		controllerutil.RemoveFinalizer(clusterScope.LinodeCluster, infrav1alpha2.GroupVersion.String())
	}

	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *LinodeClusterReconciler) SetupWithManager(mgr ctrl.Manager, options crcontroller.Options) error {
	err := ctrl.NewControllerManagedBy(mgr).
		For(&infrav1alpha2.LinodeCluster{}).
		WithOptions(options).
		// we care about reconciling on metadata updates for LinodeClusters because the OwnerRef for the Cluster is needed
		WithEventFilter(predicates.ResourceHasFilterLabel(mgr.GetScheme(), mgr.GetLogger(), r.WatchFilterValue)).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(
				kutil.ClusterToInfrastructureMapFunc(context.TODO(), infrav1alpha2.GroupVersion.WithKind("LinodeCluster"), mgr.GetClient(), &infrav1alpha2.LinodeCluster{}),
			),
			builder.WithPredicates(predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(mgr.GetScheme(), mgr.GetLogger())),
		).
		Watches(
			&clusterv1.Machine{},
			handler.EnqueueRequestsFromMapFunc(machineToLinodeCluster(r.TracedClient(), mgr.GetLogger())),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc: func(e event.CreateEvent) bool { return false },
				UpdateFunc: func(e event.UpdateEvent) bool {
					if e.ObjectOld == nil || e.ObjectNew == nil {
						return false
					}
					_, isControlPlane := e.ObjectNew.GetLabels()[clusterv1.MachineControlPlaneLabel]
					return isControlPlane
				},
				DeleteFunc:  func(event.DeleteEvent) bool { return false },
				GenericFunc: func(event.GenericEvent) bool { return false },
			}),
		).
		Watches(
			&infrav1alpha2.LinodeMachine{},
			handler.EnqueueRequestsFromMapFunc(linodeMachineToLinodeCluster(r.TracedClient(), mgr.GetLogger())),
		).
		// Restore the control plane endpoint inventory promptly if it is changed or deleted.
		Owns(&corev1.Service{}).
		Watches(
			&discoveryv1.EndpointSlice{},
			handler.EnqueueRequestsFromMapFunc(endpointSliceToLinodeCluster(r.TracedClient(), mgr.GetLogger())),
		).Complete(wrappedruntimereconciler.NewRuntimeReconcilerWithTracing(r, wrappedruntimereconciler.DefaultDecorator()))
	if err != nil {
		return fmt.Errorf("failed to build controller: %w", err)
	}

	return nil
}

func (r *LinodeClusterReconciler) TracedClient() client.Client {
	return wrappedruntimeclient.NewRuntimeClientWithTracing(r.Client, wrappedruntimeclient.DefaultDecorator())
}
