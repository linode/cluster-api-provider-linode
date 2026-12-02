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
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/linode/linodego/v3"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/cluster-api/util/paused"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/clients"
	"github.com/linode/cluster-api-provider-linode/cloud/scope"
	"github.com/linode/cluster-api-provider-linode/mock"
	rec "github.com/linode/cluster-api-provider-linode/util/reconciler"
	"github.com/linode/cluster-api-provider-linode/util/reconciler/common"

	. "github.com/linode/cluster-api-provider-linode/mock/mocktest"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("lifecycle", Ordered, Label("vpc", "lifecycle"), func() {
	suite := NewControllerSuite(GinkgoT(), mock.MockLinodeClient{})

	linodeVPC := infrav1alpha2.LinodeVPC{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "lifecycle",
			Namespace: "default",
		},
		Spec: infrav1alpha2.LinodeVPCSpec{
			Region: "us-east",
			Subnets: []infrav1alpha2.VPCSubnetCreateOptions{
				{Label: "subnet1", IPv4: "10.0.0.0/8"},
			},
		},
	}

	objectKey := client.ObjectKeyFromObject(&linodeVPC)

	var controller reconcile.ObjectReconciler[*infrav1alpha2.LinodeVPC]
	var reconciler *LinodeVPCReconciler

	BeforeAll(func(ctx SpecContext) {
		Expect(k8sClient.Create(ctx, &linodeVPC)).To(Succeed())
	})

	suite.BeforeEach(func(ctx context.Context, mck Mock) {
		Expect(k8sClient.Get(ctx, objectKey, &linodeVPC)).To(Succeed())

		// Reset reconciler for each test
		reconciler = &LinodeVPCReconciler{
			Recorder: mck.Recorder(),
		}
		controller = common.NewControllerFor(reconciler).
			WithClientForTest(k8sClient).
			WithNewScopeForTest(vpcTestNewScopeFunc(mck.LinodeClient)).
			WithLoggerForTest(mck.Logger())
	})

	suite.Run(
		OneOf(
			Path(
				Call("unable to create", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().ListVPCs(ctx, gomock.Any()).Return([]linodego.VPC{}, nil)
					mck.LinodeClient.EXPECT().CreateVPC(ctx, gomock.Any()).Return(nil, http.ErrHandlerTimeout)
				}),
				OneOf(
					Path(Result("create requeues with a retryable error", func(ctx context.Context, mck Mock) {
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(BeNumerically(">=", rec.DefaultVPCControllerReconcileDelay))
						Expect(res.RequeueAfter).To(BeNumerically("<=", rec.DefaultVPCControllerReconcileDelay+time.Duration(float64(rec.DefaultVPCControllerReconcileDelay)*rec.RetryJitterFraction)))
						Expect(mck.Logs()).To(ContainSubstring("re-queuing reconciliation"))
					})),
					Path(Result("timeout", func(ctx context.Context, mck Mock) {
						reconciler.ReconcileTimeout = time.Nanosecond
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).To(HaveOccurred())
						Expect(res.RequeueAfter).To(Equal(time.Duration(0)))
						Expect(mck.Events()).To(ContainSubstring(http.ErrHandlerTimeout.Error()))
					})),
				),
			),
			Path(
				Call("able to create", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().ListVPCs(ctx, gomock.Any()).Return([]linodego.VPC{}, nil)
					mck.LinodeClient.EXPECT().CreateVPC(ctx, gomock.Any()).Return(&linodego.VPC{
						ID:     1,
						Region: "us-east",
						Subnets: []linodego.VPCSubnet{
							{Label: "subnet1", IPv4: "10.0.0.0/8", IPv6: []linodego.VPCIPv6Range{{Range: "2001:db8::/52"}}},
						},
					}, nil)
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					_, err := controller.Reconcile(ctx, &linodeVPC)
					Expect(err).NotTo(HaveOccurred())

					Expect(k8sClient.Get(ctx, objectKey, &linodeVPC)).To(Succeed())
					Expect(*linodeVPC.Spec.VPCID).To(Equal(1))
					Expect(linodeVPC.Spec.Subnets[0].IPv4).To(Equal("10.0.0.0/8"))
					Expect(linodeVPC.Spec.Subnets[0].IPv6).To(ContainElement(linodego.VPCIPv6Range{Range: "2001:db8::/52"}))
					Expect(linodeVPC.Spec.Subnets[0].Label).To(Equal("subnet1"))
					Expect(mck.Logs()).NotTo(ContainSubstring("Failed to create VPC"))
				}),
			),
		),
		Once("update", func(ctx context.Context, _ Mock) {
			linodeVPC.Spec.Description = "update"
			Expect(k8sClient.Update(ctx, &linodeVPC)).To(Succeed())
			Expect(k8sClient.Get(ctx, objectKey, &linodeVPC)).To(Succeed())
		}),
		OneOf(
			Path(
				Call("able to list VPC", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().ListVPCs(ctx, gomock.Any()).Return([]linodego.VPC{
						{
							ID:     1,
							Label:  "vpc1",
							Region: "us-east",
							Subnets: []linodego.VPCSubnet{
								{
									Label: "subnet1",
									IPv4:  "10.0.0.0/8",
									IPv6:  []linodego.VPCIPv6Range{{Range: "2001:db8::/52"}},
								},
							},
						},
					}, nil)
					mck.LinodeClient.EXPECT().UpdateVPC(ctx, 1, linodego.VPCUpdateOptions{
						IPv4: []linodego.VPCUpdateOptionsIPv4{{Range: new("10.118.0.0/20")}},
					})
				}),
				Result("update success", func(ctx context.Context, mck Mock) {
					err = k8sClient.Get(ctx, objectKey, &linodeVPC)
					Expect(err).NotTo(HaveOccurred())
					linodeVPC.Spec.IPv4Range = []string{"10.118.0.0/20"}
					Expect(k8sClient.Update(ctx, &linodeVPC)).NotTo(HaveOccurred())
					Expect(k8sClient.Get(ctx, objectKey, &linodeVPC)).To(Succeed())

					_, err := controller.Reconcile(ctx, &linodeVPC)
					Expect(err).NotTo(HaveOccurred())
					Expect(mck.Logs()).NotTo(ContainSubstring("Failed to update VPC"))
				}),
			),
			Path(
				Call("unable to list VPC", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().ListVPCs(ctx, gomock.Any()).Return(nil, http.ErrHandlerTimeout)
				}),
				OneOf(
					Path(Result("update requeues with a retryable error", func(ctx context.Context, mck Mock) {
						linodeVPC.SetCondition(metav1.Condition{
							Type:    string(clusterv1.ReadyCondition),
							Status:  metav1.ConditionFalse,
							Reason:  "test",
							Message: "test",
						})
						Expect(k8sClient.Update(ctx, &linodeVPC)).NotTo(HaveOccurred())
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(BeNumerically(">=", rec.DefaultVPCControllerReconcileDelay))
						Expect(res.RequeueAfter).To(BeNumerically("<=", rec.DefaultVPCControllerReconcileDelay+time.Duration(float64(rec.DefaultVPCControllerReconcileDelay)*rec.RetryJitterFraction)))
						Expect(mck.Logs()).To(ContainSubstring("re-queuing reconciliation"))
					})),
					Path(Result("timeout", func(ctx context.Context, mck Mock) {
						reconciler.ReconcileTimeout = time.Nanosecond
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).To(HaveOccurred())
						Expect(res.RequeueAfter).To(Equal(time.Duration(0)))
						Expect(mck.Events()).To(ContainSubstring(http.ErrHandlerTimeout.Error()))
					})),
				),
			),
		),
		Once("delete", func(ctx context.Context, _ Mock) {
			Expect(k8sClient.Delete(ctx, &linodeVPC)).To(Succeed())
			Expect(k8sClient.Get(ctx, objectKey, &linodeVPC)).To(Succeed())
		}),
		OneOf(
			Path(
				Call("unable to get", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetVPC(ctx, gomock.Any()).Return(nil, errors.New("server error"))
				}),
				OneOf(
					Path(Result("delete requeues", func(ctx context.Context, mck Mock) {
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(BeNumerically(">=", rec.DefaultVPCControllerReconcileDelay))
						Expect(res.RequeueAfter).To(BeNumerically("<=", rec.DefaultVPCControllerReconcileDelay+time.Duration(float64(rec.DefaultVPCControllerReconcileDelay)*rec.RetryJitterFraction)))
						Expect(mck.Logs()).To(ContainSubstring("Failed to fetch VPC"))
					})),
					Path(Result("timeout error", func(ctx context.Context, mck Mock) {
						reconciler.ReconcileTimeout = time.Nanosecond
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).To(HaveOccurred())
						Expect(res.RequeueAfter).To(Equal(time.Duration(0)))
						Expect(mck.Events()).To(ContainSubstring("server error"))
					})),
				),
			),
			Path(
				Call("unable to delete", func(ctx context.Context, mck Mock) {
					getVPC := mck.LinodeClient.EXPECT().GetVPC(ctx, gomock.Any()).Return(&linodego.VPC{
						ID:      1,
						Label:   "vpc1",
						Region:  "us-east",
						Updated: new(time.Now()),
						Subnets: []linodego.VPCSubnet{{}},
					}, nil)
					mck.LinodeClient.EXPECT().DeleteVPC(ctx, gomock.Any()).After(getVPC).Return(errors.New("server error"))
				}),
				OneOf(
					Path(Result("deletes are requeued", func(ctx context.Context, mck Mock) {
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(BeNumerically(">=", rec.DefaultVPCControllerReconcileDelay))
						Expect(res.RequeueAfter).To(BeNumerically("<=", rec.DefaultVPCControllerReconcileDelay+time.Duration(float64(rec.DefaultVPCControllerReconcileDelay)*rec.RetryJitterFraction)))
						Expect(mck.Logs()).To(ContainSubstring("Failed to delete VPC"))
					})),
					Path(Result("timeout error", func(ctx context.Context, mck Mock) {
						reconciler.ReconcileTimeout = time.Nanosecond
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).To(HaveOccurred())
						Expect(res.RequeueAfter).To(Equal(time.Duration(0)))
						Expect(mck.Events()).To(ContainSubstring("server error"))
					})),
				),
			),
			Path(
				Call("with nodes still attached", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetVPC(ctx, gomock.Any()).Return(&linodego.VPC{
						ID:      1,
						Label:   "vpc1",
						Region:  "us-east",
						Updated: new(time.Now()),
						Subnets: []linodego.VPCSubnet{
							{
								Linodes: []linodego.VPCSubnetLinode{{ID: 1}},
							},
						},
					}, nil)
				}),
				OneOf(
					Path(Result("delete requeues", func(ctx context.Context, mck Mock) {
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(BeNumerically(">=", rec.DefaultVPCControllerReconcileDelay))
						Expect(res.RequeueAfter).To(BeNumerically("<=", rec.DefaultVPCControllerReconcileDelay+time.Duration(float64(rec.DefaultVPCControllerReconcileDelay)*rec.RetryJitterFraction)))
						Expect(mck.Logs()).To(ContainSubstring("VPC has node(s) attached, re-queuing VPC deletion"))
					})),
					Path(Result("timeout error", func(ctx context.Context, mck Mock) {
						reconciler.ReconcileTimeout = time.Nanosecond
						res, err := controller.Reconcile(ctx, &linodeVPC)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.RequeueAfter).To(Equal(time.Duration(0)))
						Expect(mck.Events()).To(ContainSubstring("will not delete VPC with node(s) attached"))
						Expect(k8sClient.Get(ctx, objectKey, &linodeVPC)).To(Succeed())
						cond := linodeVPC.GetCondition(string(clusterv1.ReadyCondition))
						Expect(cond).NotTo(BeNil())
						Expect(cond.Status).To(Equal(metav1.ConditionFalse))
						Expect(cond.Reason).To(Equal(clusterv1.NotDeletingReason))
						Expect(cond.Message).To(Equal("skipped due to node(s) attached"))
					})),
				),
			),
			Path(
				Call("with no nodes attached", func(ctx context.Context, mck Mock) {
					getVPC := mck.LinodeClient.EXPECT().GetVPC(ctx, gomock.Any()).Return(&linodego.VPC{
						ID:      1,
						Label:   "vpc1",
						Region:  "us-east",
						Updated: new(time.Now()),
						Subnets: []linodego.VPCSubnet{{}},
					}, nil)
					mck.LinodeClient.EXPECT().DeleteVPC(ctx, gomock.Any()).After(getVPC).Return(nil)
				}),
				Result("delete success", func(ctx context.Context, mck Mock) {
					res, err := controller.Reconcile(ctx, &linodeVPC)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.RequeueAfter).To(Equal(time.Duration(0)))
					k8sClient.Get(ctx, objectKey, &linodeVPC)
					Expect(apierrors.IsNotFound(k8sClient.Get(ctx, objectKey, &linodeVPC))).To(BeTrue())
				}),
			),
		),
	)
})

var _ = Describe("pause handling", Label("vpc", "pause"), func() {
	It("sets paused condition for LinodeVPC when owner Cluster is paused", func(ctx SpecContext) {
		cluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pause-vpc-cluster",
				Namespace: defaultNamespace,
			},
			Spec: clusterv1.ClusterSpec{
				Paused: new(true),
			},
		}
		vpc := &infrav1alpha2.LinodeVPC{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pause-vpc-object",
				Namespace: defaultNamespace,
				Labels: map[string]string{
					clusterv1.ClusterNameLabel: cluster.Name,
				},
			},
			Spec: infrav1alpha2.LinodeVPCSpec{
				Region: "us-ord",
				Subnets: []infrav1alpha2.VPCSubnetCreateOptions{
					{Label: "subnet1", IPv4: "10.2.0.0/24"},
				},
			},
		}

		Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
		Expect(k8sClient.Create(ctx, vpc)).To(Succeed())

		controller := common.NewControllerFor(&LinodeVPCReconciler{
			LinodeClientConfig: scope.ClientConfig{Token: "test-token"},
		}).WithClientForTest(k8sClient)

		_, err := controller.Reconcile(ctx, vpc)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vpc), vpc)).To(Succeed())
		pausedCondition := vpc.GetCondition(clusterv1.PausedCondition)
		Expect(pausedCondition).NotTo(BeNil())
		Expect(pausedCondition.Status).To(Equal(metav1.ConditionTrue))
		Expect(controllerutil.ContainsFinalizer(vpc, infrav1alpha2.VPCFinalizer)).To(BeFalse())
	})

	It("sets and clears paused condition from the upstream pause annotation path", func(ctx SpecContext) {
		vpc := &infrav1alpha2.LinodeVPC{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pause-vpc-annotation",
				Namespace: defaultNamespace,
				Annotations: map[string]string{
					clusterv1.PausedAnnotation: "",
				},
			},
			Spec: infrav1alpha2.LinodeVPCSpec{
				Region: "us-ord",
				Subnets: []infrav1alpha2.VPCSubnetCreateOptions{
					{Label: "subnet1", IPv4: "10.2.0.0/24"},
				},
			},
		}

		Expect(k8sClient.Create(ctx, vpc)).To(Succeed())

		isPaused, _, err := paused.EnsurePausedCondition(ctx, k8sClient, nil, vpc)
		Expect(err).NotTo(HaveOccurred())
		Expect(isPaused).To(BeTrue())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vpc), vpc)).To(Succeed())
		pausedCondition := vpc.GetCondition(clusterv1.PausedCondition)
		Expect(pausedCondition).NotTo(BeNil())
		Expect(pausedCondition.Status).To(Equal(metav1.ConditionTrue))

		delete(vpc.Annotations, clusterv1.PausedAnnotation)
		Expect(k8sClient.Update(ctx, vpc)).To(Succeed())

		isPaused, _, err = paused.EnsurePausedCondition(ctx, k8sClient, nil, vpc)
		Expect(err).NotTo(HaveOccurred())
		Expect(isPaused).To(BeFalse())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vpc), vpc)).To(Succeed())
		pausedCondition = vpc.GetCondition(clusterv1.PausedCondition)
		Expect(pausedCondition).NotTo(BeNil())
		Expect(pausedCondition.Status).To(Equal(metav1.ConditionFalse))
	})
})

var _ = Describe("retained VPC", Label("vpc", "lifecycle"), func() {
	suite := NewControllerSuite(GinkgoT(), mock.MockLinodeClient{})

	var controller reconcile.ObjectReconciler[*infrav1alpha2.LinodeVPC]
	var linodeVPC infrav1alpha2.LinodeVPC
	var reconciler *LinodeVPCReconciler

	suite.BeforeEach(func(ctx context.Context, mck Mock) {
		linodeVPC = infrav1alpha2.LinodeVPC{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "retained-vpc-",
				Namespace:    "default",
				Finalizers:   []string{infrav1alpha2.VPCFinalizer},
			},
			Spec: infrav1alpha2.LinodeVPCSpec{
				VPCID:     new(123),
				Region:    "us-east",
				IPv6Range: []infrav1alpha2.VPCCreateOptionsIPv6{{Range: new("/52")}},
				Subnets: []infrav1alpha2.VPCSubnetCreateOptions{
					{Label: "subnet1", IPv4: "10.0.0.0/8", SubnetID: 1, Retain: true, IPv6Range: []infrav1alpha2.VPCSubnetCreateOptionsIPv6{{Range: new("/56")}}},
					{Label: "subnet2", IPv4: "10.0.1.0/24", SubnetID: 2, IPv6Range: []infrav1alpha2.VPCSubnetCreateOptionsIPv6{{Range: new("/56")}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, &linodeVPC)).To(Succeed())

		// Add deletion timestamp to trigger reconcileDelete
		Expect(k8sClient.Delete(ctx, &linodeVPC)).To(Succeed())

		reconciler = &LinodeVPCReconciler{
			Recorder: mck.Recorder(),
		}
		controller = common.NewControllerFor(reconciler).
			WithClientForTest(k8sClient).
			WithNewScopeForTest(vpcTestNewScopeFunc(mck.LinodeClient)).
			WithLoggerForTest(mck.Logger())

		// Get the resource back to ensure we have the latest state with the deletion timestamp.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC)).To(Succeed())
	})

	AfterEach(func(ctx SpecContext) {
		err := k8sClient.Delete(ctx, &linodeVPC)
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
	})

	suite.Run(
		OneOf(
			Path(
				Call("retained VPC has an attached node on an unretained subnet", func(ctx context.Context, mck Mock) {
					linodeVPC.Spec.Retain = true
					reconciler.ReconcileTimeout = time.Nanosecond
					mck.LinodeClient.EXPECT().GetVPC(ctx, *linodeVPC.Spec.VPCID).Return(&linodego.VPC{
						ID: *linodeVPC.Spec.VPCID,
						Subnets: []linodego.VPCSubnet{
							{ID: linodeVPC.Spec.Subnets[1].SubnetID, Linodes: []linodego.VPCSubnetLinode{{ID: 1}}},
						},
					}, nil)
				}),
				Result("blocked subnet deletion preserves the condition without requeue", func(ctx context.Context, mck Mock) {
					res, err := controller.Reconcile(ctx, &linodeVPC)
					Expect(err).NotTo(HaveOccurred())
					Expect(res.RequeueAfter).To(BeZero())
					Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC)).To(Succeed())
					cond := linodeVPC.GetCondition(string(clusterv1.ReadyCondition))
					Expect(cond).NotTo(BeNil())
					Expect(cond.Status).To(Equal(metav1.ConditionFalse))
					Expect(cond.Reason).To(Equal(clusterv1.NotDeletingReason))
					Expect(cond.Message).To(Equal("will not delete subnet 2 with node(s) attached"))
				}),
			),
			Path(
				Call("retained VPC is not deleted", func(ctx context.Context, mck Mock) {
					linodeVPC.Spec.Retain = true
					mck.LinodeClient.EXPECT().GetVPC(ctx, gomock.Any()).Return(&linodego.VPC{
						ID:      1,
						Label:   "vpc1",
						Region:  "us-east",
						Updated: new(time.Now()),
						IPv6:    []linodego.VPCIPv6Range{{Range: "2001:db8::/52"}},
						Subnets: []linodego.VPCSubnet{
							{ID: 1, Label: "subnet1", IPv4: "10.0.0.0/8", IPv6: []linodego.VPCIPv6Range{{Range: "2001:db8:8:1::/56"}}},
							{ID: 2, Label: "subnet2", IPv4: "10.0.1.0/24", IPv6: []linodego.VPCIPv6Range{{Range: "2001:db8:8:2::/56"}}},
						},
					}, nil)

					mck.LinodeClient.EXPECT().DeleteVPCSubnet(ctx, *linodeVPC.Spec.VPCID, linodeVPC.Spec.Subnets[1].SubnetID).Return(nil)

				}),
				Result("retained success", func(ctx context.Context, mck Mock) {
					_, err := controller.Reconcile(ctx, &linodeVPC)
					Expect(err).NotTo(HaveOccurred())

					Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC))).To(BeTrue())
					Expect(mck.Logs()).To(ContainSubstring("VPC has retain flag, skipping VPC deletion"))
				}),
			),
			Path(
				Call("retained VPC with subnet deletion disabled", func(ctx context.Context, mck Mock) {
					linodeVPC.Spec.Retain = true
					linodeVPC.Spec.Subnets[0].Retain = true
					linodeVPC.Spec.Subnets[1].Retain = true

					mck.LinodeClient.EXPECT().GetVPC(ctx, gomock.Any()).Return(&linodego.VPC{
						ID:      1,
						Label:   "vpc1",
						Region:  "us-east",
						Updated: new(time.Now()),
						Subnets: []linodego.VPCSubnet{
							{ID: 1, Label: "subnet1", IPv4: "10.0.0.0/8"},
							{ID: 2, Label: "subnet2", IPv4: "10.0.1.0/24"},
						},
					}, nil)

				}),
				Result("unretained subnets are not deleted", func(ctx context.Context, mck Mock) {
					_, err := controller.Reconcile(ctx, &linodeVPC)
					Expect(err).NotTo(HaveOccurred())

					Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC))).To(BeTrue())
					Expect(mck.Logs()).NotTo(ContainSubstring("deleting subnet"))
				}),
			),
			Path(
				Call("retained VPC with unretained subnet deletion", func(ctx context.Context, mck Mock) {
					linodeVPC.Spec.Retain = true
					linodeVPC.Spec.Subnets[0].Retain = true
					linodeVPC.Spec.Subnets[1].Retain = false

					mck.LinodeClient.EXPECT().GetVPC(ctx, *linodeVPC.Spec.VPCID).Return(&linodego.VPC{
						ID: *linodeVPC.Spec.VPCID,
						Subnets: []linodego.VPCSubnet{
							{ID: linodeVPC.Spec.Subnets[0].SubnetID},
							{ID: linodeVPC.Spec.Subnets[1].SubnetID},
						},
					}, nil)
					mck.LinodeClient.EXPECT().DeleteVPCSubnet(ctx, *linodeVPC.Spec.VPCID, linodeVPC.Spec.Subnets[1].SubnetID).Return(nil)
				}),
				Result("unretained subnets deleted", func(ctx context.Context, mck Mock) {
					_, err := controller.Reconcile(ctx, &linodeVPC)
					Expect(err).NotTo(HaveOccurred())

					Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC))).To(BeTrue())
					Expect(mck.Logs()).To(ContainSubstring("deleting subnet"))
				}),
			),
		),
	)
})

var _ = Describe("adopt existing VPC", Label("vpc", "lifecycle"), func() {
	suite := NewControllerSuite(GinkgoT(), mock.MockLinodeClient{})

	var controller reconcile.ObjectReconciler[*infrav1alpha2.LinodeVPC]
	var linodeVPC infrav1alpha2.LinodeVPC

	suite.BeforeEach(func(ctx context.Context, mck Mock) {
		linodeVPC = infrav1alpha2.LinodeVPC{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "adopt-vpc-",
				Namespace:    "default",
			},
			Spec: infrav1alpha2.LinodeVPCSpec{
				Region: "us-east",
				Subnets: []infrav1alpha2.VPCSubnetCreateOptions{
					{Label: "adopted-subnet", IPv4: "10.0.0.0/8"},
					{Label: "created-subnet", IPv4: "10.0.1.0/24"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, &linodeVPC)).To(Succeed())

		controller = common.NewControllerFor(&LinodeVPCReconciler{
			Recorder: mck.Recorder(),
		}).WithClientForTest(k8sClient).WithNewScopeForTest(vpcTestNewScopeFunc(mck.LinodeClient))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC)).To(Succeed())
	})

	AfterEach(func(ctx SpecContext) {
		err := k8sClient.Delete(ctx, &linodeVPC)
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
	})

	suite.Run(
		Path(
			Call("adopt existing VPC and create missing subnet", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().ListVPCs(ctx, gomock.Any()).Return([]linodego.VPC{
					{
						ID:     1,
						Label:  "adopt-vpc-",
						Region: "us-east",
						Subnets: []linodego.VPCSubnet{
							{
								ID:    1,
								Label: "adopted-subnet",
								IPv4:  "10.0.0.0/8",
							},
						},
					},
				}, nil)
				mck.LinodeClient.EXPECT().CreateVPCSubnet(ctx, gomock.Any(), 1).Return(&linodego.VPCSubnet{
					ID:    2,
					Label: "created-subnet",
					IPv4:  "10.0.1.0/24",
				}, nil)
			}),
			Result("adopt and create success", func(ctx context.Context, mck Mock) {
				_, err := controller.Reconcile(ctx, &linodeVPC)
				Expect(err).NotTo(HaveOccurred())

				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC)).To(Succeed())
				Expect(len(linodeVPC.Spec.Subnets)).To(Equal(2))
				Expect(linodeVPC.Spec.Subnets[0].SubnetID).To(Equal(1))
				Expect(linodeVPC.Spec.Subnets[1].SubnetID).To(Equal(2))
			}),
		),
	)
})

var _ = Describe("name changing VPC", Label("vpc", "lifecycle"), func() {
	suite := NewControllerSuite(GinkgoT(), mock.MockLinodeClient{})

	var controller reconcile.ObjectReconciler[*infrav1alpha2.LinodeVPC]
	var linodeVPC infrav1alpha2.LinodeVPC

	suite.BeforeEach(func(ctx context.Context, mck Mock) {
		linodeVPC = infrav1alpha2.LinodeVPC{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "changing-vpc-",
				Namespace:    "default",
			},
			Spec: infrav1alpha2.LinodeVPCSpec{
				Region: "us-east",
				Subnets: []infrav1alpha2.VPCSubnetCreateOptions{
					{Label: "changing-subnet", SubnetID: 1, IPv4: "10.0.0.0/8"},
				},
			},
		}
		Expect(k8sClient.Create(ctx, &linodeVPC)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC)).To(Succeed())

		controller = common.NewControllerFor(&LinodeVPCReconciler{
			Recorder: mck.Recorder(),
		}).WithClientForTest(k8sClient).WithNewScopeForTest(vpcTestNewScopeFunc(mck.LinodeClient))
	})

	AfterEach(func(ctx SpecContext) {
		err := k8sClient.Delete(ctx, &linodeVPC)
		if err != nil {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
	})

	suite.Run(
		Path(
			Call("get existing VPC and adapt to name changes", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().ListVPCs(ctx, gomock.Any()).Return([]linodego.VPC{
					{
						ID:     1,
						Label:  "changed-vpc-",
						Region: "us-east",
						Subnets: []linodego.VPCSubnet{
							{
								ID:    1,
								Label: "changed-subnet-",
								IPv4:  "10.0.0.0/8",
							},
						},
					},
				}, nil)
			}),
			Result("reconcile VPC with changed name and create success", func(ctx context.Context, mck Mock) {
				_, err := controller.Reconcile(ctx, &linodeVPC)
				Expect(err).NotTo(HaveOccurred())

				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&linodeVPC), &linodeVPC)).To(Succeed())
				Expect(len(linodeVPC.Spec.Subnets)).To(Equal(1))
				Expect(linodeVPC.Spec.Subnets[0].SubnetID).To(Equal(1))
				Expect(linodeVPC.Spec.Subnets[0].Label).To(Equal("changed-subnet-"))
			}),
		),
	)
})

func vpcTestNewScopeFunc(linodeClient clients.LinodeClient) func(context.Context, clients.K8sClient, *infrav1alpha2.LinodeVPC, *clusterv1.Cluster) (*scope.VPCScope, error) {
	return func(ctx context.Context, k8sClient clients.K8sClient, obj *infrav1alpha2.LinodeVPC, cl *clusterv1.Cluster) (*scope.VPCScope, error) {
		patchHelper, err := patch.NewHelper(obj, k8sClient)
		Expect(err).NotTo(HaveOccurred())

		return &scope.VPCScope{
			Client:       k8sClient,
			PatchHelper:  patchHelper,
			LinodeClient: linodeClient,
			LinodeVPC:    obj,
			Cluster:      cl,
		}, nil
	}
}

func TestLinodeVPCObject(t *testing.T) {
	t.Parallel()

	require.IsType(t, &infrav1alpha2.LinodeVPC{}, (&LinodeVPCReconciler{}).Object())
}

func TestLinodeVPCAddWatches(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, infrav1alpha2.AddToScheme(scheme))
	k8sClient := mock.NewMockK8sClient(gomock.NewController(t))
	k8sClient.EXPECT().Scheme().AnyTimes().Return(scheme)

	require.NotPanics(t, func() {
		(&LinodeVPCReconciler{}).AddWatches(&builder.Builder{}, k8sClient)
	})
}

func TestVPCUpdatePredicate(t *testing.T) {
	t.Parallel()

	oldVPC := &infrav1alpha2.LinodeVPC{
		Spec: infrav1alpha2.LinodeVPCSpec{},
	}
	newVPC := &infrav1alpha2.LinodeVPC{
		Spec: infrav1alpha2.LinodeVPCSpec{
			VPCID: new(123),
		},
	}
	updateEvent := event.UpdateEvent{
		ObjectOld: oldVPC,
		ObjectNew: newVPC,
	}

	require.False(t, vpcUpdatePredicate(updateEvent))
	newVPC.Spec.VPCID = nil
	require.True(t, vpcUpdatePredicate(updateEvent))
}

func TestLinodeVPCNewScope(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	require.NoError(t, infrav1alpha2.AddToScheme(scheme))
	k8sClient := mock.NewMockK8sClient(gomock.NewController(t))
	k8sClient.EXPECT().Scheme().Return(scheme)
	vpc := &infrav1alpha2.LinodeVPC{}
	cluster := &clusterv1.Cluster{}
	reconciler := &LinodeVPCReconciler{LinodeClientConfig: scope.ClientConfig{Token: "test-key"}}

	got, err := reconciler.NewScope(t.Context(), k8sClient, vpc, cluster)

	require.NoError(t, err)
	require.Same(t, k8sClient, got.Client)
	require.Same(t, vpc, got.LinodeVPC)
	require.Same(t, cluster, got.Cluster)
}
