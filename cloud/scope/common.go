package scope

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/akamai/AkamaiOPEN-edgegrid-golang/v12/pkg/dns"
	"github.com/akamai/AkamaiOPEN-edgegrid-golang/v12/pkg/edgegrid"
	"github.com/akamai/AkamaiOPEN-edgegrid-golang/v12/pkg/session"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/linode/linodego/v3"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/linode/cluster-api-provider-linode/clients"
	secretcredentials "github.com/linode/cluster-api-provider-linode/internal/credentials"
	"github.com/linode/cluster-api-provider-linode/observability/wrappers/linodeclient"
	"github.com/linode/cluster-api-provider-linode/version"
)

const (
	// defaultClientTimeout is the default timeout for a client Linode API call
	defaultClientTimeout = time.Second * 10

	// MaxBodySize is the max payload size for Akamai edge dns client requests
	maxBody = 131072

	// defaultObjectStorageSignedUrlExpiry is the default expiration for Object Storage signed URls
	defaultObjectStorageSignedUrlExpiry = 15 * time.Minute
)

// ActionType defines the type of action being performed on the resource.
type ActionType uint

const (
	// ActionTypeUnknown indicates that the action being performed is unknown or not specified.
	ActionTypeUnknown ActionType = iota
	// ActionTypeCreate indicates that the action being performed is a create operation.
	ActionTypeCreate
	// ActionTypeUpdate indicates that the action being performed is an update operation.
	ActionTypeUpdate
	// ActionTypeDelete indicates that the action being performed is a delete operation.
	ActionTypeDelete
)

type Option struct {
	set func(client *linodego.Client)
}

func WithRetryCount(c int) Option {
	return Option{
		set: func(client *linodego.Client) {
			client.SetRetryCount(c)
		},
	}
}

type ClientConfig struct {
	Token               string
	BaseUrl             string
	RootCertificatePath string

	Timeout time.Duration
}

func initScopeClients(config ClientConfig, object client.Object, k8sClient clients.K8sClient) (clients.LinodeClient, *patch.Helper, error) {
	linodeClient, err := CreateLinodeClient(config, WithRetryCount(0))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create linode client: %w", err)
	}
	helper, err := patch.NewHelper(object, k8sClient)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to init patch helper: %w", err)
	}
	return linodeClient, helper, nil
}

func CreateLinodeClient(config ClientConfig, opts ...Option) (clients.LinodeClient, error) {
	if config.Token == "" {
		return nil, errors.New("token cannot be empty")
	}

	timeout := defaultClientTimeout
	if config.Timeout != 0 {
		timeout = config.Timeout
	}

	// Use system cert pool if root CA cert was not provided explicitly for this client.
	// Works around linodego not using system certs if LINODE_CA is provided,
	// which affects all clients spawned via linodego.NewClient
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if config.RootCertificatePath == "" {
		systemCertPool, err := x509.SystemCertPool()
		if err != nil {
			return nil, fmt.Errorf("failed to load system cert pool: %w", err)
		}
		tlsConfig.RootCAs = systemCertPool
	}

	httpClient := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			TLSClientConfig: tlsConfig,
		},
	}

	newClient, err := linodego.NewClient(httpClient)
	if err != nil {
		return nil, fmt.Errorf("failed to create linode client: %w", err)
	}
	newClient.SetToken(config.Token)
	if config.RootCertificatePath != "" {
		if err := newClient.SetRootCertificate(config.RootCertificatePath); err != nil {
			return nil, fmt.Errorf("failed to set root certificate path: %w", err)
		}
	}
	if config.BaseUrl != "" {
		if _, err := newClient.UseURL(config.BaseUrl); err != nil {
			return nil, fmt.Errorf("failed to set base URL: %w", err)
		}
	}
	newClient.SetUserAgent(fmt.Sprintf("CAPL/%s", version.GetVersion()))

	for _, opt := range opts {
		opt.set(&newClient)
	}

	return linodeclient.NewLinodeClientWithTracing(
		&newClient,
		linodeclient.DefaultDecorator(),
	), nil
}

var (
	// ErrBlankLinodeToken indicates that the client token is empty or whitespace-only.
	ErrBlankLinodeToken = errors.New("failed to configure linode client: token cannot be blank")
	// ErrSetLinodeAPIURL indicates that the client could not apply the API URL override.
	ErrSetLinodeAPIURL = errors.New("failed to configure linode client: failed to set apiurl")
)

// ConfigureLinodeClient applies Secret credentials to a reconcile-local or admission-local client.
func ConfigureLinodeClient(linodeClient clients.LinodeClient, data secretcredentials.CredentialData) error {
	if strings.TrimSpace(data.Token) == "" {
		return ErrBlankLinodeToken
	}
	linodeClient.SetToken(data.Token)
	if data.URL != "" {
		if _, err := linodeClient.UseURL(data.URL); err != nil {
			return fmt.Errorf("%w: %w", ErrSetLinodeAPIURL, err)
		}
	}
	return nil
}

// ErrConfigureLinodeDNSClient indicates that the DNS client could not be configured.
var ErrConfigureLinodeDNSClient = errors.New("failed to configure linode DNS Client")

// ConfigureLinodeDNSClient applies DNS credentials to a reconcile-local client.
func ConfigureLinodeDNSClient(linodeClient clients.LinodeClient, data secretcredentials.CredentialData) error {
	dnsURL := data.DNSURL
	if dnsURL == "" {
		dnsURL = data.URL
	}
	dnsToken := data.DNSToken
	if dnsToken == "" {
		dnsToken = data.Token
	}
	if err := ConfigureLinodeClient(linodeClient, secretcredentials.CredentialData{Token: dnsToken, URL: dnsURL}); err != nil {
		return fmt.Errorf("%w: %w", ErrConfigureLinodeDNSClient, err)
	}
	return nil
}

// S3ClientBuilder constructs S3 clients from an Object Store credentials secret.
// CreateS3Clients is the production implementation; tests substitute a fake.
type S3ClientBuilder func(context.Context, *corev1.Secret) (clients.S3Client, clients.S3PresignClient, error)

func CreateS3Clients(ctx context.Context, objectStoreCredentials *corev1.Secret) (clients.S3Client, clients.S3PresignClient, error) {
	config, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion("auto"),
		awsconfig.WithRequestChecksumCalculation(aws.RequestChecksumCalculationWhenRequired),
		awsconfig.WithResponseChecksumValidation(aws.ResponseChecksumValidationWhenRequired),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			string(objectStoreCredentials.Data["access"]),
			string(objectStoreCredentials.Data["secret"]),
			"",
		)),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load s3 config: %w", err)
	}

	s3Client := s3.NewFromConfig(config, func(opts *s3.Options) {
		opts.BaseEndpoint = aws.String(string(objectStoreCredentials.Data["endpoint"]))
		opts.UsePathStyle = strings.EqualFold(os.Getenv("LINODE_OBJECT_STORAGE_USE_PATH_STYLE"), "true")
	})
	s3PresignClient := s3.NewPresignClient(s3Client, func(opts *s3.PresignOptions) {
		opts.Expires = defaultObjectStorageSignedUrlExpiry
	})

	return s3Client, s3PresignClient, nil
}

func setUpEdgeDNSInterface() (dnsInterface dns.DNS, err error) {
	edgeRCConfig := edgegrid.Config{
		Host:         os.Getenv("AKAMAI_HOST"),
		AccessToken:  os.Getenv("AKAMAI_ACCESS_TOKEN"),
		ClientToken:  os.Getenv("AKAMAI_CLIENT_TOKEN"),
		ClientSecret: os.Getenv("AKAMAI_CLIENT_SECRET"),
		MaxBody:      maxBody,
	}
	sess, err := session.New(session.WithSigner(&edgeRCConfig))
	if err != nil {
		return nil, err
	}
	return dns.Client(sess), nil
}

func addCredentialsFinalizer(ctx context.Context, crClient clients.K8sClient, credentialsRef corev1.SecretReference, defaultNamespace, finalizer string) error {
	secret, err := secretcredentials.GetSecretFromRef(ctx, crClient, credentialsRef, defaultNamespace)
	if err != nil {
		return err
	}

	controllerutil.AddFinalizer(secret, finalizer)
	if err := crClient.Update(ctx, secret); err != nil {
		return fmt.Errorf("add finalizer to credentials secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return nil
}

func removeCredentialsFinalizer(ctx context.Context, crClient clients.K8sClient, credentialsRef corev1.SecretReference, defaultNamespace, finalizer string) error {
	secret, err := secretcredentials.GetSecretFromRef(ctx, crClient, credentialsRef, defaultNamespace)
	if err != nil {
		return client.IgnoreNotFound(err)
	}

	controllerutil.RemoveFinalizer(secret, finalizer)
	if err := crClient.Update(ctx, secret); err != nil {
		return fmt.Errorf("remove finalizer from credentials secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return nil
}

// toFinalizer converts an object into a valid finalizer key representation
func toFinalizer(obj client.Object) string {
	var (
		gvk       = obj.GetObjectKind().GroupVersionKind()
		group     = gvk.Group
		kind      = strings.ToLower(gvk.Kind)
		namespace = obj.GetNamespace()
		name      = obj.GetName()
	)
	if namespace == "" {
		return fmt.Sprintf("%s.%s/%s", kind, group, name)
	}
	return fmt.Sprintf("%s.%s/%s.%s", kind, group, namespace, name)
}

// GetHash returns sha256 hash of input string
func GetHash(key string) string {
	hash := sha256.Sum256([]byte(key))
	return hex.EncodeToString(hash[:])
}
