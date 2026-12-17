/*
Copyright 2024.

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
	"fmt"
	"slices"

	"github.com/linode/linodego/v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/clients"
)

var linodemachinelog = logf.Log.WithName("linodemachine-resource")

const (
	// minLinodeMachineLabelLength is the minimum length for a LinodeMachine name
	minLinodeMachineLabelLength = 3
	// maxLinodeMachineLabelLength is the maximum length for a Linode instance label
	maxLinodeMachineLabelLength = 64
)

type linodeMachineValidator struct {
	Client client.Client
}

// SetupLinodeMachineWebhookWithManager registers the webhook for LinodeMachine in the manager.
func SetupLinodeMachineWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &infrav1alpha2.LinodeMachine{}).
		WithValidator(&linodeMachineValidator{Client: mgr.GetClient()}).
		Complete()
}

// +kubebuilder:webhook:path=/validate-infrastructure-cluster-x-k8s-io-v1alpha2-linodemachine,mutating=false,failurePolicy=fail,sideEffects=None,groups=infrastructure.cluster.x-k8s.io,resources=linodemachines,verbs=create,versions=v1alpha2,name=validation.linodemachine.infrastructure.cluster.x-k8s.io,admissionReviewVersions=v1

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (r *linodeMachineValidator) ValidateCreate(ctx context.Context, machine *infrav1alpha2.LinodeMachine) (admission.Warnings, error) {
	spec := machine.Spec
	linodemachinelog.Info("validate create", "name", machine.Name)

	// Reject invalid names before building a client or making any Linode API calls,
	// so a bad naming template can't cause a retry storm against the API.
	if err := validateLabelLength(machine.GetName(), minLinodeMachineLabelLength, maxLinodeMachineLabelLength, field.NewPath("metadata").Child("name")); err != nil {
		return nil, apierrors.NewInvalid(
			schema.GroupKind{Group: infrav1alpha2.GroupVersion.Group, Kind: "LinodeMachine"},
			machine.Name, field.ErrorList{err})
	}

	skipAPIValidation, linodeClient, err := setupClientWithCredentials(ctx, r.Client, spec.CredentialsRef,
		machine.Name, machine.GetNamespace(), linodemachinelog, useAPIURLFromEndpoint)
	if err != nil {
		return admission.Warnings{}, err
	}

	var errs field.ErrorList
	if err := r.validateLinodeMachineSpec(ctx, linodeClient, spec, skipAPIValidation); err != nil {
		errs = slices.Concat(errs, err)
	}

	if len(errs) == 0 {
		return nil, nil
	}
	return nil, apierrors.NewInvalid(
		schema.GroupKind{Group: infrav1alpha2.GroupVersion.Group, Kind: "LinodeMachine"},
		machine.Name, errs)
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (r *linodeMachineValidator) ValidateUpdate(_ context.Context, _, newMachine *infrav1alpha2.LinodeMachine) (admission.Warnings, error) {
	linodemachinelog.Info("validate update", "name", newMachine.Name)

	// TODO(user): fill in your validation logic upon object update.
	return nil, nil
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (r *linodeMachineValidator) ValidateDelete(_ context.Context, machine *infrav1alpha2.LinodeMachine) (admission.Warnings, error) {
	linodemachinelog.Info("validate delete", "name", machine.Name)

	// TODO(user): fill in your validation logic upon object deletion.
	return nil, nil
}

func (r *linodeMachineValidator) validateLinodeMachineSpec(ctx context.Context, linodeclient clients.LinodeClient, spec infrav1alpha2.LinodeMachineSpec, skipAPIValidation bool) field.ErrorList {
	var errs field.ErrorList

	// Validate local fields first before making any API calls for validation
	if spec.VPCID != nil && spec.VPCRef != nil {
		errs = append(errs, &field.Error{
			Field:  "spec.vpcID/spec.vpcRef",
			Type:   field.ErrorTypeInvalid,
			Detail: "Cannot specify both VPCID and VPCRef",
		})
	}

	if spec.LinodeInterfaces != nil {
		if ifaceErrs := r.validateLinodeInterfaces(spec); ifaceErrs != nil {
			errs = append(errs, ifaceErrs...)
		}
	}

	if spec.FirewallID != 0 && spec.FirewallRef != nil {
		errs = append(errs, &field.Error{
			Field:  "spec.firewallID/spec.firewallRef",
			Type:   field.ErrorTypeInvalid,
			Detail: "Cannot specify both FirewallID and FirewallRef",
		})
	}

	if !skipAPIValidation { //nolint:nestif // too simple for switch
		if spec.LinodeInterfaces != nil {
			if err := validateRegion(ctx, linodeclient, spec.Region, field.NewPath("spec").Child("region"), linodego.CapabilityLinodeInterfaces); err != nil {
				errs = append(errs, err)
			}
		} else {
			if err := validateRegion(ctx, linodeclient, spec.Region, field.NewPath("spec").Child("region")); err != nil {
				errs = append(errs, err)
			}
		}

		plan, err := validateLinodeType(ctx, linodeclient, spec.Type, field.NewPath("spec").Child("type"))
		if err != nil {
			errs = append(errs, err)
		}
		if err := r.validateLinodeMachineDisks(plan, spec); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) == 0 {
		return nil
	}
	return errs
}

func (r *linodeMachineValidator) validateLinodeInterfaces(spec infrav1alpha2.LinodeMachineSpec) field.ErrorList {
	var errs field.ErrorList

	if spec.Interfaces != nil {
		errs = append(errs, &field.Error{
			Field:  "spec.linodeInterfaces/spec.interfaces",
			Type:   field.ErrorTypeInvalid,
			Detail: "Cannot specify both LinodeInterfaces and Interfaces",
		})
	}

	if spec.PrivateIP != nil && *spec.PrivateIP {
		errs = append(errs, &field.Error{
			Field:  "spec.linodeInterfaces/spec.privateIP",
			Type:   field.ErrorTypeInvalid,
			Detail: "Linode Interfaces do not support private IPs",
		})
	}

	if len(errs) == 0 {
		return nil
	}
	return errs
}

func (r *linodeMachineValidator) validateLinodeMachineDisks(plan *linodego.LinodeType, spec infrav1alpha2.LinodeMachineSpec) *field.Error {
	// The Linode plan information is required to perform disk validation
	if plan == nil {
		return nil
	}

	var (
		// The Linode API represents storage sizes in megabytes (MB)
		// https://www.linode.com/docs/api/linode-types/#type-view
		planSize   = resource.MustParse(fmt.Sprintf("%d%s", plan.Disk, "M"))
		remainSize = &resource.Quantity{}
	)
	planSize.DeepCopyInto(remainSize)

	if err := validateDisk(spec.OSDisk, field.NewPath("spec").Child("osDisk"), remainSize, &planSize); err != nil {
		return err
	}
	if err := validateDataDisks(spec.DataDisks, field.NewPath("spec").Child("dataDisks"), remainSize, &planSize); err != nil {
		return err
	}

	return nil
}

func validateDataDisks(disks *infrav1alpha2.InstanceDisks, path *field.Path, remainSize, planSize *resource.Quantity) *field.Error {
	if disks == nil {
		return nil
	}
	if err := validateDisk(disks.SDB, path.Child("SDB"), remainSize, planSize); err != nil {
		return err
	}
	if err := validateDisk(disks.SDC, path.Child("SDC"), remainSize, planSize); err != nil {
		return err
	}
	if err := validateDisk(disks.SDD, path.Child("SDD"), remainSize, planSize); err != nil {
		return err
	}
	if err := validateDisk(disks.SDE, path.Child("SDE"), remainSize, planSize); err != nil {
		return err
	}
	if err := validateDisk(disks.SDF, path.Child("SDF"), remainSize, planSize); err != nil {
		return err
	}
	if err := validateDisk(disks.SDG, path.Child("SDG"), remainSize, planSize); err != nil {
		return err
	}
	if err := validateDisk(disks.SDH, path.Child("SDH"), remainSize, planSize); err != nil {
		return err
	}

	return nil
}

func validateDisk(disk *infrav1alpha2.InstanceDisk, path *field.Path, remainSize, planSize *resource.Quantity) *field.Error {
	if disk == nil {
		return nil
	}

	if disk.Size.Sign() < 1 {
		return field.Invalid(path, disk.Size.String(), "invalid size")
	}
	if remainSize.Cmp(disk.Size) == -1 {
		return field.Invalid(path, disk.Size.String(), fmt.Sprintf("sum disk sizes exceeds plan storage: %s", planSize.String()))
	}

	// Decrement the remaining amount of space available
	remainSize.Sub(disk.Size)
	return nil
}
