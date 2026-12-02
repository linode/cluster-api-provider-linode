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

package scope

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/client-go/util/retry"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/clients"
)

// FirewallScope defines the basic context for an actuator to operate upon.
type FirewallScope struct {
	Client         clients.K8sClient
	PatchHelper    *patch.Helper
	LinodeClient   clients.LinodeClient
	LinodeFirewall *infrav1alpha2.LinodeFirewall
	Cluster        *clusterv1.Cluster

	ActionType
}

// FirewallScopeParams defines the input parameters used to create a new Scope.
type FirewallScopeParams struct {
	Client         clients.K8sClient
	LinodeFirewall *infrav1alpha2.LinodeFirewall
	Cluster        *clusterv1.Cluster
}

func validateFirewallScopeParams(params FirewallScopeParams) error {
	if params.LinodeFirewall == nil {
		return errors.New("linodeFirewall is required when creating a FirewallScope")
	}

	return nil
}

// NewFirewallScope creates a new Scope from the supplied parameters.
// This is meant to be called for each reconcile iteration.
func NewFirewallScope(ctx context.Context, linodeClientConfig ClientConfig, params FirewallScopeParams) (*FirewallScope, error) {
	if err := validateFirewallScopeParams(params); err != nil {
		return nil, err
	}

	linodeClient, helper, err := initScopeClients(linodeClientConfig, params.LinodeFirewall, params.Client)
	if err != nil {
		return nil, err
	}

	var action ActionType
	switch {
	case !params.LinodeFirewall.ObjectMeta.DeletionTimestamp.IsZero():
		action = ActionTypeDelete
	case params.LinodeFirewall.Spec.FirewallID != nil:
		action = ActionTypeUpdate
	default:
		action = ActionTypeCreate
	}

	return &FirewallScope{
		Client:         params.Client,
		LinodeClient:   linodeClient,
		LinodeFirewall: params.LinodeFirewall,
		PatchHelper:    helper,
		Cluster:        params.Cluster,
		ActionType:     action,
	}, nil
}

// PatchObject persists the machine configuration and status.
func (s *FirewallScope) PatchObject(ctx context.Context) error {
	return s.PatchHelper.Patch(ctx, s.LinodeFirewall)
}

// Close closes the current scope persisting the machine configuration and status.
func (s *FirewallScope) Close(ctx context.Context) error {
	return s.PatchObject(ctx)
}

// AddFinalizer adds a finalizer if not present and immediately patches the
// object to avoid any race conditions.
func (s *FirewallScope) AddFinalizer(ctx context.Context) error {
	if controllerutil.AddFinalizer(s.LinodeFirewall, infrav1alpha2.FirewallFinalizer) {
		return s.Close(ctx)
	}

	return nil
}

// RemoveFinalizer removes the finalizer if present.
func (s *FirewallScope) RemoveFinalizer() {
	controllerutil.RemoveFinalizer(s.LinodeFirewall, infrav1alpha2.FirewallFinalizer)
}

func (s *FirewallScope) AddCredentialsRefFinalizer(ctx context.Context) error {
	if s.LinodeFirewall.Spec.CredentialsRef == nil {
		return nil
	}

	// Retry on conflict to handle the case where the secret is being updated concurrently.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return addCredentialsFinalizer(ctx, s.Client,
			*s.LinodeFirewall.Spec.CredentialsRef, s.LinodeFirewall.GetNamespace(),
			toFinalizer(s.LinodeFirewall))
	})
}

func (s *FirewallScope) RemoveCredentialsRefFinalizer(ctx context.Context) error {
	if s.LinodeFirewall.Spec.CredentialsRef == nil {
		return nil
	}

	// Retry on conflict to handle the case where the secret is being updated concurrently.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		return removeCredentialsFinalizer(ctx, s.Client,
			*s.LinodeFirewall.Spec.CredentialsRef, s.LinodeFirewall.GetNamespace(),
			toFinalizer(s.LinodeFirewall))
	})
}

func (s *FirewallScope) SetCredentialRefTokenForLinodeClients(ctx context.Context) error {
	if s.LinodeFirewall.Spec.CredentialsRef != nil {
		// TODO: This key is hard-coded (for now) to match the externally-managed `manager-credentials` Secret.
		apiToken, err := getCredentialDataFromRef(ctx, s.Client, *s.LinodeFirewall.Spec.CredentialsRef, s.LinodeFirewall.GetNamespace(), "apiToken")
		if err != nil {
			return fmt.Errorf("credentials from secret ref: %w", err)
		}
		s.LinodeClient = s.LinodeClient.SetToken(string(apiToken))
		return nil
	}
	return nil
}

func (s *FirewallScope) Action() ActionType {
	return s.ActionType
}
