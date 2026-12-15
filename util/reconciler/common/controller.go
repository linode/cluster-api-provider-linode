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

package common

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	kutil "sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/linode/cluster-api-provider-linode/clients"
	cscope "github.com/linode/cluster-api-provider-linode/cloud/scope"
	wrappedruntimeclient "github.com/linode/cluster-api-provider-linode/observability/wrappers/runtimeclient"
	wrappedruntimereconciler "github.com/linode/cluster-api-provider-linode/observability/wrappers/runtimereconciler"
	"github.com/linode/cluster-api-provider-linode/util"
	"github.com/linode/cluster-api-provider-linode/util/reconciler"
)

const (
	// ReadyConditionReasonReconciling indicates actual state has drifted and is being reconciled to desired state.
	ReadyConditionReasonReconciling = "Reconciling"
	// ReadyConditionReasonReconciled indicates actual state has reached desired state.
	ReadyConditionReasonReconciled = "Reconciled"
	// ReadyConditionReasonStuck indicates actual state is unable to reconcile to desired state.
	ReadyConditionReasonStuck = "Stuck"
)

// ErrStuckReconcile signals to the controller that an attempted reconcile is stuck.
// Reconcilers may return this error to prevent requeues of the same reconcile request.
// Wrap this error to add additional context to the resource's Ready condition.
var ErrStuckReconcile = errors.New("stuck reconcile")

type Reconciler[S scope, O client.Object] interface {
	// Name returns the name of the object being reconciled.
	Name() string
	// Object returns a pointer to the object kind being reconciled.
	Object() O
	// RequeueAfter tells the controller how long to wait before triggering another reconciliation.
	RequeueAfter() time.Duration
	// Timeout returns the maximum duration for a single reconciliation.
	Timeout() time.Duration
	// AddWatches adds watches to the controller builder.
	AddWatches(*builder.Builder, clients.K8sClient)
	// NewScope creates a new scope for each reconciliation.
	NewScope(context.Context, clients.K8sClient, O, *clusterv1.Cluster) (S, error)
	// Apply applies the desired state to the object.
	Apply(context.Context, S, logr.Logger) (ctrl.Result, error)
	// Delete handles the deletion of the object.
	Delete(context.Context, S, logr.Logger) (ctrl.Result, error)
	// HandleFailureCondition handles the failure condition for a single reconciliation.
	// It also returns the error type to be set on the resource's Ready condition reason.
	HandleFailureCondition(S, error) string
}

type scope interface {
	AddFinalizer(context.Context) error
	RemoveFinalizer()
	AddCredentialsRefFinalizer(context.Context) error
	RemoveCredentialsRefFinalizer(context.Context) error
	Close(context.Context) error
	SetCredentialRefTokenForLinodeClients(context.Context) error
	Action() cscope.ActionType
}

type object interface {
	client.Object
	paused.ConditionSetter
	SetCondition(metav1.Condition)
	GetCondition(string) *metav1.Condition
}

func setReadyCondition(obj object, status metav1.ConditionStatus, reason, message string) {
	cond := metav1.Condition{Type: string(clusterv1.ReadyCondition)}
	if current := obj.GetCondition(cond.Type); current != nil && current.Status == status {
		cond = *current
	}
	cond.Status = status
	cond.Reason = reason
	cond.Message = message
	obj.SetCondition(cond)
}

type controller[S scope, O object] struct {
	rec          Reconciler[S, O]
	cl           clients.K8sClient
	newScope     func(context.Context, clients.K8sClient, O, *clusterv1.Cluster) (S, error)
	logrOverride *logr.Logger
}

// NewControllerFor creates a new controller for the given Reconciler implementation.
func NewControllerFor[S scope, O object](rec Reconciler[S, O]) *controller[S, O] {
	return &controller[S, O]{rec: rec}
}

// WithClientForTest sets the Kubernetes client for the controller, primarily used for testing.
func (c *controller[S, O]) WithClientForTest(cl clients.K8sClient) *controller[S, O] {
	c.cl = cl
	return c
}

// WithNewScopeForTest sets the function to create a new scope for the controller, primarily used for testing.
func (c *controller[S, O]) WithNewScopeForTest(fn func(context.Context, clients.K8sClient, O, *clusterv1.Cluster) (S, error)) *controller[S, O] {
	c.newScope = fn
	return c
}

// WithLoggerForTest sets the logger for the controller, primarily used for testing.
func (c *controller[S, O]) WithLoggerForTest(logger logr.Logger) *controller[S, O] {
	c.logrOverride = &logger
	return c
}

// SetupWithManager sets up the controller with the given manager and options.
func (c *controller[S, O]) SetupWithManager(mgr ctrl.Manager, options ctrlcontroller.Options) error {
	options.ReconciliationTimeout = c.timeout()

	c.cl = wrappedruntimeclient.NewRuntimeClientWithTracing(mgr.GetClient(), wrappedruntimeclient.DefaultDecorator())

	obj := c.rec.Object()
	bldr := ctrl.NewControllerManagedBy(mgr).Named(c.rec.Name()).WithOptions(options)
	c.rec.AddWatches(bldr, c.cl)

	objList, err := objectListKind(c.cl.Scheme(), obj)
	if err != nil {
		return err
	}

	mapper, err := kutil.ClusterToTypedObjectsMapper(c.cl, objList, c.cl.Scheme())
	if err != nil {
		return fmt.Errorf("failed to create mapper for %s: %w", c.rec.Name(), err)
	}

	return bldr.
		Watches(
			obj,
			&handler.EnqueueRequestForObject{},
			// Only reconcile on changes to spec, labels, or annotations.
			// This assumes this controller is solely responsible for this resource type's status updates.
			builder.WithPredicates(predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.LabelChangedPredicate{},
				predicate.AnnotationChangedPredicate{},
			)),
		).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(mapper),
			builder.WithPredicates(predicates.ClusterPausedTransitionsOrInfrastructureProvisioned(c.cl.Scheme(), mgr.GetLogger())),
		).
		Complete(wrappedruntimereconciler.NewRuntimeReconcilerWithTracing(
			reconcile.AsReconciler(c.cl, c),
			wrappedruntimereconciler.DefaultDecorator(),
		))
}

func (c *controller[S, O]) timeout() time.Duration {
	return reconciler.DefaultedLoopTimeout(c.rec.Timeout())
}

// Reconcile is the main reconciliation loop for the controller.
// It handles cluster ownership, pause checks, scope creation, credential secret management,
// and delegates to the Reconciler implementation for actual reconciliation logic.
func (c *controller[S, O]) Reconcile(ctx context.Context, obj O) (res ctrl.Result, err error) {
	logger := c.logger(ctx).WithName(c.rec.Name()).WithValues("name", obj.GetName(), "namespace", obj.GetNamespace())

	cluster, err := c.setClusterOwner(ctx, obj)
	if err != nil {
		logger.Error(err, "failed to fetch cluster from metadata")
		return ctrl.Result{}, err
	}

	isPaused, err := c.checkForPause(ctx, obj, cluster)
	if err != nil {
		return res, err
	}
	if isPaused {
		logger.Info("resource or linked cluster is paused, skipping reconciliation")
		return res, nil
	}

	recScope, err := c.createScope(ctx, obj, cluster)
	if err != nil {
		return res, err
	}

	var prevCond *metav1.Condition
	if cond := obj.GetCondition(string(clusterv1.ReadyCondition)); cond != nil {
		prevCond = cond.DeepCopy()
	}
	var preserveReadyCondition bool

	// Defer function to handle failure conditions for either Delete/Apply, requeue logic, and patching the object.
	defer func() {
		if err != nil {
			// Update conditions based on reconciliation error
			res, err = c.handleError(recScope, obj, res, err, preserveReadyCondition)
		}

		// Intermediate states are not persisted, so compare the final status to the original.
		if cond := obj.GetCondition(string(clusterv1.ReadyCondition)); prevCond != nil && cond != nil && cond.Status == prevCond.Status {
			updated := *cond
			updated.LastTransitionTime = prevCond.LastTransitionTime
			obj.SetCondition(updated)
		}

		if patchErr := recScope.Close(ctx); patchErr != nil && utilerrors.FilterOut(util.UnwrapError(patchErr), apierrors.IsNotFound) != nil {
			logger.Error(patchErr, "failed to patch")
			err = errors.Join(err, patchErr)
		}
	}()

	if !obj.GetDeletionTimestamp().IsZero() {
		res, preserveReadyCondition, err = c.handleDelete(ctx, recScope, obj, logger)
		return res, err
	}

	return c.handleApply(ctx, recScope, obj, logger)
}

func (c *controller[S, O]) logger(ctx context.Context) logr.Logger {
	if c.logrOverride != nil {
		return *c.logrOverride
	}
	return ctrl.LoggerFrom(ctx)
}

func (c *controller[S, O]) setClusterOwner(ctx context.Context, obj O) (*clusterv1.Cluster, error) {
	if _, ok := obj.GetLabels()[clusterv1.ClusterNameLabel]; !ok {
		//nolint:nilnil // a nil pointer here is a value signaling no cluster is referenced
		return nil, nil
	}

	cluster, err := kutil.GetClusterFromMetadata(ctx, c.cl, metav1.ObjectMeta{Namespace: obj.GetNamespace(), Labels: obj.GetLabels()})
	if client.IgnoreNotFound(err) != nil {
		return nil, err
	}

	// Set the owner reference to the Linode cluster if it is not nil.
	// It internally handleds the case where the cluster is not found.
	if err := util.SetOwnerReferenceToLinodeCluster(ctx, c.cl, cluster, obj, c.cl.Scheme()); err != nil {
		return nil, err
	}

	return cluster, nil
}

func (c *controller[S, O]) checkForPause(ctx context.Context, obj O, cluster *clusterv1.Cluster) (bool, error) {
	// Skip check if deleting or if cluster was not found
	if !obj.GetDeletionTimestamp().IsZero() && cluster == nil {
		return false, nil
	}

	isPaused, _, err := paused.EnsurePausedCondition(ctx, c.cl, cluster, obj)
	if err != nil {
		return false, err
	}

	return isPaused, nil
}

func (c *controller[S, O]) createScope(ctx context.Context, obj O, cluster *clusterv1.Cluster) (S, error) {
	newScope := c.rec.NewScope
	if c.newScope != nil {
		newScope = c.newScope
	}
	return newScope(ctx, c.cl, obj, cluster)
}

func (c *controller[S, O]) handleError(recScope S, obj O, res ctrl.Result, err error, preserveReadyCondition bool) (ctrl.Result, error) {
	reason := c.rec.HandleFailureCondition(recScope, err)
	status := metav1.ConditionFalse
	message := err.Error()
	switch {
	// If Reconciler returns ErrStuckReconcile, do not requeue
	case errors.Is(err, ErrStuckReconcile):
		reason = ReadyConditionReasonStuck
		res = ctrl.Result{}
		err = nil
	// If error is a retryable error and the object is not being deleted or the ready condition is not stale, maintain an unknown status
	case util.IsRetryableError(err) && (obj.GetDeletionTimestamp().IsZero() || !reconciler.HasStaleCondition(obj.GetCondition(string(clusterv1.ReadyCondition)), c.timeout())):
		status = metav1.ConditionUnknown
		reason = ReadyConditionReasonReconciling
	}
	if !preserveReadyCondition {
		setReadyCondition(obj, status, reason, message)
	}

	return res, err
}

func (c *controller[S, O]) handleDelete(ctx context.Context, recScope S, obj O, logger logr.Logger) (res ctrl.Result, preserveCond bool, err error) {
	logger.Info("deleting")

	// Override the controller credentials with ones from the object's secret reference when supplied.
	if err = recScope.SetCredentialRefTokenForLinodeClients(ctx); err != nil {
		logger.Error(err, "failed to update Linode client token from credential ref")
		return
	}

	setReadyCondition(obj, metav1.ConditionFalse, "Deleting", fmt.Sprintf("%s is being deleted", c.rec.Name()))

	res, err = c.rec.Delete(ctx, recScope, logger)
	if err != nil {
		// Preserve a specific blocking condition set by this delete attempt.
		cond := obj.GetCondition(string(clusterv1.ReadyCondition))
		preserveCond = cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == clusterv1.NotDeletingReason
		return
	}
	//nolint:staticcheck // Support deprecated Requeue until it is removed
	if res.RequeueAfter > 0 || res.Requeue {
		return
	}

	err = recScope.RemoveCredentialsRefFinalizer(ctx)
	if err != nil {
		logger.Error(err, "failed to remove credentials ref finalizer")
		if obj.GetDeletionTimestamp().Add(c.timeout()).After(time.Now()) {
			logger.Info("re-queuing deletion")
			res = ctrl.Result{RequeueAfter: reconciler.WithJitter(c.rec.RequeueAfter())}
			err = nil
		}
		return
	}

	recScope.RemoveFinalizer()

	return
}

func (c *controller[S, O]) handleApply(ctx context.Context, recScope S, obj O, logger logr.Logger) (ctrl.Result, error) {
	logger.Info("applying")

	// Override the controller credentials with ones from the object's secret reference when supplied.
	if err := recScope.SetCredentialRefTokenForLinodeClients(ctx); err != nil {
		logger.Error(err, "failed to update Linode client token from credential ref")
		return ctrl.Result{}, err
	}

	if err := recScope.AddFinalizer(ctx); err != nil {
		logger.Error(err, "failed to add finalizer")
		return ctrl.Result{}, err
	}

	// Only add the credentials ref finalizer to the secret if the cloud resource is being created.
	if recScope.Action() == cscope.ActionTypeCreate {
		if err := recScope.AddCredentialsRefFinalizer(ctx); err != nil {
			logger.Error(err, "failed to add credentials ref finalizer")
			return ctrl.Result{}, err
		}
	}

	message := fmt.Sprintf("%s is being reconciled", c.rec.Name())
	cond := obj.GetCondition(string(clusterv1.ReadyCondition))
	if cond != nil && cond.Status == metav1.ConditionUnknown && cond.Reason == ReadyConditionReasonReconciling {
		message = cond.Message
	}
	setReadyCondition(obj, metav1.ConditionUnknown, ReadyConditionReasonReconciling, message)

	res, err := c.rec.Apply(ctx, recScope, logger)
	if err != nil {
		if !errors.Is(err, ErrStuckReconcile) && util.IsRetryableError(err) && !reconciler.HasStaleCondition(obj.GetCondition(string(clusterv1.ReadyCondition)), c.timeout()) {
			// Surface retryable errors by the Reconciler-implemented failure handler
			// to allow recording events and updating resource status.
			c.rec.HandleFailureCondition(recScope, err)
			setReadyCondition(obj, metav1.ConditionUnknown, ReadyConditionReasonReconciling, err.Error())
			logger.Info("re-queuing reconciliation")
			return ctrl.Result{RequeueAfter: reconciler.WithJitter(c.rec.RequeueAfter())}, nil
		}
		return res, err
	}
	//nolint:staticcheck // Support deprecated Requeue until it is removed
	if res.RequeueAfter > 0 || res.Requeue {
		return res, nil
	}

	setReadyCondition(obj, metav1.ConditionTrue, ReadyConditionReasonReconciled, fmt.Sprintf("%s is successfully reconciled", c.rec.Name()))

	return ctrl.Result{}, nil
}
