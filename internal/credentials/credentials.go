package credentials

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// TODO: This key is hard-coded (for now) to match the externally-managed `manager-credentials` Secret.
	apiTokenSecretKey = "apiToken"
	apiURLSecretKey   = "apiurl"
	dnsTokenSecretKey = "dnsToken"
	dnsURLSecretKey   = "dnsurl"
)

// CredentialData holds the credentials stored in a Secret.
type CredentialData struct {
	Token    string
	URL      string
	DNSToken string
	DNSURL   string
}

// APICredentialFromSecretRef returns the credential data from a referenced Secret.
func APICredentialFromSecretRef(ctx context.Context, reader client.Reader, ref corev1.SecretReference, defaultNamespace string) (CredentialData, error) {
	secret, err := GetSecretFromRef(ctx, reader, ref, defaultNamespace)
	if err != nil {
		return CredentialData{}, err
	}

	// Only the API token is required; the DNS token is optional.
	token, ok := secret.Data[apiTokenSecretKey]
	if !ok {
		return CredentialData{}, fmt.Errorf("no %s key in credentials secret %s/%s", apiTokenSecretKey, ref.Namespace, ref.Name)
	}

	return CredentialData{
		Token:    string(token),
		URL:      string(secret.Data[apiURLSecretKey]),
		DNSToken: string(secret.Data[dnsTokenSecretKey]),
		DNSURL:   string(secret.Data[dnsURLSecretKey]),
	}, nil
}

// GetSecretFromRef resolves a Secret reference, defaulting to the provided namespace.
func GetSecretFromRef(ctx context.Context, reader client.Reader, ref corev1.SecretReference, defaultNamespace string) (*corev1.Secret, error) {
	key := client.ObjectKey{Name: ref.Name, Namespace: ref.Namespace}
	if key.Namespace == "" {
		key.Namespace = defaultNamespace
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, key, &secret); err != nil {
		return nil, fmt.Errorf("get credentials secret %s/%s: %w", key.Namespace, key.Name, err)
	}
	return &secret, nil
}
