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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/mock"
)

func TestVPCResourceClientRouting(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		data    func(string) map[string][]byte
		want    string
		wantErr string
	}{
		{
			name: "no reference",
			want: "default:manager-token",
		},
		{
			name:    "missing Secret",
			data:    func(string) map[string][]byte { return nil },
			wantErr: "get credentials secret project/credentials",
		},
		{
			name: "empty URL",
			data: func(string) map[string][]byte {
				return map[string][]byte{"apiToken": []byte("secret-token"), "apiurl": []byte("")}
			},
			want: "default:secret-token",
		},
		{
			name: "empty token is rejected without a URL override",
			data: func(string) map[string][]byte {
				return map[string][]byte{"apiToken": []byte(""), "apiurl": []byte("")}
			},
			wantErr: "failed to configure linode client: token cannot be blank",
		},
		{
			name: "whitespace-only token is rejected without a URL override",
			data: func(string) map[string][]byte {
				return map[string][]byte{"apiToken": []byte(" \t")}
			},
			wantErr: "failed to configure linode client: token cannot be blank",
		},
		{
			name: "custom URL and token",
			data: func(url string) map[string][]byte {
				return map[string][]byte{"apiToken": []byte("secret-token"), "apiurl": []byte(url + "/v4beta")}
			},
			want: "selected:secret-token",
		},
		{
			name: "invalid URL",
			data: func(string) map[string][]byte {
				return map[string][]byte{"apiToken": []byte("secret-token"), "apiurl": []byte("relative")}
			},
			wantErr: "failed to configure linode client: failed to set apiurl:",
		},
		{
			name: "whitespace-only URL is invalid",
			data: func(string) map[string][]byte {
				return map[string][]byte{"apiToken": []byte("secret-token"), "apiurl": []byte(" ")}
			},
			wantErr: "failed to configure linode client: failed to set apiurl:",
		},
		{
			name: "URL override is rejected when token is empty",
			data: func(url string) map[string][]byte {
				return map[string][]byte{"apiToken": []byte(""), "apiurl": []byte(url + "/v4beta")}
			},
			wantErr: "failed to configure linode client: token cannot be blank",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			requests := make(chan string, 2)
			newServer := func(backend, path string) *httptest.Server {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, path, r.URL.Path)
					requests <- backend + ":" + strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, `{"data":[],"page":1,"pages":1,"results":0}`)
				}))
				t.Cleanup(server.Close)
				return server
			}
			defaultAPI := newServer("default", "/v4/vpcs")
			selectedAPI := newServer("selected", "/v4beta/vpcs")
			vpc := &infrav1alpha2.LinodeVPC{Namespace: "project"}
			k8s := mock.NewMockK8sClient(gomock.NewController(t))
			scheme := runtime.NewScheme()
			require.NoError(t, infrav1alpha2.AddToScheme(scheme))
			k8s.EXPECT().Scheme().Return(scheme)
			if tt.data != nil {
				vpc.Spec.CredentialsRef = &corev1.SecretReference{Name: "credentials"}
				key := types.NamespacedName{Namespace: "project", Name: "credentials"}
				if data := tt.data(selectedAPI.URL); data != nil {
					k8s.EXPECT().Get(gomock.Any(), key, gomock.Any()).SetArg(2, corev1.Secret{Data: data}).Return(nil)
				} else {
					k8s.EXPECT().Get(gomock.Any(), key, gomock.Any()).
						Return(apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, key.Name))
				}
			}
			vpcScope, err := NewVPCScope(t.Context(), ClientConfig{Token: "manager-token", BaseUrl: defaultAPI.URL + "/v4"}, VPCScopeParams{
				Client: k8s, LinodeVPC: vpc,
			})
			require.NoError(t, err)
			err = vpcScope.SetCredentialRefTokenForLinodeClients(t.Context())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			_, err = vpcScope.LinodeClient.ListVPCs(t.Context(), nil)
			require.NoError(t, err)
			select {
			case request := <-requests:
				assert.Equal(t, tt.want, request)
			default:
				t.Fatal("no API request received")
			}
		})
	}
}

func TestValidateVPCScopeParams(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		wantErr bool
		params  VPCScopeParams
	}{
		{
			name:    "Valid VPCScopeParams",
			wantErr: false,
			params: VPCScopeParams{
				LinodeVPC: &infrav1alpha2.LinodeVPC{},
			},
		},
		{
			name:    "Invalid VPCScopeParams",
			wantErr: true,
			params:  VPCScopeParams{},
		},
	}
	for _, tt := range tests {
		testcase := tt
		t.Run(testcase.name, func(t *testing.T) {
			t.Parallel()
			if err := validateVPCScopeParams(testcase.params); (err != nil) != testcase.wantErr {
				t.Errorf("validateVPCScopeParams() error = %v, wantErr %v", err, testcase.wantErr)
			}
		})
	}
}

func TestNewVPCScope(t *testing.T) {
	t.Parallel()
	type args struct {
		apiKey string
		params VPCScopeParams
	}
	tests := []struct {
		name          string
		args          args
		want          *VPCScope
		expectedError error
		expects       func(m *mock.MockK8sClient)
	}{
		{
			name: "Success - Pass in valid args and get a valid VPCScope",
			args: args{
				apiKey: "test-key",
				params: VPCScopeParams{
					LinodeVPC: &infrav1alpha2.LinodeVPC{},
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
			name: "Error - Pass in invalid args and get an error",
			args: args{
				apiKey: "test-key",
				params: VPCScopeParams{},
			},
			expects:       func(mock *mock.MockK8sClient) {},
			expectedError: fmt.Errorf("linodeVPC is required when creating a VPCScope"),
		},
		{
			name: "Error - Pass in valid args but get an error when creating a new linode client",
			args: args{
				apiKey: "",
				params: VPCScopeParams{
					LinodeVPC: &infrav1alpha2.LinodeVPC{},
				},
			},
			expects:       func(mock *mock.MockK8sClient) {},
			expectedError: fmt.Errorf("failed to create linode client: token cannot be empty"),
		},
		{
			name: "Error - Pass in valid args but get an error when creating a new patch helper",
			args: args{
				apiKey: "test-key",
				params: VPCScopeParams{
					LinodeVPC: &infrav1alpha2.LinodeVPC{},
				},
			},
			expectedError: fmt.Errorf("failed to init patch helper:"),
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().Return(runtime.NewScheme())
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

			testcase.args.params.Client = mockK8sClient

			got, err := NewVPCScope(t.Context(), ClientConfig{Token: testcase.args.apiKey}, testcase.args.params)

			if testcase.expectedError != nil {
				assert.ErrorContains(t, err, testcase.expectedError.Error())
			} else {
				assert.NotEmpty(t, got)
			}
		})
	}
}

func TestVPCScopeMethods(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		LinodeVPC *infrav1alpha2.LinodeVPC
		expects   func(mock *mock.MockK8sClient)
	}{
		{
			name: "Success - finalizer should be added to the Linode VPC object",
			LinodeVPC: &infrav1alpha2.LinodeVPC{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-vpc",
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
			name: "AddFinalizer error - finalizer should not be added to the Linode VPC object. Function returns nil since it was already present",
			LinodeVPC: &infrav1alpha2.LinodeVPC{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-vpc",
					Finalizers: []string{infrav1alpha2.VPCFinalizer},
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

			vScope, err := NewVPCScope(
				t.Context(),
				ClientConfig{Token: "test-key"},
				VPCScopeParams{
					Client:    mockK8sClient,
					LinodeVPC: testcase.LinodeVPC,
				},
			)
			if err != nil {
				t.Errorf("NewVPCScope() error = %v", err)
			}

			if err := vScope.AddFinalizer(t.Context()); err != nil {
				t.Errorf("ClusterScope.AddFinalizer() error = %v", err)
			}

			if vScope.LinodeVPC.Finalizers[0] != infrav1alpha2.VPCFinalizer {
				t.Errorf("Finalizer was not added")
			}
		})
	}
}

func TestVPCAddCredentialsRefFinalizer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		LinodeVPC *infrav1alpha2.LinodeVPC
		expects   func(mock *mock.MockK8sClient)
	}{
		{
			name: "Success - finalizer should be added to the Linode VPC credentials Secret",
			LinodeVPC: &infrav1alpha2.LinodeVPC{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-vpc",
				},
				Spec: infrav1alpha2.LinodeVPCSpec{
					CredentialsRef: &corev1.SecretReference{
						Name:      "example",
						Namespace: "test",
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
				}).Times(1)
				mock.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
			},
		},
		{
			name: "No-op - no Linode Cluster credentials Secret",
			LinodeVPC: &infrav1alpha2.LinodeVPC{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-vpc",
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

			vScope, err := NewVPCScope(
				t.Context(),
				ClientConfig{Token: "test-key"},
				VPCScopeParams{
					Client:    mockK8sClient,
					LinodeVPC: testcase.LinodeVPC,
				},
			)
			if err != nil {
				t.Errorf("NewVPCScope() error = %v", err)
			}

			if err := vScope.AddCredentialsRefFinalizer(t.Context()); err != nil {
				t.Errorf("VPCScope.AddCredentialsRefFinalizer() error = %v", err)
			}
		})
	}
}

func TestVPCRemoveCredentialsRefFinalizer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		LinodeVPC *infrav1alpha2.LinodeVPC
		expects   func(mock *mock.MockK8sClient)
	}{
		{
			name: "Success - finalizer should be added to the Linode VPC credentials Secret",
			LinodeVPC: &infrav1alpha2.LinodeVPC{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-vpc",
				},
				Spec: infrav1alpha2.LinodeVPCSpec{
					CredentialsRef: &corev1.SecretReference{
						Name:      "example",
						Namespace: "test",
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
				}).Times(1)
				mock.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
			},
		},
		{
			name: "No-op - no Linode VPC credentials Secret",
			LinodeVPC: &infrav1alpha2.LinodeVPC{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-vpc",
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

			vScope, err := NewVPCScope(
				t.Context(),
				ClientConfig{Token: "test-key"},
				VPCScopeParams{
					Client:    mockK8sClient,
					LinodeVPC: testcase.LinodeVPC,
				},
			)
			if err != nil {
				t.Errorf("NewVPCScope() error = %v", err)
			}

			if err := vScope.RemoveCredentialsRefFinalizer(t.Context()); err != nil {
				t.Errorf("VPCScope.RemoveCredentialsRefFinalizer() error = %v", err)
			}
		})
	}
}

func TestVPCSetCredentialRefTokenForLinodeClients(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		LinodeVPC     *infrav1alpha2.LinodeVPC
		expects       func(mock *mock.MockK8sClient)
		expectedError error
	}{
		{
			name: "Success - Validate APICredentialFromSecretRef() returns API token data and creates a valid VPCScope",
			LinodeVPC: &infrav1alpha2.LinodeVPC{
				Spec: infrav1alpha2.LinodeVPCSpec{
					CredentialsRef: &corev1.SecretReference{
						Namespace: "test-namespace",
						Name:      "test-name",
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
						Data: map[string][]byte{
							"apiToken": []byte("example-api-token"),
						},
					}
					*obj = cred
					return nil
				})
			},
		},
		{
			name: "Error -  error when getting the credentials secret",
			LinodeVPC: &infrav1alpha2.LinodeVPC{
				Spec: infrav1alpha2.LinodeVPCSpec{
					CredentialsRef: &corev1.SecretReference{
						Namespace: "test-namespace",
						Name:      "test-name",
					},
				},
			},
			expects: func(mock *mock.MockK8sClient) {
				mock.EXPECT().Scheme().DoAndReturn(func() *runtime.Scheme {
					s := runtime.NewScheme()
					infrav1alpha2.AddToScheme(s)
					return s
				})
				mock.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(fmt.Errorf("test error"))
			},
			expectedError: fmt.Errorf("credentials from secret ref: get credentials secret test-namespace/test-name: test error"),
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

			vScope, err := NewVPCScope(
				t.Context(),
				ClientConfig{Token: "test-key"},
				VPCScopeParams{
					Client:    mockK8sClient,
					LinodeVPC: testcase.LinodeVPC,
				},
			)
			if err != nil {
				t.Errorf("NewVPCScope() error = %v", err)
			}
			if err := vScope.SetCredentialRefTokenForLinodeClients(t.Context()); err != nil {
				assert.ErrorContains(t, err, testcase.expectedError.Error())
			}
		})
	}
}
