// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"context"
	"crypto/tls"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:defaulter-gen=true

// ServicesOperator is the configuration for the services operator.
type ServicesOperator struct {
	metav1.TypeMeta

	MetricsServer MetricsServerConfig `json:"metricsServer"`

	// WebhookServer configures the admission webhook server. When unset, the
	// manager runs without an admission webhook server and no serving cert
	// is required.
	WebhookServer *WebhookServerConfig `json:"webhookServer,omitempty"`

	// KubeconfigPath is the path to the kubeconfig file pointing at the Milo
	// API server where services resources (Service, MeterDefinition,
	// MonitoredResourceType) are stored. When empty the controller falls back
	// to in-cluster config / $KUBECONFIG via ctrl.GetConfig(), which is
	// useful for local development where the controller and API server share
	// a cluster.
	KubeconfigPath string `json:"kubeconfigPath,omitempty"`

	// ConsumerScopedProjection, when set, switches projection of
	// consumer-facing resources off the all-projects
	// Milo manager and onto a consumer-scoped multicluster manager driven by
	// the consumer provider: the operator engages a consumer project only while
	// it has an active ServiceConsumer for one of ServiceNames, and tears down
	// the resources it projected there when the last consumer goes away. When
	// nil, projection runs on the all-projects manager. This mirrors the
	// WebhookServer pointer-gate above: nil = feature off.
	ConsumerScopedProjection *ConsumerScopedProjectionConfig `json:"consumerScopedProjection,omitempty"`

	// Capabilities configures how AI-assistant capabilities (ServiceAgents)
	// are projected into customer projects.
	//
	// +optional
	Capabilities CapabilitiesConfig `json:"capabilities,omitempty"`
}

// +k8s:deepcopy-gen=true

// CapabilitiesConfig configures projection of ServiceAgents into customer
// projects as CapabilityBindings.
type CapabilitiesConfig struct {
	// EntitlementFreeAgents lists the ServiceAgents, by metadata.name, whose
	// request to reach every project is honoured. A provider asks for that by
	// setting the agent's spec.visibility.entitlement to None, but the request
	// takes effect only for agents named here; any other agent is gated on an
	// Active ServiceEntitlement, as if it had asked for Required.
	//
	// This is how the platform owner, not the publishing service, decides
	// which services are platform-wide (milo-os/service-catalog#93): this
	// config belongs to the operator's deployment, which providers cannot
	// write. Read once at startup; changing it takes a restart, which
	// reconciles every project again. Empty by default, so no agent reaches a
	// project without an entitlement unless listed.
	//
	// +optional
	EntitlementFreeAgents []string `json:"entitlementFreeAgents,omitempty"`
}

// Validate rejects entries that could never name a ServiceAgent, and
// duplicates, so a typo fails the manager at startup instead of silently
// leaving an agent gated.
func (c CapabilitiesConfig) Validate() error {
	seen := make(map[string]struct{}, len(c.EntitlementFreeAgents))
	for i, name := range c.EntitlementFreeAgents {
		if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
			return fmt.Errorf("capabilities.entitlementFreeAgents[%d] %q is not a valid ServiceAgent name: %s",
				i, name, strings.Join(errs, "; "))
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("capabilities.entitlementFreeAgents[%d] %q is listed more than once", i, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// EntitlementFreeAgentSet returns EntitlementFreeAgents as a set.
func (c CapabilitiesConfig) EntitlementFreeAgentSet() map[string]struct{} {
	out := make(map[string]struct{}, len(c.EntitlementFreeAgents))
	for _, name := range c.EntitlementFreeAgents {
		out[name] = struct{}{}
	}
	return out
}

// RestConfig returns the *rest.Config used to connect to the Milo API server.
// When KubeconfigPath is empty it falls back to the standard
// controller-runtime config resolution (in-cluster / $KUBECONFIG).
func (c *ServicesOperator) RestConfig() (*rest.Config, error) {
	if c.KubeconfigPath == "" {
		return ctrl.GetConfig()
	}
	return clientcmd.BuildConfigFromFlags("", c.KubeconfigPath)
}

// +k8s:deepcopy-gen=true

// WebhookServerConfig configures the admission webhook server.
type WebhookServerConfig struct {
	// Host is the address that the server will listen on.
	// Defaults to "" - all addresses.
	Host string `json:"host"`

	// Port is the port number that the server will serve.
	// It will be defaulted to 9443 if unspecified.
	Port int `json:"port"`

	// TLS is the TLS configuration for the webhook server.
	TLS TLSConfig `json:"tls"`

	// ClientCAName is the CA certificate name which server used to verify remote(client)'s certificate.
	ClientCAName string `json:"clientCAName"`
}

func SetDefaults_WebhookServerConfig(obj *WebhookServerConfig) {
	if obj.TLS.CertDir == "" {
		obj.TLS.CertDir = filepath.Join(os.TempDir(), "k8s-webhook-server", "serving-certs")
	}
}

func (c *WebhookServerConfig) Options(ctx context.Context, secretsClient client.Client) webhook.Options {
	opts := webhook.Options{
		Host:     c.Host,
		Port:     c.Port,
		CertDir:  c.TLS.CertDir,
		CertName: c.TLS.CertName,
		KeyName:  c.TLS.KeyName,
	}

	if secretRef := c.TLS.SecretRef; secretRef != nil {
		opts.TLSOpts = c.TLS.Options(ctx, secretsClient)
	}

	return opts
}

// +k8s:deepcopy-gen=true

// ConsumerScopedProjectionConfig configures consumer-scoped projection. When
// present on ServicesOperator, the operator engages a consumer project only
// while it has an active ServiceConsumer for one of ServiceNames and projects
// its consumer-facing resources there, tearing them down when
// the last consumer goes away.
type ConsumerScopedProjectionConfig struct {
	// ProviderProject is the name of the provider Project whose virtual control
	// plane hosts this operator's ServiceConsumer objects. It is the single
	// source of truth for routing — the manager builds providerMgr against this
	// project's control plane and gates startup on its readiness. Required when
	// this block is set; the manager fails fast at startup if it is empty.
	ProviderProject string `json:"providerProject"`

	// ServiceNames is the set of CANONICAL service names
	// (Service.spec.serviceName, e.g. "compute.miloapis.com") this operator
	// owns. Only ServiceConsumers resolving to one of these canonical names are
	// engaged and projected into; a provider project may host ServiceConsumers
	// for other services, which are ignored. Required, non-empty.
	ServiceNames []string `json:"serviceNames"`
}

// +k8s:deepcopy-gen=true

// MetricsServerConfig configures the metrics server.
type MetricsServerConfig struct {
	// SecureServing enables serving metrics via https.
	SecureServing *bool `json:"secureServing,omitempty"`

	// BindAddress is the bind address for the metrics server.
	BindAddress string `json:"bindAddress"`

	// TLS is the TLS configuration for the metrics server.
	TLS TLSConfig `json:"tls"`
}

func SetDefaults_MetricsServerConfig(obj *MetricsServerConfig) {
	if obj.SecureServing == nil {
		obj.SecureServing = ptr.To(true)
	}

	if obj.BindAddress == "" {
		obj.BindAddress = "0"
	}

	if len(obj.TLS.CertDir) == 0 {
		obj.TLS.CertDir = filepath.Join(os.TempDir(), "k8s-metrics-server", "serving-certs")
	}
}

func (c *MetricsServerConfig) Options(ctx context.Context, secretsClient client.Client) metricsserver.Options {
	secureServing := c.SecureServing != nil && *c.SecureServing

	opts := metricsserver.Options{
		SecureServing: secureServing,
		BindAddress:   c.BindAddress,
		CertDir:       c.TLS.CertDir,
		CertName:      c.TLS.CertName,
		KeyName:       c.TLS.KeyName,
	}

	if secureServing {
		opts.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	if secretRef := c.TLS.SecretRef; secretRef != nil {
		opts.TLSOpts = c.TLS.Options(ctx, secretsClient)
	}

	return opts
}

// +k8s:deepcopy-gen=true

// TLSConfig configures TLS certificate management.
type TLSConfig struct {
	// SecretRef is a reference to a secret that contains the server key and certificate.
	SecretRef *corev1.ObjectReference `json:"secretRef,omitempty"`

	// CertDir is the directory that contains the server key and certificate.
	CertDir string `json:"certDir"`

	// CertName is the server certificate name. Defaults to tls.crt.
	CertName string `json:"certName"`

	// KeyName is the server key name. Defaults to tls.key.
	KeyName string `json:"keyName"`
}

func (c *TLSConfig) Options(ctx context.Context, secretsClient client.Client) []func(*tls.Config) {
	var tlsOpts []func(*tls.Config)

	if secretRef := c.SecretRef; secretRef != nil {
		tlsOpts = append(tlsOpts, func(c *tls.Config) {
			logger := ctrl.Log.WithName("tls-client")
			c.GetCertificate = func(clientHello *tls.ClientHelloInfo) (*tls.Certificate, error) {
				logger.Info("getting certificate")

				var secret corev1.Secret
				secretObjectKey := types.NamespacedName{
					Name:      secretRef.Name,
					Namespace: secretRef.Namespace,
				}
				if err := secretsClient.Get(ctx, secretObjectKey, &secret); err != nil {
					return nil, fmt.Errorf("failed to get secret: %w", err)
				}

				cert, err := tls.X509KeyPair(secret.Data["tls.crt"], secret.Data["tls.key"])
				if err != nil {
					return nil, fmt.Errorf("failed to parse certificate: %w", err)
				}

				return &cert, nil
			}
		})
	}

	return tlsOpts
}

func SetDefaults_TLSConfig(obj *TLSConfig) {
	if len(obj.CertName) == 0 {
		obj.CertName = "tls.crt"
	}

	if len(obj.KeyName) == 0 {
		obj.KeyName = "tls.key"
	}
}

// SetDefaults_ServicesOperator sets defaults for ServicesOperator.
// The generated SetObjectDefaults_ServicesOperator handles calling nested
// defaults (MetricsServerConfig, WebhookServerConfig, TLSConfig), so this
// function only sets top-level defaults.
func SetDefaults_ServicesOperator(obj *ServicesOperator) {
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &ServicesOperator{})
		metav1.AddToGroupVersion(s, GroupVersion)
		return nil
	})
}
