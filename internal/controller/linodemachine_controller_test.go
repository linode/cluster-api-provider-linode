// /*
// Copyright 2023 Akamai Technologies, Inc.

// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at

//     http://www.apache.org/licenses/LICENSE-2.0

// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
// */

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	"github.com/linode/linodego/v3"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/cloud/scope"
	"github.com/linode/cluster-api-provider-linode/mock"
	"github.com/linode/cluster-api-provider-linode/util"
	rutil "github.com/linode/cluster-api-provider-linode/util/reconciler"
	"github.com/linode/cluster-api-provider-linode/util/reconciler/common"

	. "github.com/linode/cluster-api-provider-linode/mock/mocktest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const nanodePlan = "g6-nanode-1"

var _ = Describe("create", Label("machine", "create"), func() {
	var machine clusterv1.Machine
	var linodeMachine infrav1alpha2.LinodeMachine
	var secret corev1.Secret
	var reconciler *LinodeMachineReconciler

	var mockCtrl *gomock.Controller
	var testLogs *bytes.Buffer
	var logger logr.Logger

	cluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mock",
			Namespace: defaultNamespace,
		},
	}

	linodeCluster := infrav1alpha2.LinodeCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mock",
			Namespace: defaultNamespace,
		},
		Spec: infrav1alpha2.LinodeClusterSpec{
			ControlPlaneEndpoint: clusterv1.APIEndpoint{
				Port: 6443,
			},
			Region: "us-east",
			Network: infrav1alpha2.NetworkSpec{
				NodeBalancerID:                new(1),
				ApiserverNodeBalancerConfigID: new(2),
			},
		},
	}

	recorder := events.NewFakeRecorder(10)

	BeforeEach(func(ctx SpecContext) {
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret",
				Namespace: defaultNamespace,
			},
			Data: map[string][]byte{
				"value": []byte("userdata"),
			},
		}
		Expect(k8sClient.Create(ctx, &secret)).To(Succeed())

		machine = clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: defaultNamespace,
				Labels:    make(map[string]string),
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("bootstrap-secret"),
				},
			},
		}
		linodeMachine = infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				Region:         "us-east",
				Type:           nanodePlan,
				Image:          rutil.DefaultMachineControllerLinodeImage,
				DiskEncryption: string(linodego.InstanceDiskEncryptionEnabled),
			},
		}
		reconciler = &LinodeMachineReconciler{
			Recorder: recorder,
		}
		mockCtrl = gomock.NewController(GinkgoT())
		testLogs = &bytes.Buffer{}
		logger = zap.New(
			zap.WriteTo(GinkgoWriter),
			zap.WriteTo(testLogs),
			zap.UseDevMode(true),
		)
	})

	AfterEach(func(ctx SpecContext) {
		Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())

		mockCtrl.Finish()
		for len(recorder.Events) > 0 {
			<-recorder.Events
		}
	})

	Context("create machine with firewall", func() {
		It("firewall is not yet present", func(ctx SpecContext) {
			linodeMachine.Spec.FirewallRef = &corev1.ObjectReference{Name: "fwnone", Namespace: defaultNamespace, Kind: "LinodeFirewall", APIVersion: "infrastructure.cluster.x-k8s.io/v1alpha2"}
			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}
			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(linodeMachine.GetCondition(ConditionPreflightLinodeFirewallReady).Status).To(Equal(metav1.ConditionFalse))
		})

		It("firewall present but status is not yet ready", func(ctx SpecContext) {
			linodeFirewall := &infrav1alpha2.LinodeFirewall{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fw1",
					Namespace: defaultNamespace,
				},
				Spec: infrav1alpha2.LinodeFirewallSpec{
					Enabled:    false,
					FirewallID: new(1),
				},
			}
			Expect(k8sClient.Create(ctx, linodeFirewall)).To(Succeed())
			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			linodeMachine.Spec.FirewallRef = &corev1.ObjectReference{Name: "fw1"}
			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}
			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(linodeMachine.GetCondition(ConditionPreflightLinodeFirewallReady).Status).To(Equal(metav1.ConditionFalse))
		})

		It("firewall present and status is ready", func(ctx SpecContext) {
			linodeFirewall := &infrav1alpha2.LinodeFirewall{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "fw2",
					Namespace: defaultNamespace,
				},
				Spec: infrav1alpha2.LinodeFirewallSpec{
					Enabled:    false,
					FirewallID: new(1),
				},
			}
			Expect(k8sClient.Create(ctx, linodeFirewall)).To(Succeed())
			linodeFirewall.Status.Ready = true
			Expect(k8sClient.Status().Update(ctx, linodeFirewall)).To(Succeed())
			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			getRegion := mockLinodeClient.EXPECT().
				GetRegion(ctx, gomock.Any()).
				Return(&linodego.Region{Capabilities: []string{string(linodego.CapabilityMetadata), string(linodego.CapabilityDiskEncryption)}}, nil)
			getImage := mockLinodeClient.EXPECT().
				GetImage(ctx, gomock.Any()).
				After(getRegion).
				Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
			mockLinodeClient.EXPECT().
				CreateInstance(ctx, gomock.Any()).
				After(getImage).
				Return(&linodego.Instance{
					ID:     123,
					IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
					IPv6:   "fd00::",
					Status: linodego.InstanceOffline,
				}, nil)
			createInst := mockLinodeClient.EXPECT().
				OnAfterResponse(gomock.Any()).
				Return()
			listInstConfs := mockLinodeClient.EXPECT().
				ListInstanceConfigs(ctx, 123, gomock.Any()).
				After(createInst).
				Return([]linodego.InstanceConfig{{
					ID: 1,
				}}, nil)
			mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
				Helpers: &linodego.InstanceConfigHelpers{Network: true},
			}).
				After(listInstConfs).
				Return(nil, nil)
			bootInst := mockLinodeClient.EXPECT().
				BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
				After(createInst).
				Return(nil)
			mockLinodeClient.EXPECT().
				GetInstanceIPAddresses(ctx, 123).
				After(bootInst).
				Return(&linodego.InstanceIPAddressResponse{
					IPv4: &linodego.InstanceIPv4Response{
						Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
						Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
					},
					IPv6: &linodego.InstanceIPv6Response{
						SLAAC: &linodego.InstanceIP{
							Address: "fd00::",
						},
					},
				}, nil)
			linodeMachine.Spec.FirewallRef = &corev1.ObjectReference{Name: "fw2", Namespace: defaultNamespace, Kind: "LinodeFirewall", APIVersion: "infrastructure.cluster.x-k8s.io/v1alpha2"}
			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}
			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(linodeMachine.GetCondition(ConditionPreflightLinodeFirewallReady).Status).To(Equal(metav1.ConditionTrue))
		})
	})

	Context("create machine with vpc", func() {
		It("vpc is not yet present", func(ctx SpecContext) {
			linodeMachine.Spec.VPCRef = &corev1.ObjectReference{
				Name:       "vpcnone",
				Namespace:  defaultNamespace,
				Kind:       "LinodeVPC",
				APIVersion: "infrastructure.cluster.x-k8s.io/v1alpha2",
			}
			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}
			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady).Status).To(Equal(metav1.ConditionFalse))
		})

		It("vpc present but status is not yet ready", func(ctx SpecContext) {
			linodeVPC := &infrav1alpha2.LinodeVPC{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vpc1",
					Namespace: defaultNamespace,
				},
				Spec: infrav1alpha2.LinodeVPCSpec{
					Region: "us-ord",
					VPCID:  new(1),
				},
				Status: infrav1alpha2.LinodeVPCStatus{
					Ready: false,
				},
			}
			Expect(k8sClient.Create(ctx, linodeVPC)).To(Succeed())

			linodeMachine.Spec.VPCRef = &corev1.ObjectReference{
				Name:       "vpc1",
				Namespace:  defaultNamespace,
				Kind:       "LinodeVPC",
				APIVersion: "infrastructure.cluster.x-k8s.io/v1alpha2",
			}

			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}
			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			result, err := reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
			Expect(result.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
			Expect(linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady).Status).To(Equal(metav1.ConditionFalse))

			Expect(k8sClient.Delete(ctx, linodeVPC)).To(Succeed())
		})

		It("vpc is ready and machine creation succeeds", func(ctx SpecContext) {
			linodeVPC := &infrav1alpha2.LinodeVPC{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "vpc2",
					Namespace: defaultNamespace,
				},
				Spec: infrav1alpha2.LinodeVPCSpec{
					VPCID:  new(1),
					Region: "us-ord",
					Subnets: []infrav1alpha2.VPCSubnetCreateOptions{
						{
							SubnetID: 1,
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, linodeVPC)).To(Succeed())
			linodeVPC.Status.Ready = true
			Expect(k8sClient.Status().Update(ctx, linodeVPC)).To(Succeed())

			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			getRegion := mockLinodeClient.EXPECT().
				GetRegion(ctx, gomock.Any()).
				Return(&linodego.Region{Capabilities: []string{string(linodego.CapabilityMetadata), string(linodego.CapabilityDiskEncryption)}}, nil)
			getImage := mockLinodeClient.EXPECT().
				GetImage(ctx, gomock.Any()).
				After(getRegion).
				Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
			mockLinodeClient.EXPECT().
				CreateInstance(ctx, gomock.Any()).
				After(getImage).
				Return(&linodego.Instance{
					ID:     123,
					IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
					IPv6:   "fd00::",
					Status: linodego.InstanceOffline,
				}, nil)
			createInst := mockLinodeClient.EXPECT().
				OnAfterResponse(gomock.Any()).
				Return()
			listInstConfs := mockLinodeClient.EXPECT().
				ListInstanceConfigs(ctx, 123, gomock.Any()).
				After(createInst).
				Return([]linodego.InstanceConfig{{
					ID: 1,
				}}, nil)
			mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
				Helpers: &linodego.InstanceConfigHelpers{Network: true},
			}).
				After(listInstConfs).
				Return(nil, nil)
			bootInst := mockLinodeClient.EXPECT().
				BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
				After(createInst).
				Return(nil)
			mockLinodeClient.EXPECT().
				GetInstanceIPAddresses(ctx, 123).
				After(bootInst).
				Return(&linodego.InstanceIPAddressResponse{
					IPv4: &linodego.InstanceIPv4Response{
						Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
						Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
					},
					IPv6: &linodego.InstanceIPv6Response{
						SLAAC: &linodego.InstanceIP{
							Address: "fd00::",
						},
					},
				}, nil)

			linodeMachine.Spec.VPCRef = &corev1.ObjectReference{
				Name:       "vpc2",
				Namespace:  defaultNamespace,
				Kind:       "LinodeVPC",
				APIVersion: "infrastructure.cluster.x-k8s.io/v1alpha2",
			}

			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}
			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady).Status).To(Equal(metav1.ConditionTrue))

			Expect(k8sClient.Delete(ctx, linodeVPC)).To(Succeed())
		})
	})

	It("creates a worker instance", func(ctx SpecContext) {
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		getRegion := mockLinodeClient.EXPECT().
			GetRegion(ctx, gomock.Any()).
			Return(&linodego.Region{Capabilities: []string{string(linodego.CapabilityMetadata), string(linodego.CapabilityDiskEncryption)}}, nil)
		getImage := mockLinodeClient.EXPECT().
			GetImage(ctx, gomock.Any()).
			After(getRegion).
			Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
		createInst := mockLinodeClient.EXPECT().
			CreateInstance(ctx, gomock.Any()).
			After(getImage).
			Return(&linodego.Instance{
				ID:     123,
				IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
				IPv6:   "fd00::",
				Status: linodego.InstanceOffline,
			}, nil)
		mockLinodeClient.EXPECT().
			OnAfterResponse(gomock.Any()).
			Return()
		listInstConfs := mockLinodeClient.EXPECT().
			ListInstanceConfigs(ctx, 123, gomock.Any()).
			After(createInst).
			Return([]linodego.InstanceConfig{{
				ID: 1,
			}}, nil)
		mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
			Helpers: &linodego.InstanceConfigHelpers{Network: true},
		}).
			After(listInstConfs).
			Return(nil, nil)
		bootInst := mockLinodeClient.EXPECT().
			BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
			After(createInst).
			Return(nil)
		mockLinodeClient.EXPECT().
			GetInstanceIPAddresses(ctx, 123).
			After(bootInst).
			Return(&linodego.InstanceIPAddressResponse{
				IPv4: &linodego.InstanceIPv4Response{
					Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
					Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
				},
				IPv6: &linodego.InstanceIPv6Response{
					SLAAC: &linodego.InstanceIP{
						Address: "fd00::",
					},
				},
			}, nil)

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
		Expect(err).NotTo(HaveOccurred())
		_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
		Expect(err).NotTo(HaveOccurred())

		Expect(linodeMachine.GetCondition(ConditionPreflightMetadataSupportConfigured).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightBootTriggered).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightReady).Status).To(Equal(metav1.ConditionTrue))

		Expect(*linodeMachine.Status.InstanceState).To(Equal(linodego.InstanceOffline))
		Expect(*linodeMachine.Spec.ProviderID).To(Equal("linode://123"))
		Expect(linodeMachine.Status.Addresses).To(Equal([]clusterv1.MachineAddress{
			{Type: clusterv1.MachineExternalIP, Address: "172.0.0.2"},
			{Type: clusterv1.MachineExternalIP, Address: "fd00::"},
			{Type: clusterv1.MachineInternalIP, Address: "192.168.0.2"},
		}))

		Expect(testLogs.String()).To(ContainSubstring("creating machine"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to list Linode machine instance"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Linode instance already exists"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to create Linode machine InstanceCreateOptions"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to create Linode machine instance"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to boot instance"))
		Expect(testLogs.String()).NotTo(ContainSubstring("multiple instances found"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to add instance to Node Balancer backend"))
	})

	It("adopts a worker instance which already exists", func(ctx SpecContext) {
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		getRegion := mockLinodeClient.EXPECT().
			GetRegion(ctx, gomock.Any()).
			Return(&linodego.Region{Capabilities: []string{string(linodego.CapabilityMetadata), string(linodego.CapabilityDiskEncryption)}}, nil)
		getImage := mockLinodeClient.EXPECT().
			GetImage(ctx, gomock.Any()).
			After(getRegion).
			Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
		createInst := mockLinodeClient.EXPECT().
			CreateInstance(ctx, gomock.Any()).
			After(getImage).
			Return(nil, &linodego.Error{Code: http.StatusBadRequest, Message: "[400] [label] Label must be unique among your linodes"})
		listInst := mockLinodeClient.EXPECT().
			ListInstances(ctx, gomock.Any()).
			After(createInst).
			Return([]linodego.Instance{{
				ID:     123,
				IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
				IPv6:   "fd00::",
				Status: linodego.InstanceOffline,
			}}, nil)
		mockLinodeClient.EXPECT().
			OnAfterResponse(gomock.Any()).
			Return()
		listInstConfs := mockLinodeClient.EXPECT().
			ListInstanceConfigs(ctx, 123, gomock.Any()).
			After(createInst).
			Return([]linodego.InstanceConfig{{
				ID: 1,
			}}, nil)
		mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
			Helpers: &linodego.InstanceConfigHelpers{Network: true},
		}).
			After(listInstConfs).
			Return(nil, nil)
		bootInst := mockLinodeClient.EXPECT().
			BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
			After(listInst).
			Return(nil)
		mockLinodeClient.EXPECT().
			GetInstanceIPAddresses(ctx, 123).
			After(bootInst).
			Return(&linodego.InstanceIPAddressResponse{
				IPv4: &linodego.InstanceIPv4Response{
					Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
					Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
				},
				IPv6: &linodego.InstanceIPv6Response{
					SLAAC: &linodego.InstanceIP{
						Address: "fd00::",
					},
				},
			}, nil)

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
		Expect(err).NotTo(HaveOccurred())
		_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
		Expect(err).NotTo(HaveOccurred())

		Expect(linodeMachine.GetCondition(ConditionPreflightMetadataSupportConfigured).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightBootTriggered).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightReady).Status).To(Equal(metav1.ConditionTrue))

		Expect(*linodeMachine.Status.InstanceState).To(Equal(linodego.InstanceOffline))
		Expect(*linodeMachine.Spec.ProviderID).To(Equal("linode://123"))
		Expect(linodeMachine.Status.Addresses).To(Equal([]clusterv1.MachineAddress{
			{Type: clusterv1.MachineExternalIP, Address: "172.0.0.2"},
			{Type: clusterv1.MachineExternalIP, Address: "fd00::"},
			{Type: clusterv1.MachineInternalIP, Address: "192.168.0.2"},
		}))

		Expect(testLogs.String()).To(ContainSubstring("creating machine"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to list Linode machine instance"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Linode instance already exists"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to create Linode machine InstanceCreateOptions"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to create Linode machine instance"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to boot instance"))
		Expect(testLogs.String()).NotTo(ContainSubstring("multiple instances found"))
		Expect(testLogs.String()).NotTo(ContainSubstring("Failed to add instance to Node Balancer backend"))
	})

	Context("fails when a preflight condition is stale", func() {
		It("can't create an instance in time", func(ctx SpecContext) {
			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			getRegion := mockLinodeClient.EXPECT().
				GetRegion(ctx, gomock.Any()).
				Return(&linodego.Region{Capabilities: []string{string(linodego.CapabilityMetadata), string(linodego.CapabilityDiskEncryption)}}, nil)
			getImage := mockLinodeClient.EXPECT().
				GetImage(ctx, gomock.Any()).
				After(getRegion).
				Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
			mockLinodeClient.EXPECT().
				CreateInstance(ctx, gomock.Any()).
				After(getImage).
				DoAndReturn(func(_, _ any) (*linodego.Instance, error) {
					time.Sleep(time.Microsecond)
					return nil, linodego.NewError(linodego.Error{Code: http.StatusRequestTimeout, Message: "time is up"})
				})
			mockLinodeClient.EXPECT().
				OnAfterResponse(gomock.Any()).
				Return()

			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}

			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			reconciler.ReconcileTimeout = time.Nanosecond

			res, err := reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
			Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
			Expect(err).NotTo(HaveOccurred())

			Expect(linodeMachine.GetCondition(ConditionPreflightMetadataSupportConfigured).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionFalse))
			condition := linodeMachine.GetCondition(ConditionPreflightCreated)
			Expect(condition).ToNot(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(util.CreateError))
			Expect(condition.Message).To(ContainSubstring("time is up"))
		})
	})

	Context("classified instance-create failures", func() {
		var capacityErr error = &linodego.Error{Code: http.StatusForbidden, Message: "The Linode plan you chose is not currently available in the selected region."}
		accountErr := &linodego.Error{Code: http.StatusBadRequest, Message: "You've reached a limit for the number of active services on your account."}
		var unknownErr error = &linodego.Error{Code: http.StatusBadRequest, Message: "Disk encryption is not available."}
		serverErr := &linodego.Error{Code: http.StatusServiceUnavailable, Message: "Service unavailable"}
		var mScope *scope.MachineScope
		var mockLinodeClient *mock.MockLinodeClient

		BeforeEach(func() {
			mockLinodeClient = mock.NewMockLinodeClient(mockCtrl)
			mScope = &scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}
			linodeMachine.SetCondition(metav1.Condition{
				Type:   ConditionPreflightMetadataSupportConfigured,
				Status: metav1.ConditionTrue,
				Reason: "LinodeMetadataSupportConfigured",
			})
		})

		expectCreate := func(ctx context.Context, instance *linodego.Instance, createErr error) {
			mockLinodeClient.EXPECT().OnAfterResponse(gomock.Any())
			mockLinodeClient.EXPECT().CreateInstance(ctx, gomock.Any()).Return(instance, createErr)
		}
		expectFailure := func(conditionType, reason, message string) {
			condition := linodeMachine.GetCondition(conditionType)
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(reason))
			Expect(condition.Message).To(Equal(message))
		}
		failCreate := func(ctx context.Context, createErr error) ctrl.Result {
			expectCreate(ctx, nil, createErr)
			ready := linodeMachine.GetCondition(clusterv1.ReadyCondition).DeepCopy()
			res, err := reconciler.reconcilePreflightCreate(ctx, logger, mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition)).To(Equal(ready))
			return res
		}
		expectRetry := func(res ctrl.Result, delay time.Duration) {
			if delay == rutil.DefaultMachineControllerRetryDelay {
				Expect(res.RequeueAfter).To(BeNumerically(">=", delay))
				Expect(res.RequeueAfter).To(BeNumerically("<=", delay+time.Duration(float64(delay)*rutil.RetryJitterFraction)))
			} else {
				Expect(res).To(Equal(ctrl.Result{RequeueAfter: delay}))
			}
		}
		// Classified failures can recover, so they requeue with the jittered default retry delay.
		failClassified := func(ctx context.Context, createErr error) {
			expectRetry(failCreate(ctx, createErr), rutil.DefaultMachineControllerRetryDelay)
		}
		persistMachine := func(ctx context.Context) {
			status := linodeMachine.Status
			linodeMachine.Name = ""
			linodeMachine.GenerateName = "classified-create-"
			linodeMachine.UID = ""
			Expect(k8sClient.Create(ctx, &linodeMachine)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeMachine), &linodeMachine)).To(Succeed())
				linodeMachine.Finalizers = nil
				Expect(k8sClient.Update(ctx, &linodeMachine)).To(Succeed())
				Expect(k8sClient.Delete(ctx, &linodeMachine)).To(Succeed())
			})
			linodeMachine.Status = status
			Expect(k8sClient.Status().Update(ctx, &linodeMachine)).To(Succeed())
			var err error
			mScope.PatchHelper, err = patch.NewHelper(&linodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
		}

		DescribeTable("classifies only recognized create errors and requeues them", func(ctx SpecContext, createErr error, reason string) {
			failClassified(ctx, createErr)
			expectFailure(ConditionPreflightCreated, reason, createErr.Error())
			Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition)).To(BeNil())
			Expect(linodeMachine.Spec.ProviderID).To(BeNil())
			Expect(linodeMachine.Status.FailureReason).To(BeNil())
			Expect(linodeMachine.Status.FailureMessage).To(BeNil())
		},
			Entry("capacity", capacityErr, InsufficientCapacity),
			Entry("account limit", accountErr, AccountLimitReached),
			Entry("wrapped capacity", fmt.Errorf("create instance: %w", capacityErr), InsufficientCapacity),
		)

		DescribeTable("keeps first-error diagnostics", func(ctx SpecContext, createErr error, delay time.Duration) {
			expectRetry(failCreate(ctx, createErr), delay)
			condition := linodeMachine.GetCondition(ConditionPreflightCreated)
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(util.CreateError))
			Expect(condition.Message).To(Equal(createErr.Error()))
			Expect(condition.LastTransitionTime.IsZero()).To(BeFalse())
			Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition)).To(BeNil())
		},
			Entry("unknown 400", unknownErr, time.Duration(0)),
			Entry("first 503", serverErr, rutil.DefaultMachineControllerRetryDelay),
			Entry("raw deadline", context.DeadlineExceeded, rutil.DefaultMachineControllerRetryDelay),
			Entry("decoding", &json.SyntaxError{Offset: 1}, time.Duration(0)),
		)

		DescribeTable("preserves classified conditions across excluded errors", func(ctx SpecContext, createErr error, delay time.Duration) {
			failClassified(ctx, capacityErr)
			before := linodeMachine.DeepCopy().Status.Conditions
			expectRetry(failCreate(ctx, createErr), delay)
			Expect(linodeMachine.Status.Conditions).To(Equal(before))
		},
			Entry("408", &linodego.Error{Code: http.StatusRequestTimeout}, rutil.DefaultMachineControllerRetryDelay),
			Entry("503", serverErr, rutil.DefaultMachineControllerRetryDelay),
			Entry("429", &linodego.Error{Code: http.StatusTooManyRequests}, rutil.DefaultLinodeTooManyRequestsErrorRetryDelay),
			Entry("SDK ErrorFromError", linodego.NewError(context.DeadlineExceeded), rutil.DefaultMachineControllerRetryDelay),
			Entry("501", &linodego.Error{Code: http.StatusNotImplemented}, time.Duration(0)),
			Entry("507", &linodego.Error{Code: http.StatusInsufficientStorage}, time.Duration(0)),
			Entry("SDK code 0", &linodego.Error{Code: 0}, time.Duration(0)),
			Entry("SDK code 1", &linodego.Error{Code: 1}, time.Duration(0)),
			Entry("SDK code 3", &linodego.Error{Code: 3}, time.Duration(0)),
			Entry("raw deadline", context.DeadlineExceeded, rutil.DefaultMachineControllerRetryDelay),
			Entry("wrapped deadline", fmt.Errorf("request: %w", context.DeadlineExceeded), rutil.DefaultMachineControllerRetryDelay),
			Entry("DNS", &net.DNSError{Err: "no such host", Name: "api.example.invalid"}, time.Duration(0)),
			Entry("connection", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, time.Duration(0)),
			Entry("decoding", &json.SyntaxError{Offset: 1}, time.Duration(0)),
			Entry("unexpected EOF", io.ErrUnexpectedEOF, rutil.DefaultMachineControllerRetryDelay),
		)

		DescribeTable("keeps preflight diagnostics independent of Ready", func(ctx SpecContext, conditionType string) {
			failClassified(ctx, accountErr)
			linodeMachine.SetCondition(metav1.Condition{
				Type: clusterv1.ReadyCondition, Status: metav1.ConditionFalse, Reason: AccountLimitReached, Message: accountErr.Error(),
			})
			linodeMachine.DeleteCondition(conditionType)
			expectRetry(failCreate(ctx, serverErr), rutil.DefaultMachineControllerRetryDelay)
			if conditionType == ConditionPreflightCreated {
				expectFailure(ConditionPreflightCreated, util.CreateError, serverErr.Error())
			} else {
				expectFailure(ConditionPreflightCreated, AccountLimitReached, accountErr.Error())
			}
		},
			Entry("only Ready", ConditionPreflightCreated),
			Entry("only PreflightCreated", clusterv1.ReadyCondition),
		)

		DescribeTable("replaces a previous failure with the latest recognized reason", func(ctx SpecContext, firstErr, nextErr error, reason string) {
			failCreate(ctx, firstErr)
			failClassified(ctx, nextErr)
			expectFailure(ConditionPreflightCreated, reason, nextErr.Error())
		},
			Entry("generic to capacity", serverErr, capacityErr, InsufficientCapacity),
			Entry("capacity to account limit", capacityErr, accountErr, AccountLimitReached),
		)

		DescribeTable("updates only preflight on an unrecognized API 4xx", func(ctx SpecContext, createErr error) {
			failClassified(ctx, capacityErr)
			linodeMachine.SetCondition(metav1.Condition{
				Type: clusterv1.ReadyCondition, Status: metav1.ConditionFalse, Reason: InsufficientCapacity, Message: capacityErr.Error(),
			})
			Expect(failCreate(ctx, createErr)).To(Equal(ctrl.Result{}))
			expectFailure(ConditionPreflightCreated, util.CreateError, createErr.Error())
			expectFailure(clusterv1.ReadyCondition, InsufficientCapacity, capacityErr.Error())
		},
			Entry("unknown 400", unknownErr),
			Entry("401", &linodego.Error{Code: http.StatusUnauthorized, Message: "Unauthorized"}),
			Entry("unknown 403", &linodego.Error{Code: http.StatusForbidden, Message: "Forbidden"}),
			Entry("wrapped 400", fmt.Errorf("create instance: %w", unknownErr)),
		)

		DescribeTable("preserves a classified Ready on creation or adoption without completing provisioning", func(ctx SpecContext, adopt bool) {
			persistMachine(ctx)
			expectCreate(ctx, nil, capacityErr)
			res, err := reconciler.reconcile(ctx, logger, mScope)
			Expect(err).NotTo(HaveOccurred())
			expectRetry(res, rutil.DefaultMachineControllerRetryDelay)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeMachine), &linodeMachine)).To(Succeed())
			expectFailure(clusterv1.ReadyCondition, InsufficientCapacity, capacityErr.Error())
			ready := linodeMachine.GetCondition(clusterv1.ReadyCondition).DeepCopy()
			mScope.PatchHelper, err = patch.NewHelper(&linodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			instance := &linodego.Instance{ID: 123}
			if adopt {
				expectCreate(ctx, nil, &linodego.Error{Code: http.StatusBadRequest, Message: "Label must be unique"})
				mockLinodeClient.EXPECT().ListInstances(ctx, gomock.Any()).Return([]linodego.Instance{*instance}, nil)
			} else {
				expectCreate(ctx, instance, nil)
			}
			res, err = reconciler.reconcilePreflightCreate(ctx, logger, mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{}))
			Expect(linodeMachine.Spec.ProviderID).To(HaveValue(Equal("linode://123")))
			Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition)).To(Equal(ready))
			Expect(linodeMachine.Status.Ready).To(BeFalse())
			Expect(linodeMachine.Status.Initialization.Provisioned).To(BeNil())
			Expect(linodeMachine.Status.InstanceState).To(BeNil())
			Expect(mScope.Close(ctx)).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeMachine), &linodeMachine)).To(Succeed())
			Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition)).To(Equal(ready))
		},
			Entry("creation", false),
			Entry("adoption after a duplicate-label error", true),
		)

		DescribeTable("leaves unrelated Ready reasons unchanged", func(ctx SpecContext, reason string, createErr error) {
			linodeMachine.SetCondition(metav1.Condition{
				Type: clusterv1.ReadyCondition, Status: metav1.ConditionFalse, Reason: reason, Message: "previous diagnostic",
			})
			before := linodeMachine.GetCondition(clusterv1.ReadyCondition).DeepCopy()
			expectCreate(ctx, &linodego.Instance{ID: 123}, createErr)
			res, err := reconciler.reconcilePreflightCreate(ctx, logger, mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(ctrl.Result{}))
			Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition)).To(Equal(before))
		},
			Entry("generic Ready on success", util.CreateError, nil),
			Entry("unrelated Ready on success", "WaitingForBootstrap", nil),
			Entry("unrelated Ready on unknown 400", "WaitingForBootstrap", unknownErr),
		)

		DescribeTable("requeues classified failures and keeps fallthrough for others before the timeout", func(ctx SpecContext, createErr error, reason string) {
			persistMachine(ctx)
			expectCreate(ctx, nil, createErr)
			eventsBefore := len(recorder.Events)
			res, err := reconciler.reconcile(ctx, logger, mScope)
			if reason == util.CreateError {
				Expect(err).To(MatchError("nil ProviderID"))
				Expect(res).To(Equal(ctrl.Result{}))
				Expect(recorder.Events).To(Receive(ContainSubstring("Warning CreateError nil ProviderID")))
			} else {
				// The reconcile stops at the create step instead of failing on the nil ProviderID.
				Expect(err).NotTo(HaveOccurred())
				expectRetry(res, rutil.DefaultMachineControllerRetryDelay)
				Expect(recorder.Events).To(HaveLen(eventsBefore))
			}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeMachine), &linodeMachine)).To(Succeed())
			Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Reason).To(Equal(reason))
			Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Message).To(Equal(createErr.Error()))
			if reason == util.CreateError {
				Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition)).To(BeNil())
			} else {
				expectFailure(clusterv1.ReadyCondition, reason, createErr.Error())
			}
			Expect(linodeMachine.Spec.ProviderID).To(BeNil())
			Expect(linodeMachine.Status.FailureReason).To(BeNil())
			Expect(linodeMachine.Status.FailureMessage).To(BeNil())
		},
			Entry("capacity", capacityErr, InsufficientCapacity),
			Entry("account limit", accountErr, AccountLimitReached),
			Entry("unknown 400", unknownErr, util.CreateError),
			Entry("decoding", &json.SyntaxError{Offset: 1}, util.CreateError),
		)

		DescribeTable("keeps stale-path errors and legacy failure fields", func(ctx SpecContext, firstErr, nextErr error, reason string) {
			failCreate(ctx, firstErr)
			if errors.Is(firstErr, capacityErr) || errors.Is(firstErr, accountErr) {
				ready := *linodeMachine.GetCondition(ConditionPreflightCreated)
				ready.Type = clusterv1.ReadyCondition
				linodeMachine.SetCondition(ready)
			}
			firstFailure := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
			linodeMachine.GetCondition(ConditionPreflightCreated).LastTransitionTime = firstFailure
			persistMachine(ctx)
			previousReady := linodeMachine.GetCondition(clusterv1.ReadyCondition).DeepCopy()
			reconciler.ReconcileTimeout = time.Nanosecond
			expectCreate(ctx, nil, nextErr)
			res, err := reconciler.reconcile(ctx, logger, mScope)
			Expect(err).To(BeIdenticalTo(nextErr))
			Expect(res).To(Equal(ctrl.Result{}))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeMachine), &linodeMachine)).To(Succeed())
			preflight := linodeMachine.GetCondition(ConditionPreflightCreated)
			Expect(preflight.Status).To(Equal(metav1.ConditionFalse))
			Expect(preflight.Reason).To(Equal(reason))
			Expect(preflight.LastTransitionTime).To(Equal(firstFailure))
			if linodego.ErrHasStatus(nextErr, http.StatusBadRequest) {
				Expect(linodeMachine.Status.FailureReason).To(HaveValue(Equal(util.CreateError)))
				Expect(linodeMachine.Status.FailureMessage).To(HaveValue(Equal(nextErr.Error())))
				expectFailure(clusterv1.ReadyCondition, reason, nextErr.Error())
			} else {
				Expect(linodeMachine.Status.FailureReason).To(BeNil())
				Expect(linodeMachine.Status.FailureMessage).To(BeNil())
				if linodego.ErrHasStatus(nextErr, http.StatusForbidden) && reason == util.CreateError {
					Expect(linodeMachine.Spec.ProviderID).To(BeNil())
					Expect(linodeMachine.Status.Ready).To(BeFalse())
				}
				Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition)).To(Equal(previousReady))
				if reason == InsufficientCapacity {
					Expect(preflight.Message).To(Equal(firstErr.Error()))
				} else {
					Expect(preflight.Message).To(Equal(nextErr.Error()))
				}
			}
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning CreateError " + nextErr.Error())))
		},
			Entry("stale account limit replaces capacity", capacityErr, accountErr, AccountLimitReached),
			Entry("stale capacity is preserved across 503", capacityErr, serverErr, InsufficientCapacity),
			Entry("stale generic diagnostics still change", context.DeadlineExceeded, serverErr, util.CreateError),
			Entry("stale unknown 400 replaces account limit with generic Ready", accountErr, unknownErr, util.CreateError),
			Entry("stale unknown 403 leaves Ready unchanged", capacityErr, &linodego.Error{Code: http.StatusForbidden, Message: "Forbidden"}, util.CreateError),
		)

		DescribeTable("replaces a classified Ready after recovery and a later boot error", func(ctx SpecContext, adopt bool) {
			// A stale boot condition makes the later boot error propagate in the same reconcile.
			linodeMachine.SetCondition(metav1.Condition{
				Type: ConditionPreflightBootTriggered, Status: metav1.ConditionFalse,
				Reason: util.CreateError, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
			})
			persistMachine(ctx)
			expectCreate(ctx, nil, accountErr)
			res, err := reconciler.reconcile(ctx, logger, mScope)
			Expect(err).NotTo(HaveOccurred())
			expectRetry(res, rutil.DefaultMachineControllerRetryDelay)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeMachine), &linodeMachine)).To(Succeed())
			expectFailure(ConditionPreflightCreated, AccountLimitReached, accountErr.Error())
			expectFailure(clusterv1.ReadyCondition, AccountLimitReached, accountErr.Error())
			Expect(linodeMachine.Spec.ProviderID).To(BeNil())

			mScope.PatchHelper, err = patch.NewHelper(&linodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			instance := &linodego.Instance{ID: 123}
			if adopt {
				expectCreate(ctx, nil, &linodego.Error{Code: http.StatusBadRequest, Message: "Label must be unique"})
				mockLinodeClient.EXPECT().ListInstances(ctx, gomock.Any()).Return([]linodego.Instance{*instance}, nil)
			} else {
				expectCreate(ctx, instance, nil)
			}
			mockLinodeClient.EXPECT().ListInstanceConfigs(ctx, 123, gomock.Any()).Return([]linodego.InstanceConfig{{ID: 1}}, nil)
			mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
				Helpers: &linodego.InstanceConfigHelpers{Network: true},
			}).Return(nil, nil)
			mockLinodeClient.EXPECT().BootInstance(ctx, 123, linodego.InstanceBootOptions{}).DoAndReturn(
				func(context.Context, int, linodego.InstanceBootOptions) error {
					expectFailure(clusterv1.ReadyCondition, AccountLimitReached, accountErr.Error())
					return accountErr
				},
			)
			res, err = reconciler.reconcile(ctx, logger, mScope)
			Expect(err).To(BeIdenticalTo(accountErr))
			Expect(res).To(Equal(ctrl.Result{}))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeMachine), &linodeMachine)).To(Succeed())
			Expect(linodeMachine.Spec.ProviderID).To(HaveValue(Equal("linode://123")))
			Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightBootTriggered).Status).To(Equal(metav1.ConditionFalse))
			ready := linodeMachine.GetCondition(clusterv1.ReadyCondition)
			Expect(ready).NotTo(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(util.CreateError))
			Expect(ready.Message).To(Equal(accountErr.Error()))
			Expect(linodeMachine.Status.FailureReason).To(HaveValue(Equal(util.CreateError)))
			Expect(linodeMachine.Status.FailureMessage).To(HaveValue(Equal(accountErr.Error())))
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning CreateError " + accountErr.Error())))
		},
			Entry("creation", false),
			Entry("adoption", true),
		)

		DescribeTable("does not protect an old classified failure from a later boot error with the same wording", func(ctx SpecContext, created metav1.ConditionStatus) {
			failClassified(ctx, accountErr)
			linodeMachine.SetCondition(metav1.Condition{
				Type: clusterv1.ReadyCondition, Status: metav1.ConditionFalse, Reason: AccountLimitReached, Message: accountErr.Error(),
			})
			linodeMachine.Spec.ProviderID = new("linode://123")
			linodeMachine.SetCondition(metav1.Condition{
				Type: ConditionPreflightCreated, Status: created, Reason: AccountLimitReached, Message: accountErr.Error(),
			})
			linodeMachine.SetCondition(metav1.Condition{
				Type: ConditionPreflightConfigured, Status: metav1.ConditionTrue, Reason: "Completed",
			})
			linodeMachine.SetCondition(metav1.Condition{
				Type: ConditionPreflightBootTriggered, Status: metav1.ConditionFalse,
				Reason: util.CreateError, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
			})
			persistMachine(ctx)
			mockLinodeClient.EXPECT().BootInstance(ctx, 123, gomock.Any()).Return(accountErr)
			res, err := reconciler.reconcile(ctx, logger, mScope)
			Expect(err).To(BeIdenticalTo(accountErr))
			Expect(res).To(Equal(ctrl.Result{}))
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeMachine), &linodeMachine)).To(Succeed())
			ready := linodeMachine.GetCondition(clusterv1.ReadyCondition)
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			Expect(ready.Reason).To(Equal(util.CreateError))
			Expect(ready.Message).To(Equal(accountErr.Error()))
			Expect(linodeMachine.Status.FailureReason).To(HaveValue(Equal(util.CreateError)))
			Expect(linodeMachine.Status.FailureMessage).To(HaveValue(Equal(accountErr.Error())))
			Expect(recorder.Events).To(Receive(ContainSubstring("Warning CreateError " + accountErr.Error())))
		},
			Entry("completed preflight", metav1.ConditionTrue),
			Entry("outdated failed preflight with a provider ID", metav1.ConditionFalse),
		)

		It("persists the first failure timestamp across False-to-False reason changes", func(ctx SpecContext) {
			failCreate(ctx, serverErr)
			firstFailure := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
			linodeMachine.GetCondition(ConditionPreflightCreated).LastTransitionTime = firstFailure
			persistMachine(ctx)
			for _, createErr := range []error{capacityErr, accountErr} {
				expectCreate(ctx, nil, createErr)
				res, err := reconciler.reconcile(ctx, logger, mScope)
				Expect(err).NotTo(HaveOccurred())
				expectRetry(res, rutil.DefaultMachineControllerRetryDelay)
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeMachine), &linodeMachine)).To(Succeed())
				Expect(linodeMachine.GetCondition(ConditionPreflightCreated).LastTransitionTime).To(Equal(firstFailure))
				if errors.Is(createErr, capacityErr) {
					linodeMachine.GetCondition(clusterv1.ReadyCondition).LastTransitionTime = firstFailure
					Expect(k8sClient.Status().Update(ctx, &linodeMachine)).To(Succeed())
				} else {
					Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition).LastTransitionTime).To(Equal(firstFailure))
				}
				mScope.PatchHelper, err = patch.NewHelper(&linodeMachine, k8sClient)
				Expect(err).NotTo(HaveOccurred())
			}
			expectFailure(ConditionPreflightCreated, AccountLimitReached, accountErr.Error())
			expectFailure(clusterv1.ReadyCondition, AccountLimitReached, accountErr.Error())
		})

		It("leaves conditions and delay handling unchanged when the local POST limit is reached", func(ctx SpecContext) {
			failClassified(ctx, capacityErr)
			before := linodeMachine.DeepCopy().Status.Conditions
			mScope.TokenHash = "classified-create-rate-limit"
			counter := util.GetPostReqCounter(mScope.TokenHash)
			counter.Mu.Lock()
			counter.ReqRemaining = 0
			counter.RefreshTime = time.Now().Add(time.Minute)
			counter.Mu.Unlock()
			DeferCleanup(func() {
				counter.Mu.Lock()
				defer counter.Mu.Unlock()
				counter.ReqRemaining = 1
				counter.RefreshTime = time.Time{}
			})
			res, err := reconciler.reconcilePreflightCreate(ctx, logger, mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))
			Expect(res.RequeueAfter).To(BeNumerically("<=", time.Minute+time.Second))
			Expect(linodeMachine.Status.Conditions).To(Equal(before))
		})
	})

	Context("when a known error occurs", func() {
		It("requeues due to context deadline exceeded error", func(ctx SpecContext) {
			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			getRegion := mockLinodeClient.EXPECT().
				GetRegion(ctx, gomock.Any()).
				Return(&linodego.Region{Capabilities: []string{"Metadata"}}, nil)
			getImage := mockLinodeClient.EXPECT().
				GetImage(ctx, gomock.Any()).
				After(getRegion).
				Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
			mockLinodeClient.EXPECT().
				CreateInstance(ctx, gomock.Any()).
				After(getImage).
				DoAndReturn(func(_, _ any) (*linodego.Instance, error) {
					return nil, linodego.NewError(errors.New("context deadline exceeded"))
				})
			mockLinodeClient.EXPECT().
				OnAfterResponse(gomock.Any()).
				Return()
			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}

			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			res, err := reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
			Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
		})
	})

	Context("when an unknown error occurs", func() {
		It("does not requeue due to a 400 error", func(ctx SpecContext) {
			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			getRegion := mockLinodeClient.EXPECT().
				GetRegion(ctx, gomock.Any()).
				Return(&linodego.Region{Capabilities: []string{"Metadata"}}, nil)
			getImage := mockLinodeClient.EXPECT().
				GetImage(ctx, gomock.Any()).
				After(getRegion).
				Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
			mockLinodeClient.EXPECT().
				CreateInstance(ctx, gomock.Any()).
				After(getImage).
				DoAndReturn(func(_, _ any) (*linodego.Instance, error) {
					return nil, linodego.NewError(linodego.Error{Code: 400, Message: "bad configuration"})
				})
			mockLinodeClient.EXPECT().
				OnAfterResponse(gomock.Any()).
				Return()
			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}

			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			res, err := reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
			Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
		})
	})

	Context("creates a instance with disks", func() {
		It("requeues if the plan type can't be fetched", func(ctx SpecContext) {
			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			getRegion := mockLinodeClient.EXPECT().
				GetRegion(ctx, gomock.Any()).
				Return(&linodego.Region{Capabilities: []string{"Metadata"}}, nil)
			getImage := mockLinodeClient.EXPECT().
				GetImage(ctx, gomock.Any()).
				After(getRegion).
				Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
			mockLinodeClient.EXPECT().
				GetType(ctx, nanodePlan).
				After(getImage).
				Return(nil, &linodego.Error{Code: http.StatusServiceUnavailable})
			extraDisk := resource.MustParse("128Mi")
			linodeMachine.Spec.DataDisks = &infrav1alpha2.InstanceDisks{
				SDB: new(infrav1alpha2.InstanceDisk{Label: "etcd-data", Size: resource.MustParse("10Gi")}),
				SDC: new(infrav1alpha2.InstanceDisk{Label: "disk2", Size: extraDisk}),
				SDD: new(infrav1alpha2.InstanceDisk{Label: "disk3", Size: extraDisk}),
				SDE: new(infrav1alpha2.InstanceDisk{Label: "disk4", Size: extraDisk}),
				SDF: new(infrav1alpha2.InstanceDisk{Label: "disk5", Size: extraDisk}),
				SDG: new(infrav1alpha2.InstanceDisk{Label: "disk6", Size: extraDisk}),
				SDH: new(infrav1alpha2.InstanceDisk{Label: "disk7", Size: extraDisk}),
			}
			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}

			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			res, err := reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
			Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
		})
		It("in a single call when disks aren't delayed", func(ctx SpecContext) {
			machine.Labels[clusterv1.MachineControlPlaneLabel] = "true"
			extraDisk := resource.MustParse("128Mi")
			linodeMachine.Spec.DataDisks = &infrav1alpha2.InstanceDisks{
				SDB: new(infrav1alpha2.InstanceDisk{Label: "etcd-data", Size: resource.MustParse("10Gi")}),
				SDC: new(infrav1alpha2.InstanceDisk{Label: "disk2", Size: extraDisk}),
				SDD: new(infrav1alpha2.InstanceDisk{Label: "disk3", Size: extraDisk}),
				SDE: new(infrav1alpha2.InstanceDisk{Label: "disk4", Size: extraDisk}),
				SDF: new(infrav1alpha2.InstanceDisk{Label: "disk5", Size: extraDisk}),
				SDG: new(infrav1alpha2.InstanceDisk{Label: "disk6", Size: extraDisk}),
				SDH: new(infrav1alpha2.InstanceDisk{Label: "disk7", Size: extraDisk}),
			}
			extraDiskSize := int(extraDisk.ScaledValue(resource.Mega))

			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			getRegion := mockLinodeClient.EXPECT().
				GetRegion(ctx, gomock.Any()).
				Return(&linodego.Region{Capabilities: []string{string(linodego.CapabilityMetadata), string(linodego.CapabilityDiskEncryption)}}, nil)
			getImage := mockLinodeClient.EXPECT().
				GetImage(ctx, gomock.Any()).
				After(getRegion).
				Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
			getInstType := mockLinodeClient.EXPECT().
				GetType(ctx, nanodePlan).
				After(getImage).
				Return(&linodego.LinodeType{Label: nanodePlan, Disk: 15000}, nil)
			mockLinodeClient.EXPECT().
				CreateInstance(ctx, gomock.Any()).
				After(getInstType).
				Return(&linodego.Instance{
					ID:     123,
					IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
					IPv6:   "fd00::",
					Status: linodego.InstanceOffline,
				}, nil)
			mockLinodeClient.EXPECT().
				OnAfterResponse(gomock.Any()).
				Return()
			mockLinodeClient.EXPECT().
				ListInstanceConfigs(ctx, 123, gomock.Any()).
				Return([]linodego.InstanceConfig{{
					ID: 1,
					Devices: &linodego.InstanceConfigDeviceMap{
						SDA: &linodego.InstanceConfigDevice{DiskID: 100},
					},
				}}, nil).MaxTimes(3)
			mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
				Helpers: &linodego.InstanceConfigHelpers{Network: true},
			}).Return(nil, nil)
			createEtcdDisk := mockLinodeClient.EXPECT().
				CreateInstanceDisk(ctx, 123, linodego.InstanceDiskCreateOptions{
					Label:      "etcd-data",
					Size:       10738,
					Filesystem: string(linodego.FilesystemExt4),
				}).
				Return(&linodego.InstanceDisk{ID: 101}, nil)
			createAdditionalDisk2 := mockLinodeClient.EXPECT().
				CreateInstanceDisk(ctx, 123, linodego.InstanceDiskCreateOptions{
					Label:      "disk2",
					Size:       extraDiskSize,
					Filesystem: string(linodego.FilesystemExt4),
				}).
				After(createEtcdDisk).
				Return(&linodego.InstanceDisk{ID: 102}, nil)
			createAdditionalDisk3 := mockLinodeClient.EXPECT().
				CreateInstanceDisk(ctx, 123, linodego.InstanceDiskCreateOptions{
					Label:      "disk3",
					Size:       extraDiskSize,
					Filesystem: string(linodego.FilesystemExt4),
				}).
				After(createAdditionalDisk2).
				Return(&linodego.InstanceDisk{ID: 103}, nil)
			createAdditionalDisk4 := mockLinodeClient.EXPECT().
				CreateInstanceDisk(ctx, 123, linodego.InstanceDiskCreateOptions{
					Label:      "disk4",
					Size:       extraDiskSize,
					Filesystem: string(linodego.FilesystemExt4),
				}).
				After(createAdditionalDisk3).
				Return(&linodego.InstanceDisk{ID: 104}, nil)
			createAdditionalDisk5 := mockLinodeClient.EXPECT().
				CreateInstanceDisk(ctx, 123, linodego.InstanceDiskCreateOptions{
					Label:      "disk5",
					Size:       extraDiskSize,
					Filesystem: string(linodego.FilesystemExt4),
				}).
				After(createAdditionalDisk4).
				Return(&linodego.InstanceDisk{ID: 105}, nil)
			createAdditionalDisk6 := mockLinodeClient.EXPECT().
				CreateInstanceDisk(ctx, 123, linodego.InstanceDiskCreateOptions{
					Label:      "disk6",
					Size:       extraDiskSize,
					Filesystem: string(linodego.FilesystemExt4),
				}).
				After(createAdditionalDisk5).
				Return(&linodego.InstanceDisk{ID: 106}, nil)
			createAdditionalDisk7 := mockLinodeClient.EXPECT().
				CreateInstanceDisk(ctx, 123, linodego.InstanceDiskCreateOptions{
					Label:      "disk7",
					Size:       extraDiskSize,
					Filesystem: string(linodego.FilesystemExt4),
				}).
				After(createAdditionalDisk6).
				Return(&linodego.InstanceDisk{ID: 107}, nil)
			listInstConfsForProfile := mockLinodeClient.EXPECT().
				ListInstanceConfigs(ctx, 123, gomock.Any()).
				After(createAdditionalDisk7).
				Return([]linodego.InstanceConfig{{
					ID: 1,
					Devices: &linodego.InstanceConfigDeviceMap{
						SDA: &linodego.InstanceConfigDevice{DiskID: 100},
					},
				}}, nil).MaxTimes(3)
			createInstanceProfile := mockLinodeClient.EXPECT().
				UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
					Devices: &linodego.InstanceConfigDeviceMap{
						SDA: &linodego.InstanceConfigDevice{DiskID: 100},
						SDB: &linodego.InstanceConfigDevice{DiskID: 101},
						SDC: &linodego.InstanceConfigDevice{DiskID: 102},
						SDD: &linodego.InstanceConfigDevice{DiskID: 103},
						SDE: &linodego.InstanceConfigDevice{DiskID: 104},
						SDF: &linodego.InstanceConfigDevice{DiskID: 105},
						SDG: &linodego.InstanceConfigDevice{DiskID: 106},
						SDH: &linodego.InstanceConfigDevice{DiskID: 107},
					}}).
				After(listInstConfsForProfile)
			bootInst := mockLinodeClient.EXPECT().
				BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
				After(createInstanceProfile).
				Return(nil)
			getAddrs := mockLinodeClient.EXPECT().
				GetInstanceIPAddresses(ctx, 123).
				After(bootInst).
				Return(&linodego.InstanceIPAddressResponse{
					IPv4: &linodego.InstanceIPv4Response{
						Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
						Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
					},
					IPv6: &linodego.InstanceIPv6Response{
						SLAAC: &linodego.InstanceIP{
							Address: "fd00::",
						},
					},
				}, nil)
			createNB := mockLinodeClient.EXPECT().
				CreateNodeBalancerNode(ctx, 1, 2, linodego.NodeBalancerNodeCreateOptions{
					Label:   "mock",
					Address: "192.168.0.2:6443",
					Mode:    linodego.ModeAccept,
				}).
				After(getAddrs).MaxTimes(2).
				Return(nil, nil)
			mockLinodeClient.EXPECT().
				GetInstanceIPAddresses(ctx, 123).
				After(createNB).
				Return(&linodego.InstanceIPAddressResponse{
					IPv4: &linodego.InstanceIPv4Response{
						Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
						Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
					},
					IPv6: &linodego.InstanceIPv6Response{
						SLAAC: &linodego.InstanceIP{
							Address: "fd00::",
						},
					},
				}, nil).MaxTimes(2)

			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}

			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper
			Expect(k8sClient.Create(ctx, &linodeCluster)).To(Succeed())
			Expect(k8sClient.Create(ctx, &linodeMachine)).To(Succeed())

			_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())

			Expect(linodeMachine.GetCondition(ConditionPreflightMetadataSupportConfigured).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightBootTriggered).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightReady).Status).To(Equal(metav1.ConditionTrue))

			Expect(*linodeMachine.Spec.ProviderID).To(Equal("linode://123"))
			Expect(linodeMachine.Status.Addresses).To(Equal([]clusterv1.MachineAddress{
				{Type: clusterv1.MachineExternalIP, Address: "172.0.0.2"},
				{Type: clusterv1.MachineExternalIP, Address: "fd00::"},
				{Type: clusterv1.MachineInternalIP, Address: "192.168.0.2"},
			}))

			Expect(testLogs.String()).To(ContainSubstring("creating machine"))
			Expect(testLogs.String()).NotTo(ContainSubstring("Failed to list Linode machine instance"))
			Expect(testLogs.String()).NotTo(ContainSubstring("Linode instance already exists"))
			Expect(testLogs.String()).NotTo(ContainSubstring("Failed to create Linode machine InstanceCreateOptions"))
			Expect(testLogs.String()).NotTo(ContainSubstring("Failed to create Linode machine instance"))
			Expect(testLogs.String()).NotTo(ContainSubstring("Failed to configure instance profile"))
			Expect(testLogs.String()).NotTo(ContainSubstring("Waiting for control plane disks to be ready"))
			Expect(testLogs.String()).NotTo(ContainSubstring("Failed to boot instance"))
			Expect(testLogs.String()).NotTo(ContainSubstring("multiple instances found"))
			Expect(testLogs.String()).NotTo(ContainSubstring("Failed to add instance to Node Balancer backend"))
		})

		It("in multiple calls when disks are delayed", func(ctx SpecContext) {
			machine.Labels[clusterv1.MachineControlPlaneLabel] = "true"
			linodeMachine.Spec.DataDisks = &infrav1alpha2.InstanceDisks{SDB: new(infrav1alpha2.InstanceDisk{Label: "etcd-data", Size: resource.MustParse("10Gi")})}

			mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
			mockLinodeClient.EXPECT().
				GetRegion(ctx, gomock.Any()).
				Return(&linodego.Region{Capabilities: []string{string(linodego.CapabilityMetadata), string(linodego.CapabilityDiskEncryption)}}, nil)
			mockLinodeClient.EXPECT().
				GetImage(ctx, gomock.Any()).
				Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
			mockLinodeClient.EXPECT().
				GetType(ctx, nanodePlan).
				Return(&linodego.LinodeType{Label: nanodePlan, Disk: 15000}, nil)
			mockLinodeClient.EXPECT().
				CreateInstance(ctx, gomock.Any()).
				Return(&linodego.Instance{
					ID:     123,
					IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
					IPv6:   "fd00::",
					Status: linodego.InstanceOffline,
				}, nil)
			mockLinodeClient.EXPECT().
				OnAfterResponse(gomock.Any()).
				Return()
			mockLinodeClient.EXPECT().
				ListInstanceConfigs(ctx, 123, gomock.Any()).
				Return([]linodego.InstanceConfig{{
					ID: 1,
					Devices: &linodego.InstanceConfigDeviceMap{
						SDA: &linodego.InstanceConfigDevice{DiskID: 100},
					},
				}}, nil)
			mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
				Helpers: &linodego.InstanceConfigHelpers{Network: true},
			}).
				Return(nil, nil)
			createFailedEtcdDisk := mockLinodeClient.EXPECT().
				CreateInstanceDisk(ctx, 123, linodego.InstanceDiskCreateOptions{
					Label:      "etcd-data",
					Size:       10738,
					Filesystem: string(linodego.FilesystemExt4),
				}).
				Return(nil, &linodego.Error{Code: 500})

			mScope := scope.MachineScope{
				Client:        k8sClient,
				LinodeClient:  mockLinodeClient,
				Cluster:       &cluster,
				Machine:       &machine,
				LinodeCluster: &linodeCluster,
				LinodeMachine: &linodeMachine,
			}

			patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
			Expect(err).NotTo(HaveOccurred())
			mScope.PatchHelper = patchHelper

			res, err := reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerWaitForRunningDelay))
			Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerWaitForRunningDelay+time.Duration(float64(rutil.DefaultMachineControllerWaitForRunningDelay)*rutil.RetryJitterFraction)))
			Expect(err).ToNot(HaveOccurred())

			Expect(linodeMachine.GetCondition(ConditionPreflightMetadataSupportConfigured).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionFalse))
			Expect(linodeMachine.GetCondition(ConditionPreflightAdditionalDisksCreated).Status).To(Equal(metav1.ConditionFalse))

			mockLinodeClient.EXPECT().
				ListInstanceConfigs(ctx, 123, gomock.Any()).
				Return([]linodego.InstanceConfig{{
					ID: 1,
					Devices: &linodego.InstanceConfigDeviceMap{
						SDA: &linodego.InstanceConfigDevice{DiskID: 100},
					},
				}}, nil).AnyTimes()
			mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
				Helpers: &linodego.InstanceConfigHelpers{Network: true},
			}).Return(nil, nil).AnyTimes()
			getInst := mockLinodeClient.EXPECT().
				GetInstance(ctx, 123).
				After(createFailedEtcdDisk).
				Return(&linodego.Instance{
					ID:     123,
					IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
					IPv6:   "fd00::",
					Status: linodego.InstanceOffline,
				}, nil).MaxTimes(2)
			createEtcdDisk := mockLinodeClient.EXPECT().
				CreateInstanceDisk(ctx, 123, linodego.InstanceDiskCreateOptions{
					Label:      "etcd-data",
					Size:       10738,
					Filesystem: string(linodego.FilesystemExt4),
				}).
				After(getInst).
				Return(&linodego.InstanceDisk{ID: 101}, nil)
			listInstConfsForProfile := mockLinodeClient.EXPECT().
				ListInstanceConfigs(ctx, 123, gomock.Any()).
				After(createEtcdDisk).
				Return([]linodego.InstanceConfig{{
					ID: 1,
					Devices: &linodego.InstanceConfigDeviceMap{
						SDA: &linodego.InstanceConfigDevice{DiskID: 100},
					},
				}}, nil).AnyTimes()
			createInstanceProfile := mockLinodeClient.EXPECT().
				UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
					Devices: &linodego.InstanceConfigDeviceMap{
						SDA: &linodego.InstanceConfigDevice{DiskID: 100},
						SDB: &linodego.InstanceConfigDevice{DiskID: 101},
					}}).
				After(listInstConfsForProfile)
			bootInst := mockLinodeClient.EXPECT().
				BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
				After(createInstanceProfile).
				Return(nil)
			getAddrs := mockLinodeClient.EXPECT().
				GetInstanceIPAddresses(ctx, 123).
				After(bootInst).
				Return(&linodego.InstanceIPAddressResponse{
					IPv4: &linodego.InstanceIPv4Response{
						Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
						Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
						VPC:     []linodego.VPCIP{{Address: new("10.0.0.2")}},
					},
					IPv6: &linodego.InstanceIPv6Response{
						SLAAC: &linodego.InstanceIP{
							Address: "fd00::",
						},
					},
				}, nil).MaxTimes(2)
			createNB := mockLinodeClient.EXPECT().
				CreateNodeBalancerNode(ctx, 1, 2, linodego.NodeBalancerNodeCreateOptions{
					Label:   "mock",
					Address: "192.168.0.2:6443",
					Mode:    linodego.ModeAccept,
				}).
				After(getAddrs).
				Return(nil, nil).MaxTimes(2)
			mockLinodeClient.EXPECT().
				GetInstanceIPAddresses(ctx, 123).
				After(createNB).
				Return(&linodego.InstanceIPAddressResponse{
					IPv4: &linodego.InstanceIPv4Response{
						Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
						Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
						VPC:     []linodego.VPCIP{{Address: new("10.0.0.2")}},
					},
					IPv6: &linodego.InstanceIPv6Response{
						SLAAC: &linodego.InstanceIP{
							Address: "fd00::",
						},
					},
				}, nil).MaxTimes(2)

			_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
			Expect(err).NotTo(HaveOccurred())

			Expect(linodeMachine.GetCondition(ConditionPreflightMetadataSupportConfigured).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightBootTriggered).Status).To(Equal(metav1.ConditionTrue))
			Expect(linodeMachine.GetCondition(ConditionPreflightReady).Status).To(Equal(metav1.ConditionTrue))

			Expect(*linodeMachine.Status.InstanceState).To(Equal(linodego.InstanceOffline))
			Expect(*linodeMachine.Spec.ProviderID).To(Equal("linode://123"))
			Expect(linodeMachine.Status.Addresses).To(Equal([]clusterv1.MachineAddress{
				{Type: clusterv1.MachineExternalIP, Address: "172.0.0.2"},
				{Type: clusterv1.MachineInternalIP, Address: "10.0.0.2"},
				{Type: clusterv1.MachineExternalIP, Address: "fd00::"},
				{Type: clusterv1.MachineInternalIP, Address: "192.168.0.2"},
			}))
		})
	})
})

var _ = Describe("pause handling", Label("machine", "pause"), func() {
	It("sets paused condition for LinodeMachine when owner Cluster is paused", func(ctx SpecContext) {
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pause-machine-cluster",
				Namespace: defaultNamespace,
			},
			Spec: clusterv1.ClusterSpec{
				Paused: new(true),
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					Kind:     "LinodeCluster",
					Name:     "pause-machine-linodecluster",
					APIGroup: infrav1alpha2.GroupVersion.Group,
				},
			},
		}
		linodeCluster := &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pause-machine-linodecluster",
				Namespace: defaultNamespace,
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				ControlPlaneEndpoint: clusterv1.APIEndpoint{
					Port: 6443,
				},
			},
		}
		machine := &clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pause-machine-owner",
				Namespace: defaultNamespace,
				Labels: map[string]string{
					clusterv1.ClusterNameLabel: cluster.Name,
				},
			},
			Spec: clusterv1.MachineSpec{
				ClusterName: cluster.Name,
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("pause-machine-bootstrap"),
				},
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					Kind:     "LinodeMachine",
					Name:     "pause-machine-infra",
					APIGroup: infrav1alpha2.GroupVersion.Group,
				},
			},
		}
		linodeMachine := &infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pause-machine-infra",
				Namespace: defaultNamespace,
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				Region: "us-ord",
				Type:   "g6-standard-1",
			},
		}

		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		Expect(k8sClient.Create(ctx, linodeCluster)).To(Succeed())
		Expect(k8sClient.Create(ctx, machine)).To(Succeed())
		Expect(controllerutil.SetControllerReference(machine, linodeMachine, scheme.Scheme)).To(Succeed())
		Expect(k8sClient.Create(ctx, linodeMachine)).To(Succeed())

		reconciler := &LinodeMachineReconciler{
			Client:             k8sClient,
			LinodeClientConfig: scope.ClientConfig{Token: "test-token"},
		}

		_, err := reconciler.Reconcile(ctrl.LoggerInto(ctx, ctrl.Log), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(linodeMachine)})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(linodeMachine), linodeMachine)).To(Succeed())
		pausedCondition := linodeMachine.GetCondition(clusterv1.PausedCondition)
		Expect(pausedCondition).NotTo(BeNil())
		Expect(pausedCondition.Status).To(Equal(metav1.ConditionTrue))
		Expect(controllerutil.ContainsFinalizer(linodeMachine, infrav1alpha2.MachineFinalizer)).To(BeFalse())
	})

	It("sets and clears paused condition from the upstream pause annotation path", func(ctx SpecContext) {
		linodeMachine := &infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pause-machine-annotation",
				Namespace: defaultNamespace,
				Annotations: map[string]string{
					clusterv1.PausedAnnotation: "",
				},
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				Region: "us-ord",
				Type:   "g6-standard-1",
			},
		}

		Expect(k8sClient.Create(ctx, linodeMachine)).To(Succeed())

		isPaused, _, err := paused.EnsurePausedCondition(ctx, k8sClient, nil, linodeMachine)
		Expect(err).NotTo(HaveOccurred())
		Expect(isPaused).To(BeTrue())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(linodeMachine), linodeMachine)).To(Succeed())
		pausedCondition := linodeMachine.GetCondition(clusterv1.PausedCondition)
		Expect(pausedCondition).NotTo(BeNil())
		Expect(pausedCondition.Status).To(Equal(metav1.ConditionTrue))

		delete(linodeMachine.Annotations, clusterv1.PausedAnnotation)
		Expect(k8sClient.Update(ctx, linodeMachine)).To(Succeed())

		isPaused, _, err = paused.EnsurePausedCondition(ctx, k8sClient, nil, linodeMachine)
		Expect(err).NotTo(HaveOccurred())
		Expect(isPaused).To(BeFalse())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(linodeMachine), linodeMachine)).To(Succeed())
		pausedCondition = linodeMachine.GetCondition(clusterv1.PausedCondition)
		Expect(pausedCondition).NotTo(BeNil())
		Expect(pausedCondition.Status).To(Equal(metav1.ConditionFalse))
	})
})

var _ = Describe("createDNS", Label("machine", "createDNS"), func() {
	var machine clusterv1.Machine
	var linodeMachine infrav1alpha2.LinodeMachine
	var secret corev1.Secret
	var reconciler *LinodeMachineReconciler

	var mockCtrl *gomock.Controller
	var testLogs *bytes.Buffer
	var logger logr.Logger

	cluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mock",
			Namespace: defaultNamespace,
		},
	}

	linodeCluster := infrav1alpha2.LinodeCluster{
		Spec: infrav1alpha2.LinodeClusterSpec{
			Network: infrav1alpha2.NetworkSpec{
				LoadBalancerType:    "dns",
				DNSRootDomain:       "lkedevs.net",
				DNSUniqueIdentifier: "abc123",
				DNSTTLSec:           30,
			},
		},
	}

	recorder := events.NewFakeRecorder(10)

	BeforeEach(func(ctx SpecContext) {
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret",
				Namespace: defaultNamespace,
			},
			Data: map[string][]byte{
				"value": []byte("userdata"),
			},
		}
		Expect(k8sClient.Create(ctx, &secret)).To(Succeed())

		machine = clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: defaultNamespace,
				Labels:    make(map[string]string),
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("bootstrap-secret"),
				},
			},
		}
		linodeMachine = infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				Type:  nanodePlan,
				Image: rutil.DefaultMachineControllerLinodeImage,
			},
		}
		reconciler = &LinodeMachineReconciler{
			Recorder: recorder,
		}
		mockCtrl = gomock.NewController(GinkgoT())
		testLogs = &bytes.Buffer{}
		logger = zap.New(
			zap.WriteTo(GinkgoWriter),
			zap.WriteTo(testLogs),
			zap.UseDevMode(true),
		)
	})

	AfterEach(func(ctx SpecContext) {
		Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())

		mockCtrl.Finish()
		for len(recorder.Events) > 0 {
			<-recorder.Events
		}
	})

	It("creates a worker instance", func(ctx SpecContext) {
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		getRegion := mockLinodeClient.EXPECT().
			GetRegion(ctx, gomock.Any()).
			Return(&linodego.Region{Capabilities: []string{"Metadata"}}, nil)
		getImage := mockLinodeClient.EXPECT().
			GetImage(ctx, gomock.Any()).
			After(getRegion).
			Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
		createInst := mockLinodeClient.EXPECT().
			CreateInstance(ctx, gomock.Any()).
			After(getImage).
			Return(&linodego.Instance{
				ID:     123,
				IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
				IPv6:   "fd00::",
				Status: linodego.InstanceOffline,
			}, nil)
		mockLinodeClient.EXPECT().
			OnAfterResponse(gomock.Any()).
			Return()
		listInstConfs := mockLinodeClient.EXPECT().
			ListInstanceConfigs(ctx, 123, gomock.Any()).
			After(createInst).
			Return([]linodego.InstanceConfig{{
				ID: 1,
			}}, nil)
		mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
			Helpers: &linodego.InstanceConfigHelpers{Network: true},
		}).
			After(listInstConfs).
			Return(nil, nil)
		bootInst := mockLinodeClient.EXPECT().
			BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
			After(createInst).
			Return(nil)
		mockLinodeClient.EXPECT().
			GetInstanceIPAddresses(ctx, 123).
			After(bootInst).
			Return(&linodego.InstanceIPAddressResponse{
				IPv4: &linodego.InstanceIPv4Response{
					Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
					Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
				},
				IPv6: &linodego.InstanceIPv6Response{
					SLAAC: &linodego.InstanceIP{
						Address: "fd00::",
					},
				},
			}, nil)

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
		Expect(err).NotTo(HaveOccurred())

		Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightBootTriggered).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightReady).Status).To(Equal(metav1.ConditionTrue))

		Expect(*linodeMachine.Status.InstanceState).To(Equal(linodego.InstanceOffline))
		Expect(*linodeMachine.Spec.ProviderID).To(Equal("linode://123"))
		Expect(linodeMachine.Status.Addresses).To(Equal([]clusterv1.MachineAddress{
			{Type: clusterv1.MachineExternalIP, Address: "172.0.0.2"},
			{Type: clusterv1.MachineExternalIP, Address: "fd00::"},
			{Type: clusterv1.MachineInternalIP, Address: "192.168.0.2"},
		}))

		Expect(testLogs.String()).To(ContainSubstring("creating machine"))
	})

})

var _ = Describe("machine-lifecycle", Ordered, Label("machine", "machine-lifecycle"), func() {
	machineName := "machine-lifecycle"
	namespace := defaultNamespace
	ownerRef := metav1.OwnerReference{
		Name:       machineName,
		APIVersion: "cluster.x-k8s.io/v1beta1",
		Kind:       "Machine",
		UID:        "00000000-000-0000-0000-000000000000",
	}
	ownerRefs := []metav1.OwnerReference{ownerRef}
	metadata := metav1.ObjectMeta{
		Name:            machineName,
		Namespace:       namespace,
		OwnerReferences: ownerRefs,
	}
	missingFW := &infrav1alpha2.LinodeFirewall{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-missing-fw",
			Namespace: namespace,
		},
		Spec: infrav1alpha2.LinodeFirewallSpec{
			FirewallID: nil,
			Enabled:    true,
		},
	}
	linodeMachine := &infrav1alpha2.LinodeMachine{
		ObjectMeta: metadata,
		Spec: infrav1alpha2.LinodeMachineSpec{
			Type:   nanodePlan,
			Image:  rutil.DefaultMachineControllerLinodeImage,
			Region: "us-east",
		},
	}
	machineKey := client.ObjectKeyFromObject(linodeMachine)
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Labels:    make(map[string]string),
		},
		Spec: clusterv1.MachineSpec{
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: new("test-bootstrap-secret"),
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-bootstrap-secret",
			Namespace: namespace,
		},
		Data: map[string][]byte{
			"value": []byte("userdata"),
		},
	}

	linodeCluster := &infrav1alpha2.LinodeCluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "test-cluster",
			Labels:    make(map[string]string),
		},
		Spec: infrav1alpha2.LinodeClusterSpec{
			Region: "us-east",
			ControlPlaneEndpoint: clusterv1.APIEndpoint{
				Port: 6443,
			},
			Network: infrav1alpha2.NetworkSpec{
				NodeBalancerID:                new(1),
				ApiserverNodeBalancerConfigID: new(2),
			},
		},
	}
	clusterKey := client.ObjectKeyFromObject(linodeCluster)

	ctlrSuite := NewControllerSuite(GinkgoT(), mock.MockLinodeClient{})
	reconciler := LinodeMachineReconciler{}
	mScope := &scope.MachineScope{}

	BeforeAll(func(ctx SpecContext) {
		mScope.Client = k8sClient
		reconciler.Client = k8sClient
		mScope.Cluster = &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test",
				Namespace: namespace,
			},
			Spec: clusterv1.ClusterSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					Name: "test-cluster",
				},
			},
		}
		mScope.Machine = machine
		_ = k8sClient.Create(ctx, missingFW)
		Expect(k8sClient.Create(ctx, linodeCluster)).To(Succeed())
		Expect(k8sClient.Create(ctx, linodeMachine)).To(Succeed())
		_ = k8sClient.Create(ctx, secret)
	})

	ctlrSuite.BeforeEach(func(ctx context.Context, mck Mock) {
		reconciler.Recorder = mck.Recorder()

		Expect(k8sClient.Get(ctx, machineKey, linodeMachine)).To(Succeed())
		mScope.LinodeMachine = linodeMachine

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper
		Expect(k8sClient.Get(ctx, clusterKey, linodeCluster)).To(Succeed())
		mScope.LinodeCluster = linodeCluster

		mScope.LinodeClient = mck.LinodeClient
	})

	ctlrSuite.Run(
		OneOf(
			Path(
				Call("machine is not created because of too many requests", func(ctx context.Context, mck Mock) {
				}),
				Path(Result("create requeues when failing to create instance config", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().
						GetRegion(ctx, gomock.Any()).
						Return(nil, &linodego.Error{Code: http.StatusTooManyRequests})
					res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.RequeueAfter).To(Equal(rutil.DefaultLinodeTooManyRequestsErrorRetryDelay))
					Expect(mck.Logs()).To(ContainSubstring("Failed to fetch region"))
				})),
				Call("machine is not created because there was an error creating instance", func(ctx context.Context, mck Mock) {
				}),
				OneOf(
					Path(Result("create error", func(ctx context.Context, mck Mock) {
						linodeMachine.Spec.ProviderID = new("linode://foo")
						_, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).To(HaveOccurred())
						Expect(mck.Logs()).To(ContainSubstring("Failed to parse instance ID from provider ID"))
					})),
					Path(Result("create requeues", func(ctx context.Context, mck Mock) {
						linodeMachine.Spec.ProviderID = nil
						getRegion := mck.LinodeClient.EXPECT().
							GetRegion(ctx, gomock.Any()).
							Return(&linodego.Region{Capabilities: []string{"Metadata"}}, nil)
						getImage := mck.LinodeClient.EXPECT().
							GetImage(ctx, gomock.Any()).
							After(getRegion).
							Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
						mck.LinodeClient.EXPECT().CreateInstance(gomock.Any(), gomock.Any()).
							After(getImage).
							Return(nil, &linodego.Error{Code: http.StatusBadGateway})
						mck.LinodeClient.EXPECT().
							OnAfterResponse(gomock.Any()).
							Return()
						res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
						Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
						Expect(mck.Logs()).To(ContainSubstring("Failed to create Linode machine instance"))
					})),
				),
			),
			Path(
				Call("machine is not created because it fails to get referenced firewall", func(ctx context.Context, mck Mock) {
					linodeMachine.Spec.FirewallRef = &corev1.ObjectReference{
						Name:      "test-missing-fw",
						Namespace: namespace,
					}
					mScope.LinodeMachine.SetCondition(metav1.Condition{
						Type:   ConditionPreflightMetadataSupportConfigured,
						Status: metav1.ConditionTrue,
						Reason: "LinodeMetadataSupportConfigured", // We have to set the reason to not fail object patching
					})
				}),
				OneOf(
					Path(Result("firewall ready condition is not set", func(ctx context.Context, mck Mock) {
						_, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).NotTo(HaveOccurred())
						Expect(linodeMachine.GetCondition(ConditionPreflightLinodeFirewallReady).Status).To(Equal(metav1.ConditionFalse))
					})),
				),
			),
			Path(
				Call("machine is not created because there were too many requests", func(ctx context.Context, mck Mock) {
					linodeMachine.Spec.FirewallRef = nil
				}),
				OneOf(
					Path(Result("create requeues when failing to create instance", func(ctx context.Context, mck Mock) {
						mck.LinodeClient.EXPECT().CreateInstance(gomock.Any(), gomock.Any()).
							Return(nil, &linodego.Error{Code: http.StatusTooManyRequests})
						mck.LinodeClient.EXPECT().
							OnAfterResponse(gomock.Any()).
							Return()
						res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(Equal(rutil.DefaultLinodeTooManyRequestsErrorRetryDelay))
						Expect(mck.Logs()).To(ContainSubstring("Failed to create Linode machine instance"))
					})),
					Path(Result("create requeues when failing to update instance config", func(ctx context.Context, mck Mock) {
						linodeMachine.Spec.Configuration = &infrav1alpha2.InstanceConfiguration{Kernel: "test"}
						createInst := mck.LinodeClient.EXPECT().
							CreateInstance(ctx, gomock.Any()).
							Return(&linodego.Instance{
								ID:     123,
								IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
								IPv6:   "fd00::",
								Tags:   []string{"test-cluster-2"},
								Status: linodego.InstanceOffline,
							}, nil)
						mck.LinodeClient.EXPECT().
							OnAfterResponse(gomock.Any()).
							Return()
						listInstConfigs := mck.LinodeClient.EXPECT().
							ListInstanceConfigs(ctx, 123, gomock.Any()).
							After(createInst).
							Return([]linodego.InstanceConfig{{
								Devices: &linodego.InstanceConfigDeviceMap{
									SDA: &linodego.InstanceConfigDevice{DiskID: 100},
								},
							}}, nil)
						mck.LinodeClient.EXPECT().
							UpdateInstanceConfig(ctx, 123, 0, gomock.Any()).
							After(listInstConfigs).
							Return(nil, &linodego.Error{Code: http.StatusTooManyRequests})
						res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(Equal(rutil.DefaultLinodeTooManyRequestsErrorRetryDelay))
						Expect(mck.Logs()).To(ContainSubstring("Failed to update default instance configuration"))
						linodeMachine.Spec.Configuration = nil
					})),
					Path(Result("create requeues when failing to get instance config", func(ctx context.Context, mck Mock) {
						getAddrs := mck.LinodeClient.EXPECT().
							GetInstanceIPAddresses(ctx, 123).
							Return(&linodego.InstanceIPAddressResponse{
								IPv4: &linodego.InstanceIPv4Response{
									Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
									Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
								},
								IPv6: &linodego.InstanceIPv6Response{
									SLAAC: &linodego.InstanceIP{
										Address: "fd00::",
									},
								},
							}, nil).MaxTimes(2)
						mck.LinodeClient.EXPECT().
							ListInstanceConfigs(ctx, 123, gomock.Any()).
							After(getAddrs).
							Return(nil, &linodego.Error{Code: http.StatusTooManyRequests})
						res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(Equal(rutil.DefaultLinodeTooManyRequestsErrorRetryDelay))
						Expect(mck.Logs()).To(ContainSubstring("Failed to get default instance configuration"))
					})),
				),
				Call("machine is created", func(ctx context.Context, mck Mock) {
				}),
				OneOf(
					Path(Result("creates a worker machine without disks", func(ctx context.Context, mck Mock) {
						linodeMachine = &infrav1alpha2.LinodeMachine{
							ObjectMeta: metadata,
							Spec: infrav1alpha2.LinodeMachineSpec{
								Type:          nanodePlan,
								Image:         rutil.DefaultMachineControllerLinodeImage,
								Configuration: nil,
							},
							Status: infrav1alpha2.LinodeMachineStatus{},
						}
						getRegion := mck.LinodeClient.EXPECT().
							GetRegion(ctx, gomock.Any()).
							Return(&linodego.Region{Capabilities: []string{"Metadata"}}, nil)
						getImage := mck.LinodeClient.EXPECT().
							GetImage(ctx, gomock.Any()).
							After(getRegion).
							Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
						createInst := mck.LinodeClient.EXPECT().
							CreateInstance(ctx, gomock.Any()).
							After(getImage).
							Return(&linodego.Instance{
								ID:     123,
								IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
								IPv6:   "fd00::",
								Status: linodego.InstanceOffline,
							}, nil)
						mck.LinodeClient.EXPECT().
							OnAfterResponse(gomock.Any()).
							Return()
						bootInst := mck.LinodeClient.EXPECT().
							BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
							After(createInst).
							Return(nil)
						getAddrs := mck.LinodeClient.EXPECT().
							GetInstanceIPAddresses(ctx, 123).
							After(bootInst).
							Return(&linodego.InstanceIPAddressResponse{
								IPv4: &linodego.InstanceIPv4Response{
									Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
									Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
								},
								IPv6: &linodego.InstanceIPv6Response{
									SLAAC: &linodego.InstanceIP{
										Address: "fd00::",
									},
								},
							}, nil)
						mck.LinodeClient.EXPECT().
							ListInstanceConfigs(ctx, 123, gomock.Any()).
							After(getAddrs).
							Return([]linodego.InstanceConfig{{
								Devices: &linodego.InstanceConfigDeviceMap{
									SDA: &linodego.InstanceConfigDevice{DiskID: 100},
								},
							}}, nil)
						_, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).NotTo(HaveOccurred())

						Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
						Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionTrue))
						Expect(linodeMachine.GetCondition(ConditionPreflightBootTriggered).Status).To(Equal(metav1.ConditionTrue))
						Expect(linodeMachine.GetCondition(ConditionPreflightReady).Status).To(Equal(metav1.ConditionTrue))

						Expect(*linodeMachine.Status.InstanceState).To(Equal(linodego.InstanceOffline))
						Expect(*linodeMachine.Spec.ProviderID).To(Equal("linode://123"))
						Expect(linodeMachine.Status.Addresses).To(Equal([]clusterv1.MachineAddress{
							{Type: clusterv1.MachineExternalIP, Address: "172.0.0.2"},
							{Type: clusterv1.MachineExternalIP, Address: "fd00::"},
							{Type: clusterv1.MachineInternalIP, Address: "192.168.0.2"},
						}))
					})),
				),
			),
		),
	)
})

var _ = Describe("machine-update", Ordered, Label("machine", "machine-update"), func() {
	machineName := "machine-update"
	namespace := defaultNamespace
	ownerRef := metav1.OwnerReference{
		Name:       machineName,
		APIVersion: "cluster.x-k8s.io/v1beta1",
		Kind:       "Machine",
		UID:        "00000000-000-0000-0000-000000000000",
	}
	ownerRefs := []metav1.OwnerReference{ownerRef}
	metadata := metav1.ObjectMeta{
		Name:            machineName,
		Namespace:       namespace,
		OwnerReferences: ownerRefs,
	}
	linodeMachine := &infrav1alpha2.LinodeMachine{
		ObjectMeta: metadata,
		Spec: infrav1alpha2.LinodeMachineSpec{
			Region:     "us-ord",
			Type:       nanodePlan,
			Image:      rutil.DefaultMachineControllerLinodeImage,
			ProviderID: new("linode://11111"),
		},
	}
	machineKey := client.ObjectKeyFromObject(linodeMachine)
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Labels:    make(map[string]string),
		},
		Spec: clusterv1.MachineSpec{
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: new("test-bootstrap-secret-2"),
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-bootstrap-secret-2",
			Namespace: namespace,
		},
		Data: map[string][]byte{
			"value": []byte("userdata"),
		},
	}

	linodeCluster := &infrav1alpha2.LinodeCluster{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "test-cluster-2",
			Labels:    make(map[string]string),
		},
		Spec: infrav1alpha2.LinodeClusterSpec{
			ControlPlaneEndpoint: clusterv1.APIEndpoint{
				Port: 6443,
			},
			Region: "us-east",
			Network: infrav1alpha2.NetworkSpec{
				NodeBalancerID:                new(1),
				ApiserverNodeBalancerConfigID: new(2),
			},
		},
	}
	clusterKey := client.ObjectKeyFromObject(linodeCluster)

	ctlrSuite := NewControllerSuite(
		GinkgoT(),
		mock.MockLinodeClient{},
		mock.MockK8sClient{},
	)
	reconciler := LinodeMachineReconciler{}
	mScope := &scope.MachineScope{}

	BeforeAll(func(ctx SpecContext) {
		mScope.Client = k8sClient
		reconciler.Client = k8sClient
		mScope.Cluster = &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-2",
				Namespace: namespace,
			},
			Spec: clusterv1.ClusterSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					Name: "test-cluster-2",
				},
			},
		}
		mScope.Machine = machine
		Expect(k8sClient.Create(ctx, linodeCluster)).To(Succeed())
		Expect(k8sClient.Create(ctx, linodeMachine)).To(Succeed())
		_ = k8sClient.Create(ctx, secret)
	})

	ctlrSuite.BeforeEach(func(ctx context.Context, mck Mock) {
		reconciler.Recorder = mck.Recorder()

		Expect(k8sClient.Get(ctx, machineKey, linodeMachine)).To(Succeed())
		mScope.LinodeMachine = linodeMachine

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper
		Expect(k8sClient.Get(ctx, clusterKey, linodeCluster)).To(Succeed())
		mScope.LinodeCluster = linodeCluster

		mScope.LinodeClient = mck.LinodeClient
	})

	ctlrSuite.Run(
		OneOf(
			Path(
				Call("machine status is not updated because there was an error updating instance", func(ctx context.Context, mck Mock) {
				}),
				OneOf(
					Path(Result("update error", func(ctx context.Context, mck Mock) {
						linodeMachine.Spec.ProviderID = new("linode://foo")
						_, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).To(HaveOccurred())
						Expect(mck.Logs()).To(ContainSubstring("Failed to parse instance ID from provider ID"))
					})),
					Path(Result("update requeues on retryable get error", func(ctx context.Context, mck Mock) {
						linodeMachine.Spec.ProviderID = new("linode://11111")
						linodeMachine.Status.InstanceState = new(linodego.InstanceOffline)
						mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).
							Return(nil, &linodego.Error{Code: http.StatusInternalServerError})
						res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
						Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
					})),
					Path(Result("update does not requeue on nonretryable get error", func(ctx context.Context, mck Mock) {
						linodeMachine.Spec.ProviderID = new("linode://11111")
						linodeMachine.Status.InstanceState = new(linodego.InstanceOffline)
						mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).
							Return(nil, &linodego.Error{Code: http.StatusNotFound})
						res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.IsZero()).To(BeTrue())
					})),
				),
			),
			Path(
				Call("machine status updated", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
						&linodego.Instance{
							ID:      11111,
							IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
							IPv6:    "fd00::",
							Tags:    []string{"test-cluster-2"},
							Status:  linodego.InstanceProvisioning,
							Updated: new(time.Now()),
						}, nil)
					mck.LinodeClient.EXPECT().ListInstanceFirewalls(ctx, 11111, nil).Return(
						[]linodego.Firewall{}, nil)
				}),
				Result("machine status updated", func(ctx context.Context, mck Mock) {
					linodeMachine.Spec.ProviderID = new("linode://11111")
					linodeMachine.Status.InstanceState = new(linodego.InstanceOffline)
					for _, conditionType := range []string{ConditionPreflightCreated, clusterv1.ReadyCondition} {
						linodeMachine.SetCondition(metav1.Condition{
							Type: conditionType, Status: metav1.ConditionFalse, Reason: InsufficientCapacity, Message: "previous create failure",
							LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second)),
						})
					}
					ready := linodeMachine.GetCondition(clusterv1.ReadyCondition).DeepCopy()
					res, err := reconciler.reconcile(ctx, logr.Logger{}, mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(*linodeMachine.Status.InstanceState).To(Equal(linodego.InstanceProvisioning))
					Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerWaitForRunningDelay))
					Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerWaitForRunningDelay+time.Duration(float64(rutil.DefaultMachineControllerWaitForRunningDelay)*rutil.RetryJitterFraction)))
					Expect(k8sClient.Get(ctx, machineKey, linodeMachine)).To(Succeed())
					Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition)).To(Equal(ready))
					mScope.PatchHelper, err = patch.NewHelper(linodeMachine, k8sClient)
					Expect(err).NotTo(HaveOccurred())

					mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
						&linodego.Instance{
							ID:      11111,
							IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
							IPv6:    "fd00::",
							Tags:    []string{"test-cluster-2"},
							Status:  linodego.InstanceRunning,
							Updated: new(time.Now()),
						}, nil)
					res, err = reconciler.reconcile(ctx, logr.Logger{}, mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(k8sClient.Get(ctx, machineKey, linodeMachine)).To(Succeed())
					Expect(*linodeMachine.Status.InstanceState).To(Equal(linodego.InstanceRunning))
					Expect(linodeMachine.GetCondition(clusterv1.ReadyCondition).Status).To(Equal(metav1.ConditionTrue))
					Expect(linodeMachine.Status.Initialization.Provisioned).To(HaveValue(BeTrue()))
				})),
		),
		Path(
			Call("machine tag is updated", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2", "test-tag"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().ListInstanceFirewalls(ctx, 11111, nil).Return(
					[]linodego.Firewall{}, nil)
			}),
			Result("machine tag is updated", func(ctx context.Context, mck Mock) {
				linodeMachine.Spec.ProviderID = new("linode://11111")
				linodeMachine.Status.InstanceState = new(linodego.InstanceRunning)
				linodeMachine.Spec.Tags = []string{"test-tag"}
				_, err := reconciler.reconcile(ctx, logr.Logger{}, mScope)
				Expect(err).NotTo(HaveOccurred())
				Expect(linodeMachine.Status.Tags).To(Equal([]string{"test-tag"}))
			}),
		),
		Path(
			Call("machine firewall is updated", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2", "test-tag"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().ListInstanceFirewalls(ctx, 11111, nil).Return(
					[]linodego.Firewall{
						{ID: 5}, // Instance currently has firewall ID 5
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstanceFirewalls(ctx, 11111, linodego.InstanceFirewallUpdateOptions{
					FirewallIDs: []int{10}, // Update to firewall ID 10
				}).Return(nil, nil)
			}),
			Result("machine firewall is updated", func(ctx context.Context, mck Mock) {
				linodeMachine.Spec.FirewallID = 10 // Set new firewall ID
				_, err := reconciler.reconcile(ctx, logr.Logger{}, mScope)
				Expect(err).NotTo(HaveOccurred())
			}),
		),
		Path(
			Call("linode interface firewall is updated", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2", "test-tag"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().ListInterfaces(ctx, 11111, nil).Return(
					[]linodego.LinodeInterface{
						{ID: 200}, // Instance currently has a single Linode Interface
					}, nil)
				mck.LinodeClient.EXPECT().ListInterfaceFirewalls(ctx, 11111, 200, nil).Return(
					[]linodego.Firewall{
						{ID: 5}, // Interface currently has firewall ID 5 attached
					}, nil)
				mck.LinodeClient.EXPECT().ListFirewallDevices(ctx, 5, nil).Return(
					[]linodego.FirewallDevice{
						{
							ID: 999, // The FirewallDevice ID is distinct from the interface ID
							Entity: linodego.FirewallDeviceEntity{
								ID:   200,
								Type: linodego.FirewallDeviceLinodeInterface,
							},
						},
					}, nil)
				mck.LinodeClient.EXPECT().DeleteFirewallDevice(ctx, 5, 999).Return(nil)
				mck.LinodeClient.EXPECT().CreateFirewallDevice(ctx, 10, linodego.FirewallDeviceCreateOptions{
					Type: linodego.FirewallDeviceLinodeInterface,
					ID:   200,
				}).Return(&linodego.FirewallDevice{}, nil)
			}),
			Result("linode interface firewall is updated", func(ctx context.Context, mck Mock) {
				linodeMachine.Spec.InterfaceGeneration = linodego.GenerationLinode
				linodeMachine.Spec.LinodeInterfaces = []infrav1alpha2.LinodeInterfaceCreateOptions{{}}
				linodeMachine.Spec.FirewallID = 10 // Set new firewall ID
				_, err := reconciler.reconcile(ctx, logr.Logger{}, mScope)
				Expect(err).NotTo(HaveOccurred())

				// Reset the interface fields so subsequent ordered specs aren't affected
				// by the persisted LinodeMachine changes made in this test.
				Expect(k8sClient.Get(ctx, machineKey, linodeMachine)).To(Succeed())
				linodeMachine.Spec.InterfaceGeneration = ""
				linodeMachine.Spec.LinodeInterfaces = nil
				Expect(k8sClient.Update(ctx, linodeMachine)).To(Succeed())
			}),
		),
		Path(
			Call("linode interface firewall is not updated because there was an linode error", func(ctx context.Context, mck Mock) {
				linodeMachine.Spec.InterfaceGeneration = linodego.GenerationLinode
				linodeMachine.Spec.LinodeInterfaces = []infrav1alpha2.LinodeInterfaceCreateOptions{{}}
				mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2", "test-tag"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
			}),
			OneOf(
				Path(Result("list interfaces error", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().ListInterfaces(ctx, 11111, nil).Return(
						nil, &linodego.Error{Code: http.StatusInternalServerError})
					res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerWaitForRunningDelay))
					Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerWaitForRunningDelay+time.Duration(float64(rutil.DefaultMachineControllerWaitForRunningDelay)*rutil.RetryJitterFraction)))
				})),
				Path(Result("list interfaces devices error", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().ListInterfaces(ctx, 11111, nil).Return(
						[]linodego.LinodeInterface{
							{ID: 200}, // Instance currently has a single Linode Interface
						}, nil)
					mck.LinodeClient.EXPECT().ListInterfaceFirewalls(ctx, 11111, 200, nil).Return(
						nil, &linodego.Error{Code: http.StatusInternalServerError})
					res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerWaitForRunningDelay))
					Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerWaitForRunningDelay+time.Duration(float64(rutil.DefaultMachineControllerWaitForRunningDelay)*rutil.RetryJitterFraction)))
				})),
				Path(Result("list firewall devices error does not cause requeue", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().ListInterfaces(ctx, 11111, nil).Return(
						[]linodego.LinodeInterface{
							{ID: 200}, // Instance currently has a single Linode Interface
						}, nil)
					mck.LinodeClient.EXPECT().ListInterfaceFirewalls(ctx, 11111, 200, nil).Return(
						[]linodego.Firewall{
							{ID: 5}, // Interface currently has firewall ID 5 attached
						}, nil)
					mck.LinodeClient.EXPECT().ListFirewallDevices(ctx, 5, nil).Return(
						nil, &linodego.Error{Code: http.StatusInternalServerError})
					mck.LinodeClient.EXPECT().CreateFirewallDevice(ctx, 10, linodego.FirewallDeviceCreateOptions{
						Type: linodego.FirewallDeviceLinodeInterface,
						ID:   200,
					}).Return(&linodego.FirewallDevice{}, nil)

					_, err := reconciler.reconcile(ctx, logr.Logger{}, mScope)
					Expect(err).NotTo(HaveOccurred())
				})),
				Path(Result("delete firewall device error does not cause requeue", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().ListInterfaces(ctx, 11111, nil).Return(
						[]linodego.LinodeInterface{
							{ID: 200}, // Instance currently has a single Linode Interface
						}, nil)
					mck.LinodeClient.EXPECT().ListInterfaceFirewalls(ctx, 11111, 200, nil).Return(
						[]linodego.Firewall{
							{ID: 5}, // Interface currently has firewall ID 5 attached
						}, nil)
					mck.LinodeClient.EXPECT().ListFirewallDevices(ctx, 5, nil).Return(
						[]linodego.FirewallDevice{
							{
								ID: 999, // The FirewallDevice ID is distinct from the interface ID
								Entity: linodego.FirewallDeviceEntity{
									ID:   200,
									Type: linodego.FirewallDeviceLinodeInterface,
								},
							},
						}, nil)
					mck.LinodeClient.EXPECT().DeleteFirewallDevice(ctx, 5, 999).Return(&linodego.Error{Code: http.StatusInternalServerError})
					mck.LinodeClient.EXPECT().CreateFirewallDevice(ctx, 10, linodego.FirewallDeviceCreateOptions{
						Type: linodego.FirewallDeviceLinodeInterface,
						ID:   200,
					}).Return(&linodego.FirewallDevice{}, nil)

					_, err := reconciler.reconcile(ctx, logr.Logger{}, mScope)
					Expect(err).NotTo(HaveOccurred())
				})),
				Path(Result("list and delete firewall devices error does not cause requeue but create devices error does", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().ListInterfaces(ctx, 11111, nil).Return(
						[]linodego.LinodeInterface{
							{ID: 200}, // Instance currently has a single Linode Interface
						}, nil)
					mck.LinodeClient.EXPECT().ListInterfaceFirewalls(ctx, 11111, 200, nil).Return(
						[]linodego.Firewall{
							{ID: 5}, // Interface currently has firewall ID 5 attached
						}, nil)
					mck.LinodeClient.EXPECT().ListFirewallDevices(ctx, 5, nil).Return(
						nil, &linodego.Error{Code: http.StatusInternalServerError})
					mck.LinodeClient.EXPECT().CreateFirewallDevice(ctx, 10, linodego.FirewallDeviceCreateOptions{
						Type: linodego.FirewallDeviceLinodeInterface,
						ID:   200,
					}).Return(nil, &linodego.Error{Code: http.StatusInternalServerError})

					res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
					Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
				})),
			),
		),
		Path(
			Call("machine firewall update applied when multiple firewall already attached", func(ctx context.Context, mck Mock) {
				// Reset the interface fields so subsequent ordered specs aren't affected
				// by the persisted LinodeMachine changes made in this test.
				Expect(k8sClient.Get(ctx, machineKey, linodeMachine)).To(Succeed())
				linodeMachine.Spec.InterfaceGeneration = ""
				linodeMachine.Spec.LinodeInterfaces = nil
				Expect(k8sClient.Update(ctx, linodeMachine)).To(Succeed())
				mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2", "test-tag"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().ListInstanceFirewalls(ctx, 11111, nil).Return(
					[]linodego.Firewall{
						{ID: 10}, // Instance already has the desired firewall ID 10
						{ID: 15}, // Additional firewall
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstanceFirewalls(ctx, 11111, linodego.InstanceFirewallUpdateOptions{
					FirewallIDs: []int{10}, // Update to firewall ID 10
				}).Return(nil, nil)
			}),
			Result("machine firewall update skipped when firewall already attached", func(ctx context.Context, mck Mock) {
				linodeMachine.Spec.FirewallID = 10 // Firewall ID already attached
				_, err := reconciler.reconcile(ctx, logr.Logger{}, mScope)
				Expect(err).NotTo(HaveOccurred())
			}),
		),
		Path(
			Call("machine firewall update called even when FirewallID is zero", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2", "test-tag"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().ListInstanceFirewalls(ctx, 11111, nil).Return(
					[]linodego.Firewall{
						{ID: 5}, // Instance has existing firewall
					}, nil)
				// UpdateInstanceFirewalls WILL be called since 0 is not in the attachedFirewalls list
				mck.LinodeClient.EXPECT().UpdateInstanceFirewalls(ctx, 11111, linodego.InstanceFirewallUpdateOptions{
					FirewallIDs: []int{},
				}).Return(nil, nil)
			}),
			Result("machine firewall gets cleared when firewallID is set to 0", func(ctx context.Context, mck Mock) {
				linodeMachine.Spec.FirewallID = 0
				_, err := reconciler.reconcile(ctx, logr.Logger{}, mScope)
				Expect(err).NotTo(HaveOccurred())
			}),
		),
		Path(
			Call("machine firewall update applied when FirewallID is zero but FirewallRef is set", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2", "test-tag"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().ListInstanceFirewalls(ctx, 11111, nil).Return(
					[]linodego.Firewall{}, nil)
				mck.LinodeClient.EXPECT().UpdateInstanceFirewalls(ctx, 11111, linodego.InstanceFirewallUpdateOptions{
					FirewallIDs: []int{20}, // Update to firewall ID 20 from firewall ref
				}).Return(nil, nil)
			}),
			Result("machine firewall updates to FirewallID from FirewallRef", func(ctx context.Context, mck Mock) {
				linodeFirewall := &infrav1alpha2.LinodeFirewall{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-firewall-ref",
						Namespace: namespace,
					},
					Spec: infrav1alpha2.LinodeFirewallSpec{
						FirewallID: new(20),
						Enabled:    true,
					},
				}
				Expect(k8sClient.Create(ctx, linodeFirewall)).To(Succeed())
				linodeFirewall.Status.Ready = true
				Expect(k8sClient.Status().Update(ctx, linodeFirewall)).To(Succeed())

				linodeMachine.Spec.FirewallID = 0 // No firewall ID explicitly set
				linodeMachine.Spec.FirewallRef = &corev1.ObjectReference{
					Name:      "test-firewall-ref",
					Namespace: namespace,
				}
				_, err = reconciler.reconcile(ctx, logr.Logger{}, mScope)
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Delete(ctx, linodeFirewall)).To(Succeed())
			}),
		),
		Path(
			Call("machine firewall fails to get FirewallID from FirewallRef", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
					&linodego.Instance{
						ID:      11111,
						IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
						IPv6:    "fd00::",
						Tags:    []string{"test-cluster-2", "test-tag"},
						Status:  linodego.InstanceRunning,
						Updated: new(time.Now()),
					}, nil)
				mck.LinodeClient.EXPECT().ListInstanceFirewalls(ctx, 11111, nil).Return(
					[]linodego.Firewall{}, nil)
			}),
			Result("machine firewall update error requeues", func(ctx context.Context, mck Mock) {
				linodeMachine.Spec.FirewallID = 0 // No firewall ID explicitly set
				linodeMachine.Spec.FirewallRef = &corev1.ObjectReference{
					Name:      "test-firewall-ref",
					Namespace: namespace,
				} // this firewall does not exist
				res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
				Expect(err).NotTo(HaveOccurred())
				Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
				Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
				Expect(mck.Logs()).To(ContainSubstring("Failed to fetch LinodeFirewall"))

				// Reset FirewallRef so subsequent ordered specs aren't affected by this
				// nonexistent reference persisted on the LinodeMachine.
				Expect(k8sClient.Get(ctx, machineKey, linodeMachine)).To(Succeed())
				linodeMachine.Spec.FirewallRef = nil
				Expect(k8sClient.Update(ctx, linodeMachine)).To(Succeed())
			}),
		),
		OneOf(
			Path(
				Call("machine firewall list fails", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
						&linodego.Instance{
							ID:      11111,
							IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
							IPv6:    "fd00::",
							Tags:    []string{"test-cluster-2"},
							Status:  linodego.InstanceRunning,
							Updated: new(time.Now()),
						}, nil)
					mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
						&linodego.Instance{
							ID:      11111,
							IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
							IPv6:    "fd00::",
							Tags:    []string{"test-cluster-2", "test-tag"},
							Status:  linodego.InstanceRunning,
							Updated: new(time.Now()),
						}, nil)
					mck.LinodeClient.EXPECT().ListInstanceFirewalls(ctx, 11111, nil).Return(
						nil, &linodego.Error{Code: http.StatusInternalServerError})
				}),
				Result("machine firewall list error requeues", func(ctx context.Context, mck Mock) {
					linodeMachine.Spec.FirewallID = 10
					res, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerWaitForRunningDelay))
					Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerWaitForRunningDelay+time.Duration(float64(rutil.DefaultMachineControllerWaitForRunningDelay)*rutil.RetryJitterFraction)))
					Expect(mck.Logs()).To(ContainSubstring("Failed to list firewalls for Linode instance"))
				}),
			),
			Path(
				Call("machine firewall update fails", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetInstance(ctx, 11111).Return(
						&linodego.Instance{
							ID:      11111,
							IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
							IPv6:    "fd00::",
							Tags:    []string{"test-cluster-2"},
							Status:  linodego.InstanceRunning,
							Updated: new(time.Now()),
						}, nil)
					mck.LinodeClient.EXPECT().UpdateInstance(ctx, 11111, gomock.Any()).Return(
						&linodego.Instance{
							ID:      11111,
							IPv4:    []net.IP{net.IPv4(192, 168, 0, 2)},
							IPv6:    "fd00::",
							Tags:    []string{"test-cluster-2", "test-tag"},
							Status:  linodego.InstanceRunning,
							Updated: new(time.Now()),
						}, nil)
					mck.LinodeClient.EXPECT().ListInstanceFirewalls(ctx, 11111, nil).Return(
						[]linodego.Firewall{
							{ID: 5}, // Instance currently has firewall ID 5
						}, nil)
					mck.LinodeClient.EXPECT().UpdateInstanceFirewalls(ctx, 11111, linodego.InstanceFirewallUpdateOptions{
						FirewallIDs: []int{10},
					}).Return(nil, &linodego.Error{Code: http.StatusBadRequest})
				}),
				Result("machine firewall update error requeues", func(ctx context.Context, mck Mock) {
					linodeMachine.Spec.FirewallID = 10
					_, err := reconciler.reconcile(ctx, mck.Logger(), mScope)
					Expect(err).To(HaveOccurred())
					Expect(mck.Logs()).To(ContainSubstring("Failed to update firewalls for Linode instance"))
				}),
			),
		),
	)
})

var _ = Describe("machine-delete", Ordered, Label("machine", "machine-delete"), func() {
	machineName := "cluster-delete"
	namespace := "default"
	ownerRef := metav1.OwnerReference{
		Name:       machineName,
		APIVersion: "cluster.x-k8s.io/v1beta1",
		Kind:       "Machine",
		UID:        "00000000-000-0000-0000-000000000000",
	}
	ownerRefs := []metav1.OwnerReference{ownerRef}
	metadata := metav1.ObjectMeta{
		Name:              machineName,
		Namespace:         namespace,
		OwnerReferences:   ownerRefs,
		DeletionTimestamp: &metav1.Time{Time: time.Now()},
	}

	linodeCluster := &infrav1alpha2.LinodeCluster{
		ObjectMeta: metadata,
		Spec: infrav1alpha2.LinodeClusterSpec{
			Region:  "us-ord",
			Network: infrav1alpha2.NetworkSpec{},
		},
	}
	providerID := "linode://12345"
	linodeMachine := &infrav1alpha2.LinodeMachine{
		ObjectMeta: metadata,
		Spec: infrav1alpha2.LinodeMachineSpec{
			ProviderID: &providerID,
		},
	}
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Labels:    make(map[string]string),
		},
		Spec: clusterv1.MachineSpec{
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: new("test-bootstrap-secret"),
			},
		},
	}

	ctlrSuite := NewControllerSuite(
		GinkgoT(),
		mock.MockLinodeClient{},
		mock.MockK8sClient{},
	)
	reconciler := LinodeMachineReconciler{}

	mScope := &scope.MachineScope{
		LinodeCluster: linodeCluster,
		LinodeMachine: linodeMachine,
		Machine:       machine,
	}

	ctlrSuite.BeforeEach(func(ctx context.Context, mck Mock) {
		reconciler.Recorder = mck.Recorder()
		mScope.LinodeMachine = linodeMachine
		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper
		mScope.LinodeCluster = linodeCluster
		mScope.LinodeClient = mck.LinodeClient
		reconciler.Client = mck.K8sClient
	})

	// restoreMachine undoes the changes made by the paths that exercise a machine without a provider ID.
	restoreMachine := func() {
		linodeMachine.Spec.ProviderID = &providerID
		controllerutil.RemoveFinalizer(linodeMachine, infrav1alpha2.MachineFinalizer)
	}

	ctlrSuite.Run(
		OneOf(
			Path(
				Call("machine is not deleted because there was an error deleting instance", func(ctx context.Context, mck Mock) {
				}),
				OneOf(
					Path(Result("delete error", func(ctx context.Context, mck Mock) {
						tmpProviderID := linodeMachine.Spec.ProviderID
						linodeMachine.Spec.ProviderID = new("linode://foo")
						_, err := reconciler.reconcileDelete(ctx, mck.Logger(), mScope)
						Expect(err).To(HaveOccurred())
						Expect(mck.Logs()).To(ContainSubstring("Failed to parse instance ID from provider ID"))
						linodeMachine.Spec.ProviderID = tmpProviderID

					})),
					Path(Result("delete requeues", func(ctx context.Context, mck Mock) {
						linodeMachine.DeletionTimestamp = &metav1.Time{Time: time.Now()}
						mck.LinodeClient.EXPECT().DeleteInstance(gomock.Any(), gomock.Any()).
							Return(&linodego.Error{Code: http.StatusBadGateway})
						res, err := reconciler.reconcileDelete(ctx, mck.Logger(), mScope)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
						Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
						Expect(mck.Logs()).To(ContainSubstring("re-queuing Linode instance deletion"))
					})),
				),
			),
			Path(
				Call("machine deleted", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().DeleteInstance(gomock.Any(), gomock.Any()).Return(nil)
				}),
				Result("machine deleted", func(ctx context.Context, mck Mock) {
					reconciler.Client = mck.K8sClient
					_, err := reconciler.reconcileDelete(ctx, logr.Logger{}, mScope)
					Expect(err).NotTo(HaveOccurred())
				})),
			Path(
				Call("machine without provider ID has an orphaned instance", func(ctx context.Context, mck Mock) {
					linodeMachine.Spec.ProviderID = nil
					mck.LinodeClient.EXPECT().ListInstances(gomock.Any(), gomock.Any()).
						Return([]linodego.Instance{{ID: 12345}}, nil)
					mck.LinodeClient.EXPECT().DeleteInstance(gomock.Any(), 12345).
						Return(nil)
				}),
				Result("orphaned instance is deleted", func(ctx context.Context, mck Mock) {
					_, err := reconciler.reconcileDelete(ctx, mck.Logger(), mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(linodeMachine.Spec.ProviderID).To(BeNil())
					linodeMachine.Spec.ProviderID = &providerID
				}),
			),
			Path(
				Call("no orphaned instance found because the lookup fails", func(ctx context.Context, mck Mock) {
					linodeMachine.Spec.ProviderID = nil
					controllerutil.AddFinalizer(linodeMachine, infrav1alpha2.MachineFinalizer)
					mck.LinodeClient.EXPECT().ListInstances(gomock.Any(), gomock.Any()).
						Return(nil, &linodego.Error{Code: http.StatusBadGateway})
				}),
				Result("lookup fails and reconcile requeues", func(ctx context.Context, mck Mock) {
					defer restoreMachine()
					res, err := reconciler.reconcileDelete(ctx, mck.Logger(), mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
					Expect(res.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
					Expect(controllerutil.ContainsFinalizer(linodeMachine, infrav1alpha2.MachineFinalizer)).To(BeTrue())
				}),
			),
			Path(
				Call("no instance is found in the list", func(ctx context.Context, mck Mock) {
					linodeMachine.Spec.ProviderID = nil
					controllerutil.AddFinalizer(linodeMachine, infrav1alpha2.MachineFinalizer)
					// DeleteInstance is intentionally not mocked: any call to it fails the test.
					mck.LinodeClient.EXPECT().ListInstances(gomock.Any(), gomock.Any()).
						Return([]linodego.Instance{}, nil)
				}),
				Result("nothing is deleted and finalizer is removed", func(ctx context.Context, mck Mock) {
					defer restoreMachine()
					res, err := reconciler.reconcileDelete(ctx, mck.Logger(), mScope)
					Expect(err).NotTo(HaveOccurred())
					Expect(res).To(Equal(ctrl.Result{}))
					Expect(mck.Logs()).NotTo(ContainSubstring("Found orphaned instance, deleting"))
					Expect(controllerutil.ContainsFinalizer(linodeMachine, infrav1alpha2.MachineFinalizer)).To(BeFalse())
				}),
			),
		),
	)
})

var _ = Describe("machine in PlacementGroup", Label("machine", "placementGroup"), func() {
	var machine clusterv1.Machine
	var linodeMachine infrav1alpha2.LinodeMachine
	var secret corev1.Secret
	var linodePlacementGroup infrav1alpha2.LinodePlacementGroup
	var linodeFirewall infrav1alpha2.LinodeFirewall

	var mockCtrl *gomock.Controller
	var testLogs *bytes.Buffer
	var logger logr.Logger

	cluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mock",
			Namespace: defaultNamespace,
		},
	}

	linodeCluster := infrav1alpha2.LinodeCluster{
		Spec: infrav1alpha2.LinodeClusterSpec{
			Region: "us-ord",
			Network: infrav1alpha2.NetworkSpec{
				LoadBalancerType:    "dns",
				DNSRootDomain:       "lkedevs.net",
				DNSUniqueIdentifier: "abc123",
				DNSTTLSec:           30,
			},
		},
	}

	recorder := events.NewFakeRecorder(10)

	BeforeEach(func(ctx SpecContext) {
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret",
				Namespace: defaultNamespace,
			},
			Data: map[string][]byte{
				"value": []byte("userdata"),
			},
		}
		Expect(k8sClient.Create(ctx, &secret)).To(Succeed())

		machine = clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: defaultNamespace,
				Labels:    make(map[string]string),
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("bootstrap-secret"),
				},
			},
		}

		linodePlacementGroup = infrav1alpha2.LinodePlacementGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-pg",
				Namespace: defaultNamespace,
				UID:       "5123122",
			},
			Spec: infrav1alpha2.LinodePlacementGroupSpec{
				PGID:                 new(1),
				Region:               "us-ord",
				PlacementGroupPolicy: "strict",
				PlacementGroupType:   "anti_affinity:local",
			},
			Status: infrav1alpha2.LinodePlacementGroupStatus{
				Ready: true,
			},
		}
		Expect(k8sClient.Create(ctx, &linodePlacementGroup)).To(Succeed())

		linodeFirewall = infrav1alpha2.LinodeFirewall{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-fw",
				Namespace: defaultNamespace,
				UID:       "5123123",
			},
			Spec: infrav1alpha2.LinodeFirewallSpec{
				FirewallID: new(2),
				Enabled:    true,
			},
			Status: infrav1alpha2.LinodeFirewallStatus{
				Ready: true,
			},
		}
		Expect(k8sClient.Create(ctx, &linodeFirewall)).To(Succeed())

		linodeMachine = infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				ProviderID: new("linode://0"),
				Type:       nanodePlan,
				Image:      rutil.DefaultMachineControllerLinodeImage,
				PlacementGroupRef: &corev1.ObjectReference{
					Namespace: defaultNamespace,
					Name:      "test-pg",
				},
				FirewallRef: &corev1.ObjectReference{
					Namespace: defaultNamespace,
					Name:      "test-fw",
				},
			},
		}

		mockCtrl = gomock.NewController(GinkgoT())
		testLogs = &bytes.Buffer{}
		logger = zap.New(
			zap.WriteTo(GinkgoWriter),
			zap.WriteTo(testLogs),
			zap.UseDevMode(true),
		)
	})

	AfterEach(func(ctx SpecContext) {
		Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())

		mockCtrl.Finish()
		for len(recorder.Events) > 0 {
			<-recorder.Events
		}
	})

	It("creates an instance in a PlacementGroup with a firewall", func(ctx SpecContext) {
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)

		lpgController := common.NewControllerFor(&LinodePlacementGroupReconciler{
			Recorder: recorder,
		}).WithClientForTest(k8sClient).WithNewScopeForTest(pgTestNewScopeFunc(mockLinodeClient))
		_, err = lpgController.Reconcile(ctx, &linodePlacementGroup)
		Expect(err).NotTo(HaveOccurred())

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		createOpts, err := newCreateConfig(ctx, &mScope, gzipCompressionFlag, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(createOpts).NotTo(BeNil())
		Expect(createOpts.PlacementGroup.ID).To(Equal(1))
		Expect(createOpts.FirewallID).To(Equal(2))
	})
})

var _ = Describe("machine in VPC", Label("machine", "VPC"), Ordered, func() {
	var machine clusterv1.Machine
	var secret corev1.Secret
	var linodeVPC infrav1alpha2.LinodeVPC

	var mockCtrl *gomock.Controller
	var testLogs *bytes.Buffer
	var logger logr.Logger

	cluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mock",
			Namespace: defaultNamespace,
		},
	}

	linodeCluster := infrav1alpha2.LinodeCluster{
		Spec: infrav1alpha2.LinodeClusterSpec{
			Region: "us-ord",
			Network: infrav1alpha2.NetworkSpec{
				LoadBalancerType:    "dns",
				DNSRootDomain:       "lkedevs.net",
				DNSUniqueIdentifier: "abc123",
				DNSTTLSec:           30,
				SubnetName:          "test",
			},
			VPCRef: &corev1.ObjectReference{
				Namespace: "default",
				Kind:      "LinodeVPC",
				Name:      "test-cluster",
			},
		},
	}

	recorder := events.NewFakeRecorder(10)

	BeforeEach(func(ctx SpecContext) {
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret",
				Namespace: defaultNamespace,
			},
			Data: map[string][]byte{
				"value": []byte("userdata"),
			},
		}
		Expect(k8sClient.Create(ctx, &secret)).To(Succeed())

		machine = clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: defaultNamespace,
				Labels:    make(map[string]string),
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("bootstrap-secret"),
				},
			},
		}

		linodeVPC = infrav1alpha2.LinodeVPC{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: defaultNamespace,
				UID:       "5123122",
			},
			Spec: infrav1alpha2.LinodeVPCSpec{
				VPCID:  new(1),
				Region: "us-ord",
				Subnets: []infrav1alpha2.VPCSubnetCreateOptions{
					{
						IPv4:     "10.0.0.0/8",
						SubnetID: 1,
						Label:    "test",
					},
				},
			},
			Status: infrav1alpha2.LinodeVPCStatus{
				Ready: true,
			},
		}
		Expect(k8sClient.Create(ctx, &linodeVPC)).To(Succeed())

		mockCtrl = gomock.NewController(GinkgoT())
		testLogs = &bytes.Buffer{}
		logger = zap.New(
			zap.WriteTo(GinkgoWriter),
			zap.WriteTo(testLogs),
			zap.UseDevMode(true),
		)
	})

	AfterEach(func(ctx SpecContext) {
		Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())
		var currentVPC infrav1alpha2.LinodeVPC
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &currentVPC)).To(Succeed())
		currentVPC.Finalizers = nil

		Expect(k8sClient.Update(ctx, &currentVPC)).To(Succeed())

		Expect(k8sClient.Delete(ctx, &currentVPC)).To(Succeed())

		mockCtrl.Finish()
		for len(recorder.Events) > 0 {
			<-recorder.Events
		}
	})

	It("creates an instance with vpc", func(ctx SpecContext) {
		linodeMachine := infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				ProviderID: new("linode://0"),
				Type:       nanodePlan,
				Interfaces: []infrav1alpha2.InstanceConfigInterfaceCreateOptions{
					{
						Primary: true,
					},
				},
				InterfaceGeneration: linodego.GenerationLegacyConfig,
			},
		}
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		mockLinodeClient.EXPECT().
			ListVPCs(ctx, gomock.Any()).
			Return([]linodego.VPC{}, nil)
		mockLinodeClient.EXPECT().
			CreateVPC(ctx, gomock.Any()).
			Return(&linodego.VPC{ID: 1, Subnets: []linodego.VPCSubnet{{
				ID:    1,
				Label: "test",
				IPv4:  "10.0.0.0/24",
			}}}, nil)

		lvpcController := common.NewControllerFor(&LinodeVPCReconciler{
			Recorder: recorder,
		}).WithClientForTest(k8sClient).WithNewScopeForTest(vpcTestNewScopeFunc(mockLinodeClient))
		_, err := lvpcController.Reconcile(ctx, &linodeVPC)
		Expect(err).NotTo(HaveOccurred())

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		createOpts, err := newCreateConfig(ctx, &mScope, gzipCompressionFlag, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(createOpts).NotTo(BeNil())
		Expect(createOpts.Interfaces).To(Equal([]linodego.InstanceConfigInterfaceCreateOptions{
			{
				Purpose:  linodego.InterfacePurposeVPC,
				Primary:  true,
				SubnetID: new(1),
				IPv4:     &linodego.VPCIPv4CreateOptions{NAT1To1: new("any")},
			},
			{
				Primary: true,
			},
		}))
	})
	It("creates an instance with pre defined vpc interface", func(ctx SpecContext) {
		linodeMachine := infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				ProviderID: new("linode://0"),
				Type:       nanodePlan,
				Interfaces: []infrav1alpha2.InstanceConfigInterfaceCreateOptions{
					{
						Purpose: linodego.InterfacePurposeVPC,
						IPv4:    &infrav1alpha2.VPCIPv4{NAT1To1: "any"},
						Primary: false,
					},
					{
						Purpose: linodego.InterfacePurposePublic,
						Primary: true,
					},
				},
			},
		}
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		mockLinodeClient.EXPECT().
			ListVPCs(ctx, gomock.Any()).
			Return([]linodego.VPC{}, nil)
		mockLinodeClient.EXPECT().
			CreateVPC(ctx, gomock.Any()).
			Return(&linodego.VPC{ID: 1, Subnets: []linodego.VPCSubnet{{
				ID:    1,
				Label: "test",
				IPv4:  "10.0.0.0/24",
			}}}, nil)

		lvpcController := common.NewControllerFor(&LinodeVPCReconciler{
			Recorder: recorder,
		}).WithClientForTest(k8sClient).WithNewScopeForTest(vpcTestNewScopeFunc(mockLinodeClient))
		_, err = lvpcController.Reconcile(ctx, &linodeVPC)
		Expect(err).NotTo(HaveOccurred())

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		createOpts, err := newCreateConfig(ctx, &mScope, gzipCompressionFlag, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(createOpts).NotTo(BeNil())
		Expect(createOpts.Interfaces).To(Equal([]linodego.InstanceConfigInterfaceCreateOptions{
			{
				Purpose:  linodego.InterfacePurposeVPC,
				Primary:  false,
				SubnetID: new(1),
				IPv4: &linodego.VPCIPv4CreateOptions{
					NAT1To1: new("any"),
				},
			},
			{
				Purpose: linodego.InterfacePurposePublic,
				Primary: true,
			}}))
	})
	It("creates an instance with vpc with a specific subnet", func(ctx SpecContext) {
		linodeMachine := infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				ProviderID: new("linode://0"),
				Type:       nanodePlan,
				Interfaces: []infrav1alpha2.InstanceConfigInterfaceCreateOptions{
					{
						Primary: true,
					},
				},
			},
		}
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		mockLinodeClient.EXPECT().
			ListVPCs(ctx, gomock.Any()).
			Return([]linodego.VPC{}, nil)
		mockLinodeClient.EXPECT().
			CreateVPC(ctx, gomock.Any()).
			Return(&linodego.VPC{ID: 1, Subnets: []linodego.VPCSubnet{{
				ID:    1,
				Label: "primary",
				IPv4:  "192.16.0.0/24",
			},
				{
					ID:    27,
					Label: "test",
					IPv4:  "10.0.0.0/24",
				},
			}}, nil)

		lvpcController := common.NewControllerFor(&LinodeVPCReconciler{
			Recorder: recorder,
		}).WithClientForTest(k8sClient).WithNewScopeForTest(vpcTestNewScopeFunc(mockLinodeClient))
		_, err := lvpcController.Reconcile(ctx, &linodeVPC)
		Expect(err).NotTo(HaveOccurred())

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		createOpts, err := newCreateConfig(ctx, &mScope, gzipCompressionFlag, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(createOpts).NotTo(BeNil())
		Expect(createOpts.Interfaces).To(Equal([]linodego.InstanceConfigInterfaceCreateOptions{
			{
				Purpose:  linodego.InterfacePurposeVPC,
				Primary:  true,
				SubnetID: new(27),
				IPv4:     &linodego.VPCIPv4CreateOptions{NAT1To1: new("any")},
			},
			{
				Primary: true,
			},
		}))
	})
})

var _ = Describe("machine in VPC with new network interfaces", Label("machine", "newNetworkInterfaces", "VPC"), Ordered, func() {
	var machine clusterv1.Machine
	var secret corev1.Secret
	var linodeVPC infrav1alpha2.LinodeVPC

	var mockCtrl *gomock.Controller
	var testLogs *bytes.Buffer
	var logger logr.Logger

	cluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mock",
			Namespace: defaultNamespace,
		},
	}

	linodeCluster := infrav1alpha2.LinodeCluster{
		Spec: infrav1alpha2.LinodeClusterSpec{
			Region: "us-ord",
			Network: infrav1alpha2.NetworkSpec{
				LoadBalancerType:    "dns",
				DNSRootDomain:       "lkedevs.net",
				DNSUniqueIdentifier: "abc123",
				DNSTTLSec:           30,
				SubnetName:          "test",
			},
			VPCRef: &corev1.ObjectReference{
				Namespace: "default",
				Kind:      "LinodeVPC",
				Name:      "test-cluster",
			},
		},
	}

	recorder := events.NewFakeRecorder(10)

	BeforeEach(func(ctx SpecContext) {
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret",
				Namespace: defaultNamespace,
			},
			Data: map[string][]byte{
				"value": []byte("userdata"),
			},
		}
		Expect(k8sClient.Create(ctx, &secret)).To(Succeed())

		machine = clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: defaultNamespace,
				Labels:    make(map[string]string),
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("bootstrap-secret"),
				},
			},
		}

		linodeVPC = infrav1alpha2.LinodeVPC{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: defaultNamespace,
				UID:       "5123122",
			},
			Spec: infrav1alpha2.LinodeVPCSpec{
				VPCID:  new(1),
				Region: "us-ord",
				Subnets: []infrav1alpha2.VPCSubnetCreateOptions{
					{
						IPv4:     "10.0.0.0/8",
						SubnetID: 1,
						Label:    "test",
					},
				},
			},
			Status: infrav1alpha2.LinodeVPCStatus{
				Ready: true,
			},
		}
		Expect(k8sClient.Create(ctx, &linodeVPC)).To(Succeed())

		mockCtrl = gomock.NewController(GinkgoT())
		testLogs = &bytes.Buffer{}
		logger = zap.New(
			zap.WriteTo(GinkgoWriter),
			zap.WriteTo(testLogs),
			zap.UseDevMode(true),
		)
	})

	AfterEach(func(ctx SpecContext) {
		Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())
		var currentVPC infrav1alpha2.LinodeVPC
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &currentVPC)).To(Succeed())
		currentVPC.Finalizers = nil

		Expect(k8sClient.Update(ctx, &currentVPC)).To(Succeed())

		Expect(k8sClient.Delete(ctx, &currentVPC)).To(Succeed())

		mockCtrl.Finish()
		for len(recorder.Events) > 0 {
			<-recorder.Events
		}
	})

	It("creates an instance with vpc", func(ctx SpecContext) {
		linodeMachine := infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				ProviderID:          new("linode://0"),
				Type:                nanodePlan,
				InterfaceGeneration: linodego.GenerationLinode,
			},
		}
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		mockLinodeClient.EXPECT().
			ListVPCs(ctx, gomock.Any()).
			Return([]linodego.VPC{}, nil)
		mockLinodeClient.EXPECT().
			CreateVPC(ctx, gomock.Any()).
			Return(&linodego.VPC{ID: 1, Subnets: []linodego.VPCSubnet{{
				ID:    1,
				Label: "test",
				IPv4:  "10.0.0.0/24",
			}}}, nil)

		lvpcController := common.NewControllerFor(&LinodeVPCReconciler{
			Recorder: recorder,
		}).WithClientForTest(k8sClient).WithNewScopeForTest(vpcTestNewScopeFunc(mockLinodeClient))
		_, err := lvpcController.Reconcile(ctx, &linodeVPC)
		Expect(err).NotTo(HaveOccurred())

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		createOpts, err := newCreateConfig(ctx, &mScope, gzipCompressionFlag, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(createOpts).NotTo(BeNil())
		Expect(createOpts.LinodeInstanceInterfaces).To(Equal([]linodego.LinodeInstanceInterfaceCreateOptions{
			{
				LinodeInterfaceCreateOptions: linodego.LinodeInterfaceCreateOptions{
					VPC: &linodego.VPCInterfaceCreateOptions{
						SubnetID: 1,
						IPv4: &linodego.VPCInterfaceIPv4CreateOptions{
							Addresses: []linodego.VPCInterfaceIPv4AddressCreateOptions{{
								NAT1To1Address: new("auto"),
								Primary:        new(true),
								Address:        new("auto"),
							}},
						},
					},
				},
			},
		}))
	})
	It("creates an instance with pre defined vpc interface", func(ctx SpecContext) {
		linodeMachine := infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				ProviderID:          new("linode://0"),
				Type:                nanodePlan,
				InterfaceGeneration: linodego.GenerationLinode,
			},
		}
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		mockLinodeClient.EXPECT().
			ListVPCs(ctx, gomock.Any()).
			Return([]linodego.VPC{}, nil)
		mockLinodeClient.EXPECT().
			CreateVPC(ctx, gomock.Any()).
			Return(&linodego.VPC{ID: 1, Subnets: []linodego.VPCSubnet{{
				ID:    1,
				Label: "test",
				IPv4:  "10.0.0.0/24",
			}}}, nil)

		lvpcController := common.NewControllerFor(&LinodeVPCReconciler{
			Recorder: recorder,
		}).WithClientForTest(k8sClient).WithNewScopeForTest(vpcTestNewScopeFunc(mockLinodeClient))
		_, err := lvpcController.Reconcile(ctx, &linodeVPC)
		Expect(err).NotTo(HaveOccurred())

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		createOpts, err := newCreateConfig(ctx, &mScope, gzipCompressionFlag, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(createOpts).NotTo(BeNil())
		Expect(createOpts.LinodeInstanceInterfaces).To(Equal([]linodego.LinodeInstanceInterfaceCreateOptions{
			{
				LinodeInterfaceCreateOptions: linodego.LinodeInterfaceCreateOptions{
					VPC: &linodego.VPCInterfaceCreateOptions{
						SubnetID: 1,
						IPv4: &linodego.VPCInterfaceIPv4CreateOptions{
							Addresses: []linodego.VPCInterfaceIPv4AddressCreateOptions{{
								NAT1To1Address: new("auto"),
								Primary:        new(true),
								Address:        new("auto"),
							}},
						},
					},
				},
			},
		}))
	})
	It("creates an instance with vpc with a specific subnet", func(ctx SpecContext) {
		linodeMachine := infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				ProviderID:          new("linode://0"),
				Type:                nanodePlan,
				InterfaceGeneration: linodego.GenerationLinode,
			},
		}
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		mockLinodeClient.EXPECT().
			ListVPCs(ctx, gomock.Any()).
			Return([]linodego.VPC{}, nil)
		mockLinodeClient.EXPECT().
			CreateVPC(ctx, gomock.Any()).
			Return(&linodego.VPC{ID: 1, Subnets: []linodego.VPCSubnet{{
				ID:    1,
				Label: "primary",
				IPv4:  "192.16.0.0/24",
			},
				{
					ID:    27,
					Label: "test",
					IPv4:  "10.0.0.0/24",
				},
			}}, nil)

		lvpcController := common.NewControllerFor(&LinodeVPCReconciler{
			Recorder: recorder,
		}).WithClientForTest(k8sClient).WithNewScopeForTest(vpcTestNewScopeFunc(mockLinodeClient))
		_, err := lvpcController.Reconcile(ctx, &linodeVPC)
		Expect(err).NotTo(HaveOccurred())

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		createOpts, err := newCreateConfig(ctx, &mScope, gzipCompressionFlag, logger)
		Expect(err).NotTo(HaveOccurred())
		Expect(createOpts).NotTo(BeNil())
		Expect(createOpts.LinodeInstanceInterfaces).To(Equal([]linodego.LinodeInstanceInterfaceCreateOptions{
			{
				LinodeInterfaceCreateOptions: linodego.LinodeInterfaceCreateOptions{
					VPC: &linodego.VPCInterfaceCreateOptions{
						SubnetID: 27,
						IPv4: &linodego.VPCInterfaceIPv4CreateOptions{
							Addresses: []linodego.VPCInterfaceIPv4AddressCreateOptions{{
								NAT1To1Address: new("auto"),
								Primary:        new(true),
								Address:        new("auto"),
							}},
						},
					},
				},
			},
		}))
	})
})

var _ = Describe("machine in vlan", Label("machine", "vlan"), Ordered, func() {
	var machine clusterv1.Machine
	var secret corev1.Secret

	var mockCtrl *gomock.Controller
	var testLogs *bytes.Buffer
	var logger logr.Logger

	var reconciler *LinodeMachineReconciler
	var linodeMachine infrav1alpha2.LinodeMachine

	cluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mock",
			Namespace: defaultNamespace,
		},
	}

	linodeCluster := infrav1alpha2.LinodeCluster{
		Spec: infrav1alpha2.LinodeClusterSpec{
			Region: "us-ord",
			Network: infrav1alpha2.NetworkSpec{
				UseVlan: true,
			},
		},
	}

	recorder := events.NewFakeRecorder(10)

	BeforeEach(func(ctx SpecContext) {
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret",
				Namespace: defaultNamespace,
			},
			Data: map[string][]byte{
				"value": []byte("userdata"),
			},
		}
		Expect(k8sClient.Create(ctx, &secret)).To(Succeed())

		machine = clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: defaultNamespace,
				Labels:    make(map[string]string),
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("bootstrap-secret"),
				},
			},
		}

		linodeMachine = infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				Type:           nanodePlan,
				Image:          rutil.DefaultMachineControllerLinodeImage,
				DiskEncryption: string(linodego.InstanceDiskEncryptionEnabled),
				Interfaces: []infrav1alpha2.InstanceConfigInterfaceCreateOptions{
					{
						Purpose: linodego.InterfacePurposePublic,
					},
					{
						Purpose: linodego.InterfacePurposeVLAN,
					},
				},
			},
		}

		mockCtrl = gomock.NewController(GinkgoT())
		testLogs = &bytes.Buffer{}
		logger = zap.New(
			zap.WriteTo(GinkgoWriter),
			zap.WriteTo(testLogs),
			zap.UseDevMode(true),
		)
		reconciler = &LinodeMachineReconciler{
			Recorder: recorder,
		}
	})

	AfterEach(func(ctx SpecContext) {
		Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())

		mockCtrl.Finish()
		for len(recorder.Events) > 0 {
			<-recorder.Events
		}
	})

	It("creates an instance with vlan", func(ctx SpecContext) {
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		getRegion := mockLinodeClient.EXPECT().
			GetRegion(ctx, gomock.Any()).
			Return(&linodego.Region{Capabilities: []string{string(linodego.CapabilityMetadata), string(linodego.CapabilityDiskEncryption)}}, nil)
		getImage := mockLinodeClient.EXPECT().
			GetImage(ctx, gomock.Any()).
			After(getRegion).
			Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
		createInst := mockLinodeClient.EXPECT().
			CreateInstance(ctx, gomock.Any()).
			After(getImage).
			Return(&linodego.Instance{
				ID:     123,
				IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
				IPv6:   "fd00::",
				Status: linodego.InstanceOffline,
			}, nil)
		mockLinodeClient.EXPECT().
			OnAfterResponse(gomock.Any()).
			Return()
		listInstConfs := mockLinodeClient.EXPECT().
			ListInstanceConfigs(ctx, 123, gomock.Any()).
			After(createInst).
			Return([]linodego.InstanceConfig{{
				ID: 1,
			}}, nil)
		mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
			Helpers: &linodego.InstanceConfigHelpers{Network: true},
		}).
			After(listInstConfs).
			Return(nil, nil)
		bootInst := mockLinodeClient.EXPECT().
			BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
			After(createInst).
			Return(nil)
		getAddrs := mockLinodeClient.EXPECT().
			GetInstanceIPAddresses(ctx, 123).
			After(bootInst).
			Return(&linodego.InstanceIPAddressResponse{
				IPv4: &linodego.InstanceIPv4Response{
					Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
					Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
					VPC:     []linodego.VPCIP{},
				},
				IPv6: &linodego.InstanceIPv6Response{
					SLAAC: &linodego.InstanceIP{
						Address: "fd00::",
					},
				},
			}, nil)
		mockLinodeClient.EXPECT().
			ListInstanceConfigs(ctx, 123, gomock.Any()).
			After(getAddrs).
			Return([]linodego.InstanceConfig{{
				Interfaces: []linodego.InstanceConfigInterface{
					{
						Purpose: linodego.InterfacePurposePublic,
					},
					{
						Purpose:     linodego.InterfacePurposeVLAN,
						IPAMAddress: "10.0.0.2/11",
					},
				},
			}}, nil)

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
		Expect(err).NotTo(HaveOccurred())
		_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
		Expect(err).NotTo(HaveOccurred())

		Expect(linodeMachine.GetCondition(ConditionPreflightMetadataSupportConfigured).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightBootTriggered).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightReady).Status).To(Equal(metav1.ConditionTrue))
	})
})

var _ = Describe("machine in vlan for new network interfaces", Label("machine", "newNetworkInterfaces", "vlan"), Ordered, func() {
	var machine clusterv1.Machine
	var secret corev1.Secret

	var mockCtrl *gomock.Controller
	var testLogs *bytes.Buffer
	var logger logr.Logger

	var reconciler *LinodeMachineReconciler
	var linodeMachine infrav1alpha2.LinodeMachine

	cluster := clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "mock",
			Namespace: defaultNamespace,
		},
	}

	linodeCluster := infrav1alpha2.LinodeCluster{
		Spec: infrav1alpha2.LinodeClusterSpec{
			Region: "us-ord",
			Network: infrav1alpha2.NetworkSpec{
				UseVlan: true,
			},
		},
	}

	recorder := events.NewFakeRecorder(10)

	BeforeEach(func(ctx SpecContext) {
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret",
				Namespace: defaultNamespace,
			},
			Data: map[string][]byte{
				"value": []byte("userdata"),
			},
		}
		Expect(k8sClient.Create(ctx, &secret)).To(Succeed())

		machine = clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: defaultNamespace,
				Labels:    make(map[string]string),
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("bootstrap-secret"),
				},
			},
		}

		linodeMachine = infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mock",
				Namespace: defaultNamespace,
				UID:       "12345",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				Type:           nanodePlan,
				Image:          rutil.DefaultMachineControllerLinodeImage,
				DiskEncryption: string(linodego.InstanceDiskEncryptionEnabled),
				LinodeInterfaces: []infrav1alpha2.LinodeInterfaceCreateOptions{{
					VLAN: &infrav1alpha2.VLANInterface{},
				}},
			},
		}

		mockCtrl = gomock.NewController(GinkgoT())
		testLogs = &bytes.Buffer{}
		logger = zap.New(
			zap.WriteTo(GinkgoWriter),
			zap.WriteTo(testLogs),
			zap.UseDevMode(true),
		)
		reconciler = &LinodeMachineReconciler{
			Recorder: recorder,
		}
	})

	AfterEach(func(ctx SpecContext) {
		Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())

		mockCtrl.Finish()
		for len(recorder.Events) > 0 {
			<-recorder.Events
		}
	})

	It("creates an instance with vlan", func(ctx SpecContext) {
		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		getRegion := mockLinodeClient.EXPECT().
			GetRegion(ctx, gomock.Any()).
			Return(&linodego.Region{Capabilities: []string{string(linodego.CapabilityMetadata), string(linodego.CapabilityDiskEncryption)}}, nil)
		getImage := mockLinodeClient.EXPECT().
			GetImage(ctx, gomock.Any()).
			After(getRegion).
			Return(&linodego.Image{Capabilities: []string{"cloud-init"}}, nil)
		createInst := mockLinodeClient.EXPECT().
			CreateInstance(ctx, gomock.Any()).
			After(getImage).
			Return(&linodego.Instance{
				ID:     123,
				IPv4:   []net.IP{net.IPv4(192, 168, 0, 2)},
				IPv6:   "fd00::",
				Status: linodego.InstanceOffline,
			}, nil)
		mockLinodeClient.EXPECT().
			OnAfterResponse(gomock.Any()).
			Return()
		listInstConfs := mockLinodeClient.EXPECT().
			ListInstanceConfigs(ctx, 123, gomock.Any()).
			After(createInst).
			Return([]linodego.InstanceConfig{{
				ID: 1,
			}}, nil)
		mockLinodeClient.EXPECT().UpdateInstanceConfig(ctx, 123, 1, linodego.InstanceConfigUpdateOptions{
			Helpers: &linodego.InstanceConfigHelpers{Network: true},
		}).
			After(listInstConfs).
			Return(nil, nil)
		bootInst := mockLinodeClient.EXPECT().
			BootInstance(ctx, 123, linodego.InstanceBootOptions{}).
			After(createInst).
			Return(nil)
		getAddrs := mockLinodeClient.EXPECT().
			GetInstanceIPAddresses(ctx, 123).
			After(bootInst).
			Return(&linodego.InstanceIPAddressResponse{
				IPv4: &linodego.InstanceIPv4Response{
					Private: []linodego.InstanceIP{{Address: "192.168.0.2"}},
					Public:  []linodego.InstanceIP{{Address: "172.0.0.2"}},
					VPC:     []linodego.VPCIP{},
				},
				IPv6: &linodego.InstanceIPv6Response{
					SLAAC: &linodego.InstanceIP{
						Address: "fd00::",
					},
				},
			}, nil)
		mockLinodeClient.EXPECT().
			ListInterfaces(ctx, 123, gomock.Any()).
			After(getAddrs).
			Return([]linodego.LinodeInterface{{
				VLAN: &linodego.VLANInterface{
					IPAMAddress: new("10.0.0.2/11"),
				},
			}}, nil)

		mScope := scope.MachineScope{
			Client:        k8sClient,
			LinodeClient:  mockLinodeClient,
			Cluster:       &cluster,
			Machine:       &machine,
			LinodeCluster: &linodeCluster,
			LinodeMachine: &linodeMachine,
		}

		patchHelper, err := patch.NewHelper(mScope.LinodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		mScope.PatchHelper = patchHelper

		_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
		Expect(err).NotTo(HaveOccurred())
		_, err = reconciler.reconcileCreate(ctx, logger, &mScope)
		Expect(err).NotTo(HaveOccurred())

		Expect(linodeMachine.GetCondition(ConditionPreflightMetadataSupportConfigured).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightCreated).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightConfigured).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightBootTriggered).Status).To(Equal(metav1.ConditionTrue))
		Expect(linodeMachine.GetCondition(ConditionPreflightReady).Status).To(Equal(metav1.ConditionTrue))
	})
})

var _ = Describe("create machine with direct VPCID", Label("machine", "VPCID"), Ordered, func() {
	var (
		reconciler      LinodeMachineReconciler
		linodeMachine   infrav1alpha2.LinodeMachine
		machineKey      client.ObjectKey
		bootstrapSecret corev1.Secret
	)

	BeforeAll(func(ctx SpecContext) {
		reconciler = LinodeMachineReconciler{
			Client:   k8sClient,
			Recorder: events.NewFakeRecorder(100),
		}

		linodeMachine = infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "machine-with-direct-vpcid",
				Namespace: defaultNamespace,
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				Type:   nanodePlan,
				Image:  "linode/ubuntu22.04",
				Region: "us-east",
				VPCID:  new(12345),
			},
		}
		machineKey = client.ObjectKeyFromObject(&linodeMachine)

		bootstrapSecret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret-vpcid",
				Namespace: defaultNamespace,
			},
			Data: map[string][]byte{
				"value": []byte("userdata"),
			},
		}

		Expect(k8sClient.Create(ctx, &bootstrapSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, &linodeMachine)).To(Succeed())
	})

	AfterAll(func(ctx SpecContext) {
		Expect(k8sClient.Delete(ctx, &linodeMachine)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &bootstrapSecret)).To(Succeed())
	})

	It("creates a machine with direct VPCID", func(ctx SpecContext) {
		mockCtrl := gomock.NewController(GinkgoT())
		defer mockCtrl.Finish()

		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		mockLinodeClient.EXPECT().
			GetRegion(gomock.Any(), gomock.Any()).
			Return(&linodego.Region{ID: "us-east", Capabilities: []string{"Metadata"}}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			GetImage(gomock.Any(), gomock.Any()).
			Return(&linodego.Image{ID: "linode/ubuntu22.04", Capabilities: []string{"cloud-init"}}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			GetVPC(gomock.Any(), gomock.Eq(12345)).
			Return(&linodego.VPC{
				ID:     12345,
				Label:  "test-vpc",
				Region: "us-east",
				Subnets: []linodego.VPCSubnet{
					{
						ID:    1001,
						Label: "subnet-1",
					},
				},
			}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			CreateInstance(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, opts linodego.InstanceCreateOptions) (*linodego.Instance, error) {
				// Verify that the instance is created with the correct VPC interface
				Expect(opts.Interfaces).To(HaveLen(1))
				Expect(opts.Interfaces[0].Purpose).To(Equal(linodego.InterfacePurposeVPC))
				Expect(*opts.Interfaces[0].SubnetID).To(Equal(1001))

				return &linodego.Instance{
					ID:     12345,
					Label:  opts.Label,
					Region: opts.Region,
					Status: linodego.InstanceRunning,
					IPv4:   []net.IP{net.ParseIP("192.168.1.2")},
					IPv6:   "2001:db8::2",
				}, nil
			}).
			AnyTimes()
		mockLinodeClient.EXPECT().
			OnAfterResponse(gomock.Any()).
			Return().
			AnyTimes()
		mockLinodeClient.EXPECT().
			ListInstanceConfigs(gomock.Any(), gomock.Any(), gomock.Any()).
			Return([]linodego.InstanceConfig{
				{
					ID:      1,
					Label:   "My Config",
					Devices: &linodego.InstanceConfigDeviceMap{},
				},
			}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			UpdateInstanceConfig(gomock.Any(), 12345, 1, gomock.Any()).
			Return(nil, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			GetInstanceIPAddresses(gomock.Any(), gomock.Any()).
			Return(&linodego.InstanceIPAddressResponse{
				IPv4: &linodego.InstanceIPv4Response{
					Public:  []linodego.InstanceIP{{Address: "192.168.1.2"}},
					Private: []linodego.InstanceIP{},
				},
				IPv6: &linodego.InstanceIPv6Response{
					SLAAC: &linodego.InstanceIP{Address: "2001:db8::2"},
				},
			}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			BootInstance(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).
			AnyTimes()

		// Create a machine scope with the mock client
		machine := &clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "machine-with-direct-vpcid",
				Namespace: defaultNamespace,
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("bootstrap-secret-vpcid"),
				},
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: defaultNamespace,
			},
		}

		// Get the LinodeMachine
		Expect(k8sClient.Get(ctx, machineKey, &linodeMachine)).To(Succeed())

		// Create a machine scope
		patchHelper, err := patch.NewHelper(&linodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())

		// Create a LinodeCluster for the machineScope
		linodeCluster := &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: defaultNamespace,
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-east",
			},
		}

		// Set the VPC preflight check condition to true
		linodeMachine.SetCondition(metav1.Condition{
			Type:   ConditionPreflightLinodeVPCReady,
			Status: metav1.ConditionTrue,
			Reason: "VPCReady",
		})

		mScope := &scope.MachineScope{
			Client:        k8sClient,
			Cluster:       cluster,
			Machine:       machine,
			LinodeMachine: &linodeMachine,
			LinodeCluster: linodeCluster, // Add the LinodeCluster to the scope
			PatchHelper:   patchHelper,
			LinodeClient:  mockLinodeClient,
		}

		// Reconcile the machine
		result, err := reconciler.reconcile(ctx, logr.Discard(), mScope)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.IsZero()).To(BeTrue())

		// Verify that the preflight check for VPC is successful
		Expect(linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady).Status).To(Equal(metav1.ConditionTrue))
	})
})

var _ = Describe("create machine with direct VPCID with new network interfaces", Label("machine", "newNetworkInterfaces", "VPCID"), Ordered, func() {
	var (
		reconciler      LinodeMachineReconciler
		linodeMachine   infrav1alpha2.LinodeMachine
		machineKey      client.ObjectKey
		bootstrapSecret corev1.Secret
	)

	BeforeAll(func(ctx SpecContext) {
		reconciler = LinodeMachineReconciler{
			Client:   k8sClient,
			Recorder: events.NewFakeRecorder(100),
		}

		linodeMachine = infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "machine-with-direct-vpcid-new-network-interfaces",
				Namespace: defaultNamespace,
			},
			Spec: infrav1alpha2.LinodeMachineSpec{
				Type:                nanodePlan,
				Image:               "linode/ubuntu22.04",
				Region:              "us-east",
				VPCID:               new(12345),
				InterfaceGeneration: linodego.GenerationLinode,
			},
		}
		machineKey = client.ObjectKeyFromObject(&linodeMachine)

		bootstrapSecret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-secret-vpcid-new-network-interfaces",
				Namespace: defaultNamespace,
			},
			Data: map[string][]byte{
				"value": []byte("userdata"),
			},
		}

		Expect(k8sClient.Create(ctx, &bootstrapSecret)).To(Succeed())
		Expect(k8sClient.Create(ctx, &linodeMachine)).To(Succeed())
	})

	AfterAll(func(ctx SpecContext) {
		Expect(k8sClient.Delete(ctx, &linodeMachine)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &bootstrapSecret)).To(Succeed())
	})

	It("creates a machine with direct VPCID", func(ctx SpecContext) {
		mockCtrl := gomock.NewController(GinkgoT())
		defer mockCtrl.Finish()

		mockLinodeClient := mock.NewMockLinodeClient(mockCtrl)
		mockLinodeClient.EXPECT().
			GetRegion(gomock.Any(), gomock.Any()).
			Return(&linodego.Region{ID: "us-east", Capabilities: []string{"Metadata"}}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			GetImage(gomock.Any(), gomock.Any()).
			Return(&linodego.Image{ID: "linode/ubuntu22.04", Capabilities: []string{"cloud-init"}}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			GetVPC(gomock.Any(), gomock.Eq(12345)).
			Return(&linodego.VPC{
				ID:     12345,
				Label:  "test-vpc",
				Region: "us-east",
				Subnets: []linodego.VPCSubnet{
					{
						ID:    1001,
						Label: "subnet-1",
					},
				},
			}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			CreateInstance(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, opts linodego.InstanceCreateOptions) (*linodego.Instance, error) {
				// Verify that the instance is created with the correct VPC interface
				Expect(opts.LinodeInstanceInterfaces).To(HaveLen(1))
				Expect(opts.LinodeInstanceInterfaces[0].VPC).ToNot(BeNil())
				Expect(opts.LinodeInstanceInterfaces[0].VPC.SubnetID).To(Equal(1001))

				return &linodego.Instance{
					ID:     12345,
					Label:  opts.Label,
					Region: opts.Region,
					Status: linodego.InstanceRunning,
					IPv4:   []net.IP{net.ParseIP("192.168.1.2")},
					IPv6:   "2001:db8::2",
				}, nil
			}).
			AnyTimes()
		mockLinodeClient.EXPECT().
			OnAfterResponse(gomock.Any()).
			Return().
			AnyTimes()
		mockLinodeClient.EXPECT().
			ListInstanceConfigs(gomock.Any(), gomock.Any(), gomock.Any()).
			Return([]linodego.InstanceConfig{
				{
					ID:      1,
					Label:   "My Config",
					Devices: &linodego.InstanceConfigDeviceMap{},
				},
			}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			UpdateInstanceConfig(gomock.Any(), 12345, 1, gomock.Any()).
			Return(nil, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			GetInstanceIPAddresses(gomock.Any(), gomock.Any()).
			Return(&linodego.InstanceIPAddressResponse{
				IPv4: &linodego.InstanceIPv4Response{
					Public:  []linodego.InstanceIP{{Address: "192.168.1.2"}},
					Private: []linodego.InstanceIP{},
				},
				IPv6: &linodego.InstanceIPv6Response{
					SLAAC: &linodego.InstanceIP{Address: "2001:db8::2"},
				},
			}, nil).
			AnyTimes()
		mockLinodeClient.EXPECT().
			BootInstance(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil).
			AnyTimes()

		// Create a machine scope with the mock client
		machine := &clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "machine-with-direct-vpcid-new-network-interfaces",
				Namespace: defaultNamespace,
			},
			Spec: clusterv1.MachineSpec{
				Bootstrap: clusterv1.Bootstrap{
					DataSecretName: new("bootstrap-secret-vpcid-new-network-interfaces"),
				},
			},
		}

		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: defaultNamespace,
			},
		}

		// Get the LinodeMachine
		Expect(k8sClient.Get(ctx, machineKey, &linodeMachine)).To(Succeed())

		// Create a machine scope
		patchHelper, err := patch.NewHelper(&linodeMachine, k8sClient)
		Expect(err).NotTo(HaveOccurred())

		// Create a LinodeCluster for the machineScope
		linodeCluster := &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: defaultNamespace,
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-east",
			},
		}

		// Set the VPC preflight check condition to true
		linodeMachine.SetCondition(metav1.Condition{
			Type:   ConditionPreflightLinodeVPCReady,
			Status: metav1.ConditionTrue,
			Reason: "VPCReady",
		})

		mScope := &scope.MachineScope{
			Client:        k8sClient,
			Cluster:       cluster,
			Machine:       machine,
			LinodeMachine: &linodeMachine,
			LinodeCluster: linodeCluster, // Add the LinodeCluster to the scope
			PatchHelper:   patchHelper,
			LinodeClient:  mockLinodeClient,
		}

		// Reconcile the machine
		result, err := reconciler.reconcile(ctx, logr.Discard(), mScope)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.IsZero()).To(BeTrue())

		// Verify that the preflight check for VPC is successful
		Expect(linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady).Status).To(Equal(metav1.ConditionTrue))
	})
})

var _ = Describe("direct vpc functions", Label("machine", "vpc", "functions"), Ordered, func() {
	var mockCtrl *gomock.Controller
	var mockLinodeClient *mock.MockLinodeClient
	var mockK8sClient *mock.MockK8sClient
	var mockRecorder *events.FakeRecorder
	var reconciler *LinodeMachineReconciler
	var logger logr.Logger
	var machineScope *scope.MachineScope
	var linodeMachine *infrav1alpha2.LinodeMachine
	var linodeCluster *infrav1alpha2.LinodeCluster
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
		mockCtrl = gomock.NewController(GinkgoT())
		mockLinodeClient = mock.NewMockLinodeClient(mockCtrl)
		mockK8sClient = mock.NewMockK8sClient(mockCtrl)
		mockRecorder = events.NewFakeRecorder(10)
		logger = zap.New()

		linodeMachine = &infrav1alpha2.LinodeMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-machine",
				Namespace: "default",
			},
			Spec: infrav1alpha2.LinodeMachineSpec{},
		}

		linodeCluster = &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-cluster",
				Namespace: "default",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{},
		}

		machineScope = &scope.MachineScope{
			LinodeClient:  mockLinodeClient,
			Client:        mockK8sClient,
			LinodeMachine: linodeMachine,
			LinodeCluster: linodeCluster,
		}

		reconciler = &LinodeMachineReconciler{
			Client:   mockK8sClient,
			Recorder: mockRecorder,
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	Describe("validateVPC", func() {
		Context("when VPC exists with subnets", func() {
			BeforeEach(func() {
				mockLinodeClient.EXPECT().GetVPC(gomock.Any(), gomock.Eq(123)).Return(&linodego.VPC{
					ID:     123,
					Label:  "test-vpc",
					Region: "us-east",
					Subnets: []linodego.VPCSubnet{
						{
							ID:    456,
							Label: "subnet-1",
						},
					},
				}, nil)
			})

			It("should succeed and set condition to true", func() {
				err := reconciler.validateVPC(ctx, 123, machineScope, logger, "Test")
				Expect(err).NotTo(HaveOccurred())
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			})
		})

		Context("when VPC exists with no subnets", func() {
			BeforeEach(func() {
				mockLinodeClient.EXPECT().GetVPC(gomock.Any(), gomock.Eq(123)).Return(&linodego.VPC{
					ID:      123,
					Label:   "test-vpc",
					Region:  "us-east",
					Subnets: []linodego.VPCSubnet{},
				}, nil)
			})

			It("should fail and set condition to false", func() {
				err := reconciler.validateVPC(ctx, 123, machineScope, logger, "Test")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("Test VPC with ID 123 has no subnets"))
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			})
		})

		Context("when VPC does not exist", func() {
			BeforeEach(func() {
				mockLinodeClient.EXPECT().GetVPC(gomock.Any(), gomock.Eq(123)).Return(nil, errors.New("VPC not found"))
			})

			It("should fail and set condition to false", func() {
				err := reconciler.validateVPC(ctx, 123, machineScope, logger, "Test")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("Test VPC with ID 123 not found"))
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			})
		})
	})

	Describe("reconcilePreflightVPC", func() {
		Context("when machine has direct VPCID and it exists with subnets", func() {
			BeforeEach(func() {
				machineScope.LinodeMachine.Spec.VPCID = new(123)
				mockLinodeClient.EXPECT().GetVPC(gomock.Any(), gomock.Eq(123)).Return(&linodego.VPC{
					ID:     123,
					Label:  "test-vpc",
					Region: "us-east",
					Subnets: []linodego.VPCSubnet{
						{
							ID:    456,
							Label: "subnet-1",
						},
					},
				}, nil)
			})

			It("should succeed", func() {
				vpcRef := &corev1.ObjectReference{Name: "test-vpc"}
				result, err := reconciler.reconcilePreflightVPC(ctx, logger, machineScope, vpcRef)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			})
		})

		Context("when machine has direct VPCID but it does not exist", func() {
			BeforeEach(func() {
				machineScope.LinodeMachine.Spec.VPCID = new(123)
				mockLinodeClient.EXPECT().GetVPC(gomock.Any(), gomock.Eq(123)).Return(nil, errors.New("VPC not found"))
			})

			It("should fail", func() {
				vpcRef := &corev1.ObjectReference{Name: "test-vpc"}
				result, err := reconciler.reconcilePreflightVPC(ctx, logger, machineScope, vpcRef)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("Machine VPC with ID 123 not found"))
				Expect(result).To(Equal(ctrl.Result{}))
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			})
		})

		Context("when cluster has direct VPCID and it exists with subnets", func() {
			BeforeEach(func() {
				machineScope.LinodeCluster.Spec.VPCID = new(456)
				mockLinodeClient.EXPECT().GetVPC(gomock.Any(), gomock.Eq(456)).Return(&linodego.VPC{
					ID:     456,
					Label:  "test-vpc",
					Region: "us-east",
					Subnets: []linodego.VPCSubnet{
						{
							ID:    789,
							Label: "subnet-1",
						},
					},
				}, nil)
			})

			It("should succeed", func() {
				vpcRef := &corev1.ObjectReference{Name: "test-vpc"}
				result, err := reconciler.reconcilePreflightVPC(ctx, logger, machineScope, vpcRef)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			})
		})

		Context("when cluster has direct VPCID but it does not exist", func() {
			BeforeEach(func() {
				machineScope.LinodeCluster.Spec.VPCID = new(456)
				mockLinodeClient.EXPECT().GetVPC(gomock.Any(), gomock.Eq(456)).Return(nil, errors.New("VPC not found"))
			})

			It("should fail", func() {
				vpcRef := &corev1.ObjectReference{Name: "test-vpc"}
				result, err := reconciler.reconcilePreflightVPC(ctx, logger, machineScope, vpcRef)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("Cluster VPC with ID 456 not found"))
				Expect(result).To(Equal(ctrl.Result{}))
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			})
		})

		Context("when using VPC reference and it exists and is ready", func() {
			BeforeEach(func() {
				mockK8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, _ interface{}, vpc *infrav1alpha2.LinodeVPC, _ ...interface{}) error {
						vpc.Status.Ready = true
						return nil
					})
			})

			It("should succeed and trigger an event", func() {
				vpcRef := &corev1.ObjectReference{
					Name:      "test-vpc",
					Namespace: "default",
				}
				result, err := reconciler.reconcilePreflightVPC(ctx, logger, machineScope, vpcRef)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))

				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			})
		})

		Context("when using VPC reference with empty namespace", func() {
			BeforeEach(func() {
				mockK8sClient.EXPECT().Get(gomock.Any(), client.ObjectKey{
					Namespace: "default", // Should use machine's namespace
					Name:      "test-vpc",
				}, gomock.Any()).DoAndReturn(
					func(_ context.Context, _ interface{}, vpc *infrav1alpha2.LinodeVPC, _ ...interface{}) error {
						vpc.Status.Ready = true
						return nil
					})
			})

			It("should succeed and use machine's namespace", func() {
				vpcRef := &corev1.ObjectReference{
					Name: "test-vpc",
					// Namespace intentionally omitted
				}
				result, err := reconciler.reconcilePreflightVPC(ctx, logger, machineScope, vpcRef)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(ctrl.Result{}))
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			})
		})

		Context("when using VPC reference and it exists but is not ready", func() {
			BeforeEach(func() {
				mockK8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, _ interface{}, vpc *infrav1alpha2.LinodeVPC, _ ...interface{}) error {
						vpc.Status.Ready = false
						return nil
					})
			})

			It("should requeue with delay", func() {
				vpcRef := &corev1.ObjectReference{
					Name:      "test-vpc",
					Namespace: "default",
				}
				result, err := reconciler.reconcilePreflightVPC(ctx, logger, machineScope, vpcRef)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
				Expect(result.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
			})
		})

		Context("when using VPC reference and it is not found with no stale condition", func() {
			BeforeEach(func() {
				mockK8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("VPC not found"))
			})

			It("should requeue with delay", func() {
				vpcRef := &corev1.ObjectReference{
					Name:      "test-vpc",
					Namespace: "default",
				}
				result, err := reconciler.reconcilePreflightVPC(ctx, logger, machineScope, vpcRef)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(BeNumerically(">=", rutil.DefaultMachineControllerRetryDelay))
				Expect(result.RequeueAfter).To(BeNumerically("<=", rutil.DefaultMachineControllerRetryDelay+time.Duration(float64(rutil.DefaultMachineControllerRetryDelay)*rutil.RetryJitterFraction)))
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			})
		})

		Context("when using VPC reference and it is not found with stale condition", func() {
			BeforeEach(func() {
				mockK8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("VPC not found"))

				// Set stale condition
				oldTime := metav1.NewTime(time.Now().Add(-24 * time.Hour)) // 24 hours ago
				linodeMachine.SetCondition(metav1.Condition{
					Type:               ConditionPreflightLinodeVPCReady,
					Status:             metav1.ConditionFalse,
					Reason:             "TestReason",
					Message:            "Test message",
					LastTransitionTime: oldTime,
				})
			})

			It("should fail", func() {
				vpcRef := &corev1.ObjectReference{
					Name:      "test-vpc",
					Namespace: "default",
				}
				result, err := reconciler.reconcilePreflightVPC(ctx, logger, machineScope, vpcRef)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("VPC not found"))
				Expect(result).To(Equal(ctrl.Result{}))
				condition := linodeMachine.GetCondition(ConditionPreflightLinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			})
		})
	})

	Describe("reconcilePreflightRDMAVPCRefs", func() {
		Context("when no rdmaVPC interfaces are present", func() {
			It("should succeed immediately without any k8s calls", func() {
				machineScope.LinodeMachine.Spec.LinodeInterfaces = nil
				result := reconciler.reconcilePreflightRDMAVPCRefs(ctx, logger, machineScope)
				Expect(result).To(Equal(ctrl.Result{}))
			})
		})

		Context("when rdmaVPC interface uses a direct subnetID (no vpcRef)", func() {
			It("should succeed without any k8s calls", func() {
				subnetID := 42
				machineScope.LinodeMachine.Spec.LinodeInterfaces = []infrav1alpha2.LinodeInterfaceCreateOptions{
					{RDMAVPC: &infrav1alpha2.RDMAVPCInterfaceSpec{SubnetID: &subnetID}},
				}
				result := reconciler.reconcilePreflightRDMAVPCRefs(ctx, logger, machineScope)
				Expect(result).To(Equal(ctrl.Result{}))
			})
		})

		Context("when rdmaVPC vpcRef LinodeVPC is ready", func() {
			BeforeEach(func() {
				mockK8sClient.EXPECT().Get(gomock.Any(), client.ObjectKey{
					Namespace: "default",
					Name:      "rdma-vpc",
				}, gomock.Any()).DoAndReturn(
					func(_ context.Context, _ interface{}, vpc *infrav1alpha2.LinodeVPC, _ ...interface{}) error {
						vpc.Status.Ready = true
						vpc.Spec.VPCID = new(200)
						return nil
					})
			})

			It("should succeed and set condition to true", func() {
				machineScope.LinodeMachine.Spec.LinodeInterfaces = []infrav1alpha2.LinodeInterfaceCreateOptions{
					{RDMAVPC: &infrav1alpha2.RDMAVPCInterfaceSpec{
						VPCRef: &corev1.ObjectReference{Name: "rdma-vpc", Namespace: "default"},
					}},
				}
				result := reconciler.reconcilePreflightRDMAVPCRefs(ctx, logger, machineScope)
				Expect(result).To(Equal(ctrl.Result{}))
				condition := linodeMachine.GetCondition(ConditionPreflightRDMALinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			})
		})

		Context("when rdmaVPC vpcRef LinodeVPC exists but is not yet ready", func() {
			BeforeEach(func() {
				mockK8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ context.Context, _ interface{}, vpc *infrav1alpha2.LinodeVPC, _ ...interface{}) error {
						vpc.Status.Ready = false
						return nil
					})
			})

			It("should requeue with delay and set condition to false", func() {
				machineScope.LinodeMachine.Spec.LinodeInterfaces = []infrav1alpha2.LinodeInterfaceCreateOptions{
					{RDMAVPC: &infrav1alpha2.RDMAVPCInterfaceSpec{
						VPCRef: &corev1.ObjectReference{Name: "rdma-vpc", Namespace: "default"},
					}},
				}
				result := reconciler.reconcilePreflightRDMAVPCRefs(ctx, logger, machineScope)
				Expect(result.RequeueAfter).To(BeNumerically(">", 0))
				condition := linodeMachine.GetCondition(ConditionPreflightRDMALinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			})
		})

		Context("when rdmaVPC vpcRef LinodeVPC is not found", func() {
			BeforeEach(func() {
				mockK8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("not found"))
			})

			It("should requeue with delay and set condition to false", func() {
				machineScope.LinodeMachine.Spec.LinodeInterfaces = []infrav1alpha2.LinodeInterfaceCreateOptions{
					{RDMAVPC: &infrav1alpha2.RDMAVPCInterfaceSpec{
						VPCRef: &corev1.ObjectReference{Name: "rdma-vpc", Namespace: "default"},
					}},
				}
				result := reconciler.reconcilePreflightRDMAVPCRefs(ctx, logger, machineScope)
				Expect(result.RequeueAfter).To(BeNumerically(">", 0))
				condition := linodeMachine.GetCondition(ConditionPreflightRDMALinodeVPCReady)
				Expect(condition).NotTo(BeNil())
				Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			})
		})
	})

	var _ = Describe("reconcileLinodeInterfaceFirewalls", Label("machine", "interfaces", "functions"), Ordered, func() {
		var mockCtrl *gomock.Controller
		var mockLinodeClient *mock.MockLinodeClient
		var mockK8sClient *mock.MockK8sClient
		var mockRecorder *events.FakeRecorder
		var reconciler *LinodeMachineReconciler
		var logger logr.Logger
		var machineScope *scope.MachineScope
		var linodeMachine *infrav1alpha2.LinodeMachine
		var linodeCluster *infrav1alpha2.LinodeCluster
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
			mockCtrl = gomock.NewController(GinkgoT())
			mockLinodeClient = mock.NewMockLinodeClient(mockCtrl)
			mockK8sClient = mock.NewMockK8sClient(mockCtrl)
			mockRecorder = events.NewFakeRecorder(10)
			logger = zap.New()

			linodeMachine = &infrav1alpha2.LinodeMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-machine",
					Namespace: "default",
				},
				Spec: infrav1alpha2.LinodeMachineSpec{},
			}

			linodeCluster = &infrav1alpha2.LinodeCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: infrav1alpha2.LinodeClusterSpec{},
			}

			machineScope = &scope.MachineScope{
				LinodeClient:  mockLinodeClient,
				Client:        mockK8sClient,
				LinodeMachine: linodeMachine,
				LinodeCluster: linodeCluster,
			}

			reconciler = &LinodeMachineReconciler{
				Client:   mockK8sClient,
				Recorder: mockRecorder,
			}
		})

		AfterEach(func() {
			mockCtrl.Finish()
		})

		Context("when interface needs firewall update", func() {
			BeforeEach(func() {
				mockLinodeClient.EXPECT().UpdateInterface(gomock.Any(), gomock.Eq(123), gomock.Eq(1),
					gomock.Eq(linodego.LinodeInterfaceUpdateOptions{
						FirewallID: new(456),
					})).Return(&linodego.LinodeInterface{
					ID:         1,
					FirewallID: new(456),
				}, nil)
			})

			It("should successfully update firewall ID", func() {
				ifaceFWIDs := map[int][]int{
					1: {789}, // interface 1 has firewall 789
				}
				err := reconciler.reconcileLinodeInterfaceFirewalls(ctx, logger, machineScope, 123, ifaceFWIDs, 456)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		Context("when interface already has the desired firewall", func() {
			It("should not call UpdateInterface", func() {
				ifaceFWIDs := map[int][]int{
					1: {456}, // interface 1 already has firewall 456
				}
				err := reconciler.reconcileLinodeInterfaceFirewalls(ctx, logger, machineScope, 123, ifaceFWIDs, 456)
				Expect(err).NotTo(HaveOccurred())
			})
		})

		Context("when UpdateInterface fails", func() {
			BeforeEach(func() {
				mockLinodeClient.EXPECT().UpdateInterface(gomock.Any(), gomock.Eq(123), gomock.Eq(1),
					gomock.Eq(linodego.LinodeInterfaceUpdateOptions{
						FirewallID: new(456),
					})).Return(nil, errors.New("API error"))
			})

			It("should return error", func() {
				ifaceFWIDs := map[int][]int{
					1: {789},
				}
				err := reconciler.reconcileLinodeInterfaceFirewalls(ctx, logger, machineScope, 123, ifaceFWIDs, 456)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("API error"))
			})
		})

		Context("when multiple interfaces need update", func() {
			BeforeEach(func() {
				gomock.InOrder(
					mockLinodeClient.EXPECT().UpdateInterface(gomock.Any(), gomock.Eq(123), gomock.Eq(1),
						gomock.Eq(linodego.LinodeInterfaceUpdateOptions{
							FirewallID: new(456),
						})).Return(&linodego.LinodeInterface{
						ID:         1,
						FirewallID: new(456),
					}, nil),
					mockLinodeClient.EXPECT().UpdateInterface(gomock.Any(), gomock.Eq(123), gomock.Eq(2),
						gomock.Eq(linodego.LinodeInterfaceUpdateOptions{
							FirewallID: new(456),
						})).Return(&linodego.LinodeInterface{
						ID:         2,
						FirewallID: new(456),
					}, nil),
				)
			})

			It("should update all interfaces that need it", func() {
				ifaceFWIDs := map[int][]int{
					1: {789},
					2: {999},
				}
				err := reconciler.reconcileLinodeInterfaceFirewalls(ctx, logger, machineScope, 123, ifaceFWIDs, 456)
				Expect(err).NotTo(HaveOccurred())
			})
		})
	})
})
