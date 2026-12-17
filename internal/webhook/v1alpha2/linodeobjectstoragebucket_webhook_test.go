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
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/linode/linodego/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha2 "github.com/linode/cluster-api-provider-linode/api/v1alpha2"
	"github.com/linode/cluster-api-provider-linode/mock"

	. "github.com/linode/cluster-api-provider-linode/mock/mocktest"
)

func TestValidateLinodeObjectStorageBucketSpec(t *testing.T) {
	t.Parallel()

	var (
		objvalidator = LinodeObjectStorageBucketCustomValidator{}
		bucket       = infrav1alpha2.LinodeObjectStorageBucket{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeObjectStorageBucketSpec{
				Region: "example",
			},
		}
		region            = linodego.Region{ID: "mock-region"}
		capabilities      = []string{string(linodego.CapabilityObjectStorage)}
		capabilities_zero = []string{}
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("valid", func(ctx context.Context, mck Mock) {
					region := region
					region.Capabilities = slices.Clone(capabilities)
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(&region, nil).AnyTimes()
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					bucket := bucket
					bucket.Spec.Region = "iad"
					assert.Nil(t, objvalidator.validateLinodeObjectStorageBucketSpec(ctx, &bucket, mck.LinodeClient, true))
				}),
			),
			Path(
				Call("valid", func(ctx context.Context, mck Mock) {
					region := region
					region.Capabilities = slices.Clone(capabilities)
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(&region, nil).AnyTimes()
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					bucket := bucket
					bucket.Spec.Region = "us-iad"
					assert.Nil(t, objvalidator.validateLinodeObjectStorageBucketSpec(ctx, &bucket, mck.LinodeClient, true))
				}),
			),
			Path(
				Call("valid", func(ctx context.Context, mck Mock) {
					region := region
					region.Capabilities = slices.Clone(capabilities)
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(&region, nil).AnyTimes()
				}),
				Result("success", func(ctx context.Context, mck Mock) {
					bucket := bucket
					bucket.Spec.Region = "us-iad-1"
					assert.Nil(t, objvalidator.validateLinodeObjectStorageBucketSpec(ctx, &bucket, mck.LinodeClient, true))
				}),
			),
		),
		OneOf(
			Path(
				Call("region ID not present", func(ctx context.Context, mck Mock) {
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(nil, errors.New("invalid region")).AnyTimes()
				}),
				Result("error", func(ctx context.Context, mck Mock) {
					bucket := bucket
					bucket.Spec.Region = "us-1"
					assert.NotNil(t, objvalidator.validateLinodeObjectStorageBucketSpec(ctx, &bucket, mck.LinodeClient, false))
				}),
			),
			Path(
				Call("region does not support Object storage capabilities", func(ctx context.Context, mck Mock) {
					region := region
					region.Capabilities = slices.Clone(capabilities_zero)
					mck.LinodeClient.EXPECT().GetRegion(gomock.Any(), gomock.Any()).Return(&region, nil).AnyTimes()
				}),
				Result("error", func(ctx context.Context, mck Mock) {
					assert.NotNil(t, objvalidator.validateLinodeObjectStorageBucketSpec(ctx, &bucket, mck.LinodeClient, false))
				}),
			),
		),
	)
}

func TestValidateCreateLinodeObjectStorageBucketUsesControllerEndpoint(t *testing.T) {
	var contactedController atomic.Bool
	controllerAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contactedController.Store(true)
		assert.Equal(t, "/v4/regions/us-ord", r.URL.Path)
		assert.Equal(t, "Bearer secret-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"us-ord","capabilities":[%q]}`, linodego.CapabilityObjectStorage)
	}))
	t.Cleanup(controllerAPI.Close)
	secretAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("object storage admission contacted the Secret endpoint")
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(secretAPI.Close)
	t.Setenv("LINODE_URL", controllerAPI.URL)
	t.Setenv("LINODE_API_VERSION", "v4")
	t.Setenv("LINODE_TOKEN", "controller-token")

	k8s := mock.NewMockK8sClient(gomock.NewController(t))
	key := client.ObjectKey{Name: "credentials", Namespace: "example"}
	k8s.EXPECT().Get(gomock.Any(), key, gomock.Any()).SetArg(2, corev1.Secret{Data: map[string][]byte{
		"apiToken": []byte("secret-token"),
		"apiurl":   []byte(secretAPI.URL + "/v4beta"),
	}}).Return(nil)

	bucket := &infrav1alpha2.LinodeObjectStorageBucket{
		Name:      "example-bucket",
		Namespace: key.Namespace,
		Spec: infrav1alpha2.LinodeObjectStorageBucketSpec{
			Region:         "us-ord",
			CredentialsRef: &corev1.SecretReference{Name: key.Name},
		},
	}
	validator := &LinodeObjectStorageBucketCustomValidator{Client: k8s}
	_, err := validator.ValidateCreate(t.Context(), bucket)
	require.NoError(t, err)
	assert.True(t, contactedController.Load(), "object storage admission did not contact the controller endpoint")
}

func TestValidateLinodeObjectStorageBucketUpdate(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockK8sClient := mock.NewMockK8sClient(ctrl)

	var (
		oldBucket = infrav1alpha2.LinodeObjectStorageBucket{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeObjectStorageBucketSpec{
				Region: "example",
			},
		}
		newBucket = infrav1alpha2.LinodeObjectStorageBucket{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeObjectStorageBucketSpec{
				Region: "example",
			},
		}

		validator = &LinodeObjectStorageBucketCustomValidator{Client: mockK8sClient}
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("update", func(ctx context.Context, mck Mock) {

				}),
				Result("success", func(ctx context.Context, mck Mock) {
					_, err := validator.ValidateUpdate(ctx, &oldBucket, &newBucket)
					assert.NoError(t, err)
				}),
			),
		),
	)
}

func TestValidateLinodeObjectStorageBucketDelete(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockK8sClient := mock.NewMockK8sClient(ctrl)

	var (
		bucket = infrav1alpha2.LinodeObjectStorageBucket{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "example",
				Namespace: "example",
			},
			Spec: infrav1alpha2.LinodeObjectStorageBucketSpec{
				Region: "example",
			},
		}

		validator = &LinodeObjectStorageBucketCustomValidator{Client: mockK8sClient}
	)

	NewSuite(t, mock.MockLinodeClient{}).Run(
		OneOf(
			Path(
				Call("delete", func(ctx context.Context, mck Mock) {

				}),
				Result("success", func(ctx context.Context, mck Mock) {
					_, err := validator.ValidateDelete(ctx, &bucket)
					assert.NoError(t, err)
				}),
			),
		),
	)
}
