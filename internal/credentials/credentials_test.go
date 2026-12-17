package credentials

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/linode/cluster-api-provider-linode/mock"
)

func TestAPICredentialFromSecretRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		ref           corev1.SecretReference
		secret        corev1.Secret
		expected      CredentialData
		expectedError string
	}{
		{
			name: "returns API and DNS credentials",
			ref: corev1.SecretReference{
				Name:      "example",
				Namespace: "test",
			},
			secret: corev1.Secret{
				Data: map[string][]byte{
					apiTokenSecretKey: []byte("example"),
					apiURLSecretKey:   []byte("https://api.example.com"),
					dnsTokenSecretKey: []byte("example-dns"),
					dnsURLSecretKey:   []byte("https://dns.example.com"),
				},
			},
			expected: CredentialData{
				Token:    "example",
				URL:      "https://api.example.com",
				DNSToken: "example-dns",
				DNSURL:   "https://dns.example.com",
			},
		},
		{
			name: "allows an omitted DNS token",
			ref: corev1.SecretReference{
				Name:      "example",
				Namespace: "test",
			},
			secret: corev1.Secret{
				Data: map[string][]byte{
					apiTokenSecretKey: []byte("example"),
				},
			},
			expected: CredentialData{
				Token: "example",
			},
		},
		{
			name: "returns an error when the API token is missing",
			ref: corev1.SecretReference{
				Name:      "example",
				Namespace: "test",
			},
			expectedError: "no apiToken key in credentials secret test/example",
		},
	}

	for _, tt := range tests {
		testCase := tt
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			reader := mock.NewMockK8sClient(ctrl)
			reader.EXPECT().
				Get(gomock.Any(), client.ObjectKey{Name: testCase.ref.Name, Namespace: testCase.ref.Namespace}, gomock.Any()).
				DoAndReturn(func(_ context.Context, _ client.ObjectKey, obj *corev1.Secret, _ ...client.GetOption) error {
					*obj = testCase.secret
					return nil
				})

			data, err := APICredentialFromSecretRef(t.Context(), reader, testCase.ref, "default")
			if testCase.expectedError != "" {
				require.EqualError(t, err, testCase.expectedError)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, testCase.expected, data)
		})
	}
}

func TestGetSecretFromRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		ref           corev1.SecretReference
		getError      error
		expectedKey   client.ObjectKey
		expectedError string
	}{
		{
			name: "uses the referenced namespace",
			ref: corev1.SecretReference{
				Name:      "example",
				Namespace: "test",
			},
			expectedKey: client.ObjectKey{
				Name:      "example",
				Namespace: "test",
			},
		},
		{
			name: "uses the default namespace",
			ref: corev1.SecretReference{
				Name: "example",
			},
			expectedKey: client.ObjectKey{
				Name:      "example",
				Namespace: "default",
			},
		},
		{
			name: "wraps a read error",
			ref: corev1.SecretReference{
				Name:      "example",
				Namespace: "test",
			},
			getError: errors.New("read failed"),
			expectedKey: client.ObjectKey{
				Name:      "example",
				Namespace: "test",
			},
			expectedError: "get credentials secret test/example: read failed",
		},
	}

	for _, tt := range tests {
		testCase := tt
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			ctrl := gomock.NewController(t)
			reader := mock.NewMockK8sClient(ctrl)
			reader.EXPECT().
				Get(gomock.Any(), testCase.expectedKey, gomock.Any()).
				DoAndReturn(func(_ context.Context, key client.ObjectKey, obj *corev1.Secret, _ ...client.GetOption) error {
					obj.Name = key.Name
					obj.Namespace = key.Namespace
					return testCase.getError
				})

			secret, err := GetSecretFromRef(t.Context(), reader, testCase.ref, "default")
			if testCase.expectedError != "" {
				require.EqualError(t, err, testCase.expectedError)
				assert.Nil(t, secret)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, testCase.expectedKey, client.ObjectKeyFromObject(secret))
		})
	}
}
