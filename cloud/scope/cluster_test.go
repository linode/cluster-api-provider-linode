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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/mock"
)

func TestValidateClusterScopeParams(t *testing.T) {
	t.Parallel()
	type args struct {
		params ClusterScopeParams
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			"Valid ClusterScopeParams",
			args{
				params: ClusterScopeParams{
					Cluster:       &clusterv1.Cluster{},
					LinodeCluster: &infrav1alpha2.LinodeCluster{},
				},
			},
			false,
		},
		{
			"Invalid ClusterScopeParams - empty ClusterScopeParams",
			args{
				params: ClusterScopeParams{},
			},
			true,
		},
		{
			"Invalid ClusterScopeParams - no LinodeCluster in ClusterScopeParams",
			args{
				params: ClusterScopeParams{
					Cluster: &clusterv1.Cluster{},
				},
			},
			true,
		},

		{
			"Invalid ClusterScopeParams - no Cluster in ClusterScopeParams",
			args{
				params: ClusterScopeParams{
					LinodeCluster: &infrav1alpha2.LinodeCluster{},
				},
			},
			true,
		},
	}
	for _, tt := range tests {
		testcase := tt
		t.Run(testcase.name, func(t *testing.T) {
			t.Parallel()
			if err := validateClusterScopeParams(testcase.args.params); (err != nil) != testcase.wantErr {
				t.Errorf("validateClusterScopeParams() error = %v, wantErr %v", err, testcase.wantErr)
			}
		})
	}
}

func TestClusterScopeMethods(t *testing.T) {
	t.Parallel()
	type fields struct {
		Cluster           *clusterv1.Cluster
		LinodeCluster     *infrav1alpha2.LinodeCluster
		LinodeMachineList infrav1alpha2.LinodeMachineList
	}

	tests := []struct {
		name    string
		fields  fields
		expects func(mock *mock.MockK8sClient)
	}{
		{
			name: "Success - finalizer should be added to the Linode Cluster object",
			fields: fields{
				Cluster: &clusterv1.Cluster{},
				LinodeCluster: &infrav1alpha2.LinodeCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-cluster",
					},
				},
			},
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().DoAndReturn(func() *runtime.Scheme {
					s := runtime.NewScheme()
					infrav1alpha2.AddToScheme(s)
					return s
				}).Times(2)
				mock.EXPECT().Patch(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			},
		},
		{
			name: "AddFinalizer error - finalizer should not be added to the Linode Cluster object. Function returns nil since it was already present",
			fields: fields{
				Cluster:           &clusterv1.Cluster{},
				LinodeMachineList: infrav1alpha2.LinodeMachineList{},
				LinodeCluster: &infrav1alpha2.LinodeCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-cluster",
						Finalizers: []string{infrav1alpha2.ClusterFinalizer},
					},
				},
			},
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().DoAndReturn(func() *runtime.Scheme {
					s := runtime.NewScheme()
					infrav1alpha2.AddToScheme(s)
					return s
				}).Times(1)
			},
		},
	}
	for _, tt := range tests {
		testcase := tt
		t.Run(testcase.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockK8sClient := mock.NewMockK8sClient(ctrl)

			testcase.expects(mockK8sClient)

			cScope, err := NewClusterScope(
				t.Context(),
				ClientConfig{Token: "test-key"},
				ClientConfig{Token: "test-key"},
				ClusterScopeParams{
					Cluster:           testcase.fields.Cluster,
					LinodeMachineList: testcase.fields.LinodeMachineList,
					LinodeCluster:     testcase.fields.LinodeCluster,
					Client:            mockK8sClient,
				})
			if err != nil {
				t.Errorf("NewClusterScope() error = %v", err)
			}

			if err := cScope.AddFinalizer(t.Context()); err != nil {
				t.Errorf("ClusterScope.AddFinalizer() error = %v", err)
			}

			if cScope.LinodeCluster.Finalizers[0] != infrav1alpha2.ClusterFinalizer {
				t.Errorf("Finalizer was not added")
			}
		})
	}
}

func TestNewClusterScope(t *testing.T) {
	t.Parallel()
	type args struct {
		apiKey    string
		dnsApiKey string
		params    ClusterScopeParams
	}
	tests := []struct {
		name          string
		args          args
		expectedError error
		expects       func(mock *mock.MockK8sClient)
	}{
		{
			name: "Success - Pass in valid args and get a valid ClusterScope",
			args: args{
				apiKey:    "test-key",
				dnsApiKey: "test-key",
				params: ClusterScopeParams{
					Cluster:       &clusterv1.Cluster{},
					LinodeCluster: &infrav1alpha2.LinodeCluster{},
				},
			},
			expectedError: nil,
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().DoAndReturn(func() *runtime.Scheme {
					s := runtime.NewScheme()
					infrav1alpha2.AddToScheme(s)
					return s
				})
			},
		},
		{
			name: "Error - ValidateClusterScopeParams triggers error because ClusterScopeParams is empty",
			args: args{
				apiKey:    "test-key",
				dnsApiKey: "test-key",
				params:    ClusterScopeParams{},
			},
			expectedError: fmt.Errorf("cluster is required when creating a ClusterScope"),
			expects:       func(mock *mock.MockK8sClient) {},
		},
		{
			name: "Error - patchHelper returns error. Checking error handle for when new patchHelper is invoked",
			args: args{
				apiKey: "test-key",
				params: ClusterScopeParams{
					Cluster:       &clusterv1.Cluster{},
					LinodeCluster: &infrav1alpha2.LinodeCluster{},
				},
			},
			expectedError: fmt.Errorf("failed to init patch helper:"),
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().Return(runtime.NewScheme())
			},
		},
		{
			name: "Error - createLinodeCluster throws an error for passing empty apiKey. Unable to create a valid ClusterScope",
			args: args{
				apiKey:    "",
				dnsApiKey: "",
				params: ClusterScopeParams{
					Cluster:       &clusterv1.Cluster{},
					LinodeCluster: &infrav1alpha2.LinodeCluster{},
				},
			},
			expectedError: fmt.Errorf("failed to create linode client: token cannot be empty"),
			expects:       func(mock *mock.MockK8sClient) {},
		},
	}

	for _, tt := range tests {
		testcase := tt
		t.Run(testcase.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockK8sClient := mock.NewMockK8sClient(ctrl)

			testcase.expects(mockK8sClient)

			testcase.args.params.Client = mockK8sClient

			got, err := NewClusterScope(t.Context(), ClientConfig{Token: testcase.args.apiKey}, ClientConfig{Token: testcase.args.dnsApiKey}, testcase.args.params)

			if testcase.expectedError != nil {
				assert.ErrorContains(t, err, testcase.expectedError.Error())
			} else {
				assert.NotEmpty(t, got)
			}
		})
	}
}

func TestRemoveCredentialsRefFinalizer(t *testing.T) {
	t.Parallel()
	type fields struct {
		Cluster           *clusterv1.Cluster
		LinodeCluster     *infrav1alpha2.LinodeCluster
		LinodeMachineList infrav1alpha2.LinodeMachineList
	}

	tests := []struct {
		name    string
		fields  fields
		expects func(mock *mock.MockK8sClient)
	}{
		{
			name: "Success - finalizer should be removed from the Linode Cluster credentials Secret",
			fields: fields{
				Cluster:           &clusterv1.Cluster{},
				LinodeMachineList: infrav1alpha2.LinodeMachineList{},
				LinodeCluster: &infrav1alpha2.LinodeCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-cluster",
					},
					Spec: infrav1alpha2.LinodeClusterSpec{
						CredentialsRef: &corev1.SecretReference{
							Name:      "example",
							Namespace: "test",
						},
					},
				},
			},
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().DoAndReturn(func() *runtime.Scheme {
					s := runtime.NewScheme()
					infrav1alpha2.AddToScheme(s)
					return s
				})
				mock.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, key types.NamespacedName, obj *corev1.Secret, opts ...client.GetOption) error {
					cred := corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "example",
							Namespace: "test",
						},
						Data: map[string][]byte{
							"apiToken": []byte("example"),
						},
					}
					*obj = cred

					return nil
				}).AnyTimes()
				mock.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
			},
		},
		{
			name: "No-op - no Linode Cluster credentials Secret",
			fields: fields{
				Cluster:           &clusterv1.Cluster{},
				LinodeMachineList: infrav1alpha2.LinodeMachineList{},
				LinodeCluster: &infrav1alpha2.LinodeCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-cluster",
					},
				},
			},
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().DoAndReturn(func() *runtime.Scheme {
					s := runtime.NewScheme()
					infrav1alpha2.AddToScheme(s)
					return s
				})
			},
		},
	}
	for _, tt := range tests {
		testcase := tt
		t.Run(testcase.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockK8sClient := mock.NewMockK8sClient(ctrl)

			testcase.expects(mockK8sClient)

			cScope, err := NewClusterScope(
				t.Context(),
				ClientConfig{Token: "test-key"},
				ClientConfig{Token: "test-key"},
				ClusterScopeParams{
					Cluster:           testcase.fields.Cluster,
					LinodeCluster:     testcase.fields.LinodeCluster,
					LinodeMachineList: testcase.fields.LinodeMachineList,
					Client:            mockK8sClient,
				})
			if err != nil {
				t.Errorf("NewClusterScope() error = %v", err)
			}

			if err := cScope.RemoveCredentialsRefFinalizer(t.Context()); err != nil {
				t.Errorf("ClusterScope.RemoveCredentialsRefFinalizer() error = %v", err)
			}
		})
	}
}

type clusterDNSCredentialTest struct {
	name          string
	data          map[string][]byte
	apiURL        string
	dnsToken      string
	dnsURL        string
	dnsURLInvalid bool
	apiTokenErr   bool
	dnsTokenErr   bool
}

func expectResourceCredentialCalls(resourceClient *mock.MockLinodeClient, testCase clusterDNSCredentialTest) {
	if testCase.apiTokenErr {
		resourceClient.EXPECT().UseURL(gomock.Any()).Times(0)
		return
	}
	tokenCall := resourceClient.EXPECT().SetToken(string(testCase.data["apiToken"]))
	if testCase.apiURL != "" {
		resourceClient.EXPECT().UseURL(testCase.apiURL).After(tokenCall).Return(nil, nil)
	}
}

func expectDNSCredentialCalls(dnsClient *mock.MockLinodeClient, testCase clusterDNSCredentialTest) {
	if testCase.apiTokenErr || testCase.dnsTokenErr {
		dnsClient.EXPECT().UseURL(gomock.Any()).Times(0)
		return
	}
	if testCase.dnsToken == "" {
		return
	}
	tokenCall := dnsClient.EXPECT().SetToken(testCase.dnsToken)
	if testCase.dnsURL == "" {
		return
	}
	var useURLErr error
	if testCase.dnsURLInvalid {
		useURLErr = errors.New("invalid URL")
	}
	dnsClient.EXPECT().UseURL(testCase.dnsURL).After(tokenCall).Return(nil, useURLErr)
}

func expectClusterCredentialCalls(
	k8sClient *mock.MockK8sClient,
	resourceClient, dnsClient *mock.MockLinodeClient,
	cluster *infrav1alpha2.LinodeCluster,
	testCase clusterDNSCredentialTest,
) {
	if testCase.data == nil {
		resourceClient.EXPECT().SetToken(gomock.Any()).Times(0)
		resourceClient.EXPECT().UseURL(gomock.Any()).Times(0)
		dnsClient.EXPECT().SetToken(gomock.Any()).Times(0)
		dnsClient.EXPECT().UseURL(gomock.Any()).Times(0)
		return
	}

	cluster.Spec.CredentialsRef = &corev1.SecretReference{Name: "credentials", Namespace: "test"}
	k8sClient.EXPECT().Get(gomock.Any(), client.ObjectKey{Namespace: "test", Name: "credentials"}, gomock.Any()).
		SetArg(2, corev1.Secret{Data: testCase.data}).Return(nil)
	expectResourceCredentialCalls(resourceClient, testCase)
	expectDNSCredentialCalls(dnsClient, testCase)
}

func TestClusterDNSCredentialSelection(t *testing.T) {
	t.Parallel()

	for _, tt := range []clusterDNSCredentialTest{
		{
			name:     "explicit DNS credentials",
			data:     map[string][]byte{"apiToken": []byte("api"), "apiurl": []byte("https://api.example.com"), "dnsToken": []byte("dns"), "dnsurl": []byte("https://dns.example.com")},
			apiURL:   "https://api.example.com",
			dnsToken: "dns",
			dnsURL:   "https://dns.example.com",
		},
		{
			name:     "explicit DNS credentials without an API URL",
			data:     map[string][]byte{"apiToken": []byte("api"), "dnsToken": []byte("dns"), "dnsurl": []byte("https://dns.example.com")},
			dnsToken: "dns",
			dnsURL:   "https://dns.example.com",
		},
		{
			name:     "explicit DNS token uses the API URL when DNS URL is omitted",
			data:     map[string][]byte{"apiToken": []byte("api"), "apiurl": []byte("https://api.example.com"), "dnsToken": []byte("dns")},
			apiURL:   "https://api.example.com",
			dnsToken: "dns",
			dnsURL:   "https://api.example.com",
		},
		{
			name:     "explicit DNS URL takes precedence while DNS token falls back",
			data:     map[string][]byte{"apiToken": []byte("api"), "apiurl": []byte("https://api.example.com"), "dnsurl": []byte("https://dns.example.com")},
			apiURL:   "https://api.example.com",
			dnsToken: "api",
			dnsURL:   "https://dns.example.com",
		},
		{
			name:     "DNS credentials fall back to API credentials",
			data:     map[string][]byte{"apiToken": []byte("api"), "apiurl": []byte("https://api.example.com")},
			apiURL:   "https://api.example.com",
			dnsToken: "api",
			dnsURL:   "https://api.example.com",
		},
		{
			name:     "explicit DNS URL falls back to API token",
			data:     map[string][]byte{"apiToken": []byte("api"), "dnsurl": []byte("https://dns.example.com")},
			dnsToken: "api",
			dnsURL:   "https://dns.example.com",
		},
		{
			name:     "empty DNS credentials fall back to API credentials",
			data:     map[string][]byte{"apiToken": []byte("api"), "apiurl": []byte("https://api.example.com"), "dnsToken": {}, "dnsurl": {}},
			apiURL:   "https://api.example.com",
			dnsToken: "api",
			dnsURL:   "https://api.example.com",
		},
		{
			name:     "missing DNS token falls back to API token without URL",
			data:     map[string][]byte{"apiToken": []byte("api")},
			dnsToken: "api",
		},
		{
			name:     "explicit DNS token without URL keeps controller URL",
			data:     map[string][]byte{"apiToken": []byte("api"), "dnsToken": []byte("dns")},
			dnsToken: "dns",
		},
		{
			name:          "invalid DNS URL does not fall back to API URL",
			data:          map[string][]byte{"apiToken": []byte("api"), "apiurl": []byte("https://api.example.com"), "dnsurl": []byte("relative")},
			apiURL:        "https://api.example.com",
			dnsToken:      "api",
			dnsURL:        "relative",
			dnsURLInvalid: true,
		},
		{
			name:        "API URL requires an API token",
			data:        map[string][]byte{"apiToken": {}, "apiurl": []byte("https://api.example.com")},
			apiURL:      "https://api.example.com",
			apiTokenErr: true,
		},
		{
			name:        "rejects whitespace-only DNS token (no URL override)",
			data:        map[string][]byte{"apiToken": []byte("api"), "dnsToken": []byte(" ")},
			dnsTokenErr: true,
		},
		{
			name:        "rejects whitespace-only DNS token (with URL override)",
			data:        map[string][]byte{"apiToken": []byte("api"), "dnsToken": []byte(" "), "dnsurl": []byte("https://dns.example.com")},
			dnsURL:      "https://dns.example.com",
			dnsTokenErr: true,
		},
		{name: "no reference"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			k8sClient := mock.NewMockK8sClient(ctrl)
			resourceClient := mock.NewMockLinodeClient(ctrl)
			dnsClient := mock.NewMockLinodeClient(ctrl)
			cluster := &infrav1alpha2.LinodeCluster{}
			expectClusterCredentialCalls(k8sClient, resourceClient, dnsClient, cluster, tt)
			clusterScope := &ClusterScope{
				Client:              k8sClient,
				LinodeClient:        resourceClient,
				LinodeDomainsClient: dnsClient,
				LinodeCluster:       cluster,
			}
			err := clusterScope.SetCredentialRefTokenForLinodeClients(t.Context())
			switch {
			case tt.apiTokenErr:
				require.ErrorIs(t, err, ErrBlankLinodeToken)
			case tt.dnsTokenErr:
				require.ErrorIs(t, err, ErrConfigureLinodeDNSClient)
				require.ErrorIs(t, err, ErrBlankLinodeToken)
				require.ErrorContains(t, err, "failed to configure linode DNS Client: failed to configure linode client: token cannot be blank")
			case tt.dnsURLInvalid:
				require.ErrorIs(t, err, ErrConfigureLinodeDNSClient)
				require.ErrorIs(t, err, ErrSetLinodeAPIURL)
				require.ErrorContains(t, err, "failed to configure linode DNS Client: failed to configure linode client: failed to set apiurl: invalid URL")
			default:
				require.NoError(t, err)
			}
		})
	}
}

func TestClusterSetCredentialRefTokenForLinodeClients(t *testing.T) {
	t.Parallel()
	type fields struct {
		Cluster           *clusterv1.Cluster
		LinodeCluster     *infrav1alpha2.LinodeCluster
		LinodeMachineList infrav1alpha2.LinodeMachineList
	}

	tests := []struct {
		name          string
		fields        fields
		expects       func(mock *mock.MockK8sClient)
		expectedError error
	}{
		{
			name: "Success - Validate APICredentialFromSecretRef() returns API token data",
			fields: fields{
				Cluster:           &clusterv1.Cluster{},
				LinodeMachineList: infrav1alpha2.LinodeMachineList{},
				LinodeCluster: &infrav1alpha2.LinodeCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-cluster",
					},
					Spec: infrav1alpha2.LinodeClusterSpec{
						CredentialsRef: &corev1.SecretReference{
							Name:      "example",
							Namespace: "test",
						},
					},
				},
			},
			expectedError: nil,
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().DoAndReturn(func() *runtime.Scheme {
					s := runtime.NewScheme()
					infrav1alpha2.AddToScheme(s)
					return s
				})
				mock.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, key types.NamespacedName, obj *corev1.Secret, opts ...client.GetOption) error {
					cred := corev1.Secret{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "example",
							Namespace: "test",
						},
						Data: map[string][]byte{
							"apiToken": []byte("example"),
						},
					}
					*obj = cred

					return nil
				}).AnyTimes()
			},
		},
		{
			name: "Error -  error when getting the credentials secret",
			fields: fields{
				Cluster:           &clusterv1.Cluster{},
				LinodeMachineList: infrav1alpha2.LinodeMachineList{},
				LinodeCluster: &infrav1alpha2.LinodeCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-cluster",
					},
					Spec: infrav1alpha2.LinodeClusterSpec{
						CredentialsRef: &corev1.SecretReference{
							Name:      "example",
							Namespace: "test",
						},
					},
				},
			},
			expectedError: fmt.Errorf("credentials from secret ref: get credentials secret test/example: test error"),
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().DoAndReturn(func() *runtime.Scheme {
					s := runtime.NewScheme()
					infrav1alpha2.AddToScheme(s)
					return s
				})
				mock.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(fmt.Errorf("test error"))
			},
		},
	}
	for _, tt := range tests {
		testcase := tt
		t.Run(testcase.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockK8sClient := mock.NewMockK8sClient(ctrl)

			testcase.expects(mockK8sClient)

			cScope, err := NewClusterScope(
				t.Context(),
				ClientConfig{Token: "test-key"},
				ClientConfig{Token: "test-key"},
				ClusterScopeParams{
					Cluster:           testcase.fields.Cluster,
					LinodeCluster:     testcase.fields.LinodeCluster,
					LinodeMachineList: testcase.fields.LinodeMachineList,
					Client:            mockK8sClient,
				})
			if err != nil {
				t.Errorf("NewClusterScope() error = %v", err)
			}

			if err := cScope.SetCredentialRefTokenForLinodeClients(t.Context()); err != nil {
				assert.ErrorContains(t, err, testcase.expectedError.Error())
			}
		})
	}
}
