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
	"errors"
	"fmt"
	"testing"

	"github.com/linode/linodego/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/internal/credentials"
	"github.com/linode/cluster-api-provider-linode/mock"

	. "github.com/linode/cluster-api-provider-linode/mock/mocktest"
)

func TestExtractFQDN(t *testing.T) {
	t.Parallel()

	t.Run("not a LinodeCluster", func(t *testing.T) {
		t.Parallel()
		require.Empty(t, extractFQDN(&corev1.ConfigMap{}))
	})

	t.Run("non-dns", func(t *testing.T) {
		t.Parallel()
		require.Empty(t, extractFQDN(&infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: "cluster",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Network: infrav1alpha2.NetworkSpec{
					DNSRootDomain: "test.net",
				},
			},
		}))
	})

	t.Run("no root domain", func(t *testing.T) {
		t.Parallel()
		require.Empty(t, extractFQDN(&infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: "cluster",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "dns",
				},
			},
		}))
	})

	t.Run("happy path", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, []string{"cluster.test.net"}, extractFQDN(&infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: "cluster",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "dns",
					DNSRootDomain:    "test.net",
				},
			},
		}))
	})

	t.Run("case invariant", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, []string{"cluster.test.net"}, extractFQDN(&infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: "cLuStEr",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "dns",
					DNSRootDomain:    "test.net",
				},
			},
		}))
	})
}

func TestValidateLinodeCluster(t *testing.T) {
	t.Parallel()

	var (
		cluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "example",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "NodeBalancer",
					AdditionalPorts: []infrav1alpha2.LinodeNBPortConfig{
						{
							Port:                 8132,
							NodeBalancerConfigID: new(1234),
						},
					},
				},
			},
		}
		expectedErrorSubString = "spec.region: Not found: \"example\""
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("valid", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, &cluster, SkipAPIValidation)
					require.Empty(t, errs)
				}),
			),
		),
		OneOf(
			Path(Call("invalid region", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, errors.New("invalid region")).AnyTimes()
			})),
		),
		Result("error", func(ctx context.Context, mck Mock) {
			errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, &cluster, SkipAPIValidation)
			for _, err := range errs {
				assert.ErrorContains(t, err, expectedErrorSubString)
			}
		}),
	)
}

func TestValidateLinodeClusterCreate(t *testing.T) {
	t.Setenv("LINODE_TOKEN", "controller-token")
	t.Setenv("LINODE_URL", "http://127.0.0.1:1")
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockK8sClient := mock.NewMockK8sClient(ctrl)

	var (
		cluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "example",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "NodeBalancer",
				},
			},
		}
		clusterLongName = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      longName,
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "example",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "NodeBalancer",
				},
			},
		}
		credentialsRefCluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				CredentialsRef: &corev1.SecretReference{
					Name: "cluster-credentials",
				},
				Region: "us-ord",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "NodeBalancer",
				},
			},
		}
		validator = &linodeClusterValidator{Client: mockK8sClient}
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("invalid request", func(ctx context.Context, mck Mock) {

				}),
				Result("error", func(ctx context.Context, mck Mock) {
					_, err := validator.ValidateCreate(ctx, &cluster)
					assert.ErrorContains(t, err, "\"example\" is invalid: spec.region: Not found:")
				}),
			),
			Path(
				Call("name too long", func(ctx context.Context, mck Mock) {

				}),
				Result("error", func(ctx context.Context, mck Mock) {
					_, err := validator.ValidateCreate(ctx, &clusterLongName)
					assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLinodeClusterLabelLength, maxLinodeClusterLabelLength))
				}),
			),
		),
		OneOf(
			Path(
				Call("verfied linodeClient", func(ctx context.Context, mck Mock) {
					mockK8sClient.EXPECT().Get(ctx, gomock.Any(), gomock.Any()).
						DoAndReturn(func(ctx context.Context, key types.NamespacedName, obj *corev1.Secret, opts ...client.GetOption) error {
							cred := corev1.Secret{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "cluster-credentials",
									Namespace: "example",
								},
								Data: map[string][]byte{
									"apiToken": []byte("token"),
								},
							}
							*obj = cred

							return nil
						}).AnyTimes()
				}),
				Result("valid", func(ctx context.Context, mck Mock) {
					data, err := credentials.APICredentialFromSecretRef(ctx, mockK8sClient, *credentialsRefCluster.Spec.CredentialsRef, cluster.GetNamespace())
					require.NoError(t, err)
					assert.Equal(t, "token", data.Token)
				}),
			),
		),
	)
}

func TestValidateLinodeClusterUpdate(t *testing.T) {
	t.Setenv("LINODE_TOKEN", "controller-token")
	t.Setenv("LINODE_URL", "http://127.0.0.1:1")
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockK8sClient := mock.NewMockK8sClient(ctrl)

	var (
		cluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "example",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "NodeBalancer",
				},
			},
		}
		clusterLongName = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      longName,
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "example",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "NodeBalancer",
				},
			},
		}
		credentialsRefCluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				CredentialsRef: &corev1.SecretReference{
					Name: "cluster-credentials",
				},
				Region: "us-ord",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "NodeBalancer",
				},
			},
		}
		validator = &linodeClusterValidator{Client: mockK8sClient}
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("invalid request", func(ctx context.Context, mck Mock) {

				}),
				Result("error", func(ctx context.Context, mck Mock) {
					_, err := validator.ValidateCreate(ctx, &cluster)
					assert.ErrorContains(t, err, "\"example\" is invalid: spec.region: Not found:")
				}),
			),
			Path(
				Call("name too long", func(ctx context.Context, mck Mock) {

				}),
				Result("error", func(ctx context.Context, mck Mock) {
					_, err := validator.ValidateCreate(ctx, &clusterLongName)
					assert.ErrorContains(t, err, fmt.Sprintf(labelLengthDetailFormat, minLinodeClusterLabelLength, maxLinodeClusterLabelLength))
				}),
			),
		),
		OneOf(
			Path(
				Call("verfied linodeClient", func(ctx context.Context, mck Mock) {
					mockK8sClient.EXPECT().Get(ctx, gomock.Any(), gomock.Any()).
						DoAndReturn(func(ctx context.Context, key types.NamespacedName, obj *corev1.Secret, opts ...client.GetOption) error {
							cred := corev1.Secret{
								ObjectMeta: metav1.ObjectMeta{
									Name:      "cluster-credentials",
									Namespace: "example",
								},
								Data: map[string][]byte{
									"apiToken": []byte("token"),
								},
							}
							*obj = cred

							return nil
						}).AnyTimes()
				}),
				Result("valid", func(ctx context.Context, mck Mock) {
					data, err := credentials.APICredentialFromSecretRef(ctx, mockK8sClient, *credentialsRefCluster.Spec.CredentialsRef, cluster.GetNamespace())
					require.NoError(t, err)
					assert.Equal(t, "token", data.Token)
				}),
			),
		),
	)
}

func TestValidateLinodeClusterDelete(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockK8sClient := mock.NewMockK8sClient(ctrl)

	var (
		cluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "example",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "NodeBalancer",
				},
			},
		}

		validator = &linodeClusterValidator{Client: mockK8sClient}
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("delete", func(ctx context.Context, mck Mock) {

				}),
				Result("success", func(ctx context.Context, mck Mock) {
					_, err := validator.ValidateDelete(ctx, &cluster)
					assert.NoError(t, err)
				}),
			),
		),
	)
}

func TestValidateDNSLinodeCluster(t *testing.T) {
	t.Parallel()

	var (
		validCluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType:    "dns",
					DNSRootDomain:       "test.net",
					DNSUniqueIdentifier: "abc123",
				},
			},
		}
		inValidCluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				Network: infrav1alpha2.NetworkSpec{
					LoadBalancerType: "dns",
				},
			},
		}
	)

	NewSuite(t, mock.MockLinodeClient{}, mock.MockK8sClient{}).Run(
		Call("get region", func(ctx context.Context, mck Mock) {
			mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
		}),
		OneOf(
			Path(
				Call("list clusters", func(ctx context.Context, mck Mock) {
					mck.K8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				}),
				Result("root domain set", func(ctx context.Context, mck Mock) {
					errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, &validCluster, SkipAPIValidation)
					require.Empty(t, errs)
				}),
			),
			Path(Result("no root domain set", func(ctx context.Context, mck Mock) {
				errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, &inValidCluster, SkipAPIValidation)
				for _, err := range errs {
					require.Contains(t, err.Error(), "dnsRootDomain")
				}
			})),
		),
	)
}

func TestValidateDNSLinodeClusterUniqueness(t *testing.T) {
	t.Parallel()

	objectMeta := metav1.ObjectMeta{
		Name:      "existing",
		Namespace: "existing",
	}

	NewSuite(t, mock.MockLinodeClient{}, mock.MockK8sClient{}).Run(
		Call("list error", func(ctx context.Context, mck Mock) {
			mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil)
			mck.K8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("error"))
		}),
		Result("returned error", func(ctx context.Context, mck Mock) {
			errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, &infrav1alpha2.LinodeCluster{
				ObjectMeta: objectMeta,
				Spec: infrav1alpha2.LinodeClusterSpec{
					Region: "us-ord",
					Network: infrav1alpha2.NetworkSpec{
						LoadBalancerType: "dns",
						DNSRootDomain:    "test.net",
					},
				},
			}, SkipAPIValidation)
			require.Len(t, errs, 1)
			require.Contains(t, errs[0].Detail, "failed to list")
		}),
		Call("calls", func(ctx context.Context, mck Mock) {
			mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil)
			mck.K8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, list client.ObjectList, _ ...client.ListOption) error {
				linodeClusterList, ok := list.(*infrav1alpha2.LinodeClusterList)
				if !ok {
					return fmt.Errorf("failed to convert list to LinodeClusterList")
				}

				linodeClusterList.Items = []infrav1alpha2.LinodeCluster{
					{
						ObjectMeta: objectMeta,
					},
				}

				return nil
			})
		}),
		OneOf(
			Path(Result("dnsSubDomainOverride exists", func(ctx context.Context, mck Mock) {
				errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, &infrav1alpha2.LinodeCluster{
					ObjectMeta: objectMeta,
					Spec: infrav1alpha2.LinodeClusterSpec{
						Region: "us-ord",
						Network: infrav1alpha2.NetworkSpec{
							LoadBalancerType:     "dns",
							DNSRootDomain:        "test.net",
							DNSSubDomainOverride: "subdomain",
						},
					},
				}, SkipAPIValidation)
				require.Len(t, errs, 1)
				require.Contains(t, errs[0].Detail, "already exists")
			})),
			Path(Result("dnsUniqueIdentifier exists", func(ctx context.Context, mck Mock) {
				errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, &infrav1alpha2.LinodeCluster{
					ObjectMeta: objectMeta,
					Spec: infrav1alpha2.LinodeClusterSpec{
						Region: "us-ord",
						Network: infrav1alpha2.NetworkSpec{
							LoadBalancerType:    "dns",
							DNSRootDomain:       "test.net",
							DNSUniqueIdentifier: "abc123",
						},
					},
				}, SkipAPIValidation)
				require.Len(t, errs, 1)
				require.Contains(t, errs[0].Detail, "already exists")
			})),
		),
	)
}

func TestValidateVlanAndVPC(t *testing.T) {
	t.Parallel()

	var (
		validCluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				Network: infrav1alpha2.NetworkSpec{
					UseVlan: true,
				},
			},
		}
		inValidCluster = infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				Network: infrav1alpha2.NetworkSpec{
					UseVlan: true,
				},
				VPCRef: &corev1.ObjectReference{
					Namespace: "example",
					Name:      "example",
					Kind:      "LinodeVPC",
				},
			},
		}
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("valid vlan", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, &validCluster, SkipAPIValidation)
					require.Empty(t, errs)
				}),
			),
		),
		OneOf(
			Path(Call("vlan and VPC set", func(ctx context.Context, mck Mock) {
				mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
			})),
		),
		Result("error", func(ctx context.Context, mck Mock) {
			errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, &inValidCluster, SkipAPIValidation)
			for _, err := range errs {
				require.Contains(t, err.Error(), "Cannot use VLANs and VPCs together")
			}
		}),
	)
}

func TestValidateVPCIDAndVPCRef(t *testing.T) {
	t.Parallel()

	var (
		invalidCluster = &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				VPCID:  new(12345),
				VPCRef: &corev1.ObjectReference{
					Namespace: "example",
					Name:      "example",
					Kind:      "LinodeVPC",
				},
			},
		}
		validClusterWithVPCID = &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				VPCID:  new(12345),
			},
		}
		validClusterWithVPCRef = &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				VPCRef: &corev1.ObjectReference{
					Namespace: "example",
					Name:      "example",
					Kind:      "LinodeVPC",
				},
			},
		}
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("valid with VPCID", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
					mck.LinodeClient.EXPECT().GetVPC(gomock.Any(), gomock.Any()).Return(&linodego.VPC{
						ID: 12345,
						Subnets: []linodego.VPCSubnet{
							{
								ID:    1001,
								Label: "subnet-1",
							},
						},
					}, nil).AnyTimes()
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, validClusterWithVPCID, SkipAPIValidation)
					require.Empty(t, errs)
				}),
			),
		),
		OneOf(
			Path(
				Call("valid with VPCRef", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, validClusterWithVPCRef, SkipAPIValidation)
					require.Empty(t, errs)
				}),
			),
		),
		OneOf(
			Path(
				Call("both VPCID and VPCRef set", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
				}),
				Result("error", func(ctx context.Context, mck Mock) {
					errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, invalidCluster, SkipAPIValidation)
					require.NotEmpty(t, errs)
					require.Contains(t, errs[0].Error(), "Cannot specify both VPCID and VPCRef")
				}),
			),
		),
	)
}

func TestValidateNodeBalancerFirewallIDAndNodeBalancerFirewallRef(t *testing.T) {
	t.Parallel()

	var (
		invalidCluster = &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				Network: infrav1alpha2.NetworkSpec{
					NodeBalancerFirewallID: new(5678),
				},
				NodeBalancerFirewallRef: &corev1.ObjectReference{
					Namespace: "example",
					Name:      "example",
					Kind:      "LinodeFirewall",
				},
			},
		}
		validClusterWithFirewallID = &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				Network: infrav1alpha2.NetworkSpec{
					NodeBalancerFirewallID: new(5678),
				},
			},
		}
		validClusterWithFirewallRef = &infrav1alpha2.LinodeCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeClusterSpec{
				Region: "us-ord",
				NodeBalancerFirewallRef: &corev1.ObjectReference{
					Namespace: "example",
					Name:      "example",
					Kind:      "LinodeFirewall",
				},
			},
		}
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("valid with NodeBalancerFirewallID", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, validClusterWithFirewallID, SkipAPIValidation)
					require.Empty(t, errs)
				}),
			),
		),
		OneOf(
			Path(
				Call("valid with NodeBalancerFirewallRef", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, validClusterWithFirewallRef, SkipAPIValidation)
					require.Empty(t, errs)
				}),
			),
		),
		OneOf(
			Path(
				Call("both NodeBalancerFirewallID and NodeBalancerFirewallRef set", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
				}),
				Result("error", func(ctx context.Context, mck Mock) {
					errs := validateLinodeCluster(ctx, mck.LinodeClient, mck.K8sClient, invalidCluster, SkipAPIValidation)
					require.NotEmpty(t, errs)
					require.Contains(t, errs[0].Error(), "Cannot specify both NodeBalancerFirewallID and NodeBalancerFirewallRef")
				}),
			),
		),
	)
}
