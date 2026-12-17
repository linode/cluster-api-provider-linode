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

package v1alpha2

import (
	"context"
	"slices"

	"github.com/linode/linodego/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/clients"
)

// log is for logging in this package.
var linodeobjectstoragebucketlog = logf.Log.WithName("linodeobjectstoragebucket-resource")

const (
	// minLinodeObjectStorageBucketLabelLength is the minimum length for a Linode Object Storage bucket label
	minLinodeObjectStorageBucketLabelLength = 3
	// maxLinodeObjectStorageBucketLabelLength is the maximum length for a Linode Object Storage bucket label
	maxLinodeObjectStorageBucketLabelLength = 63
)

// SetupLinodeObjectStorageBucketWebhookWithManager registers the webhook for LinodeObjectStorageBucket in the manager.
func SetupLinodeObjectStorageBucketWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &infrav1alpha2.LinodeObjectStorageBucket{}).
		WithValidator(&LinodeObjectStorageBucketCustomValidator{Client: mgr.GetClient()}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-infrastructure-cluster-x-k8s-io-v1alpha2-linodeobjectstoragebucket,mutating=false,failurePolicy=fail,sideEffects=None,groups=infrastructure.cluster.x-k8s.io,resources=linodeobjectstoragebuckets,verbs=create;update,versions=v1alpha2,name=validation.linodeobjectstoragebucket.infrastructure.cluster.x-k8s.io,admissionReviewVersions=v1

// LinodeObjectStorageBucketCustomValidator struct is responsible for validating the LinodeObjectStorageBucket resource
type LinodeObjectStorageBucketCustomValidator struct {
	Client client.Client
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type LinodeObjectStorageBucket.
func (v *LinodeObjectStorageBucketCustomValidator) ValidateCreate(ctx context.Context, bucket *infrav1alpha2.LinodeObjectStorageBucket) (admission.Warnings, error) {
	linodeobjectstoragebucketlog.Info("validate create", "name", bucket.Name)
	// Reject invalid names before building a client or making any Linode API calls.
	if err := validateLabelLength(bucket.GetName(), minLinodeObjectStorageBucketLabelLength, maxLinodeObjectStorageBucketLabelLength, field.NewPath("metadata").Child("name")); err != nil {
		return nil, apierrors.NewInvalid(
			schema.GroupKind{Group: infrav1alpha2.GroupVersion.Group, Kind: "LinodeObjectStorageBucket"},
			bucket.Name, field.ErrorList{err})
	}

	skipAPIValidation, linodeClient, err := setupClientWithCredentials(ctx, v.Client, bucket.Spec.CredentialsRef,
		bucket.Name, bucket.GetNamespace(), linodemachinelog, !useAPIURLFromEndpoint)
	if err != nil {
		return admission.Warnings{}, err
	}

	var errs field.ErrorList
	if err := v.validateLinodeObjectStorageBucketSpec(ctx, bucket, linodeClient, skipAPIValidation); err != nil {
		errs = slices.Concat(errs, err)
	}

	if len(errs) == 0 {
		return nil, nil
	}
	return nil, apierrors.NewInvalid(
		schema.GroupKind{Group: infrav1alpha2.GroupVersion.Group, Kind: "LinodeObjectStorageBucket"},
		bucket.Name, errs)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type LinodeObjectStorageBucket.
func (v *LinodeObjectStorageBucketCustomValidator) ValidateUpdate(_ context.Context, _, newBucket *infrav1alpha2.LinodeObjectStorageBucket) (admission.Warnings, error) {
	linodeobjectstoragebucketlog.Info("validate update", "name", newBucket.Name)

	return nil, nil
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type LinodeObjectStorageBucket.
func (v *LinodeObjectStorageBucketCustomValidator) ValidateDelete(_ context.Context, bucket *infrav1alpha2.LinodeObjectStorageBucket) (admission.Warnings, error) {
	linodeobjectstoragebucketlog.Info("validate delete", "name", bucket.Name)

	// No validation needed for deletion
	return nil, nil
}

func (v *LinodeObjectStorageBucketCustomValidator) validateLinodeObjectStorageBucketSpec(ctx context.Context, bucket *infrav1alpha2.LinodeObjectStorageBucket, linodeClient clients.LinodeClient, skipAPIValidation bool) field.ErrorList {
	var errs field.ErrorList
	if skipAPIValidation {
		return errs
	}
	if err := validateRegion(ctx, linodeClient, bucket.Spec.Region, field.NewPath("spec").Child("region"), linodego.CapabilityObjectStorage); err != nil {
		errs = append(errs, err)
	}

	if len(errs) == 0 {
		return nil
	}
	return errs
}
