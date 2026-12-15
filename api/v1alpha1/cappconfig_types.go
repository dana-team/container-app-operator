package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// HostnamePattern defines a regex pattern for validating Capp hostnames.
type HostnamePattern struct {
	// Match is a regex used to match Capp hostnames.
	// The regex is anchored, so it must match the whole hostname (e.g. ".*\.example\.com"
	// does not match "app.example.com.other.net").
	// +kubebuilder:validation:MinLength=1
	Match string `json:"match"`
	// Explanation is a human-readable description shown in webhook error messages.
	// +kubebuilder:validation:MaxLength=100
	// +optional
	Explanation string `json:"explanation,omitempty"`
}

// CappConfigSpec defines the desired state of CappConfig
type CappConfigSpec struct {
	// +kubebuilder:validation:Required
	DNSConfig DNSConfig `json:"dnsConfig"`

	// +kubebuilder:validation:Required
	AutoscaleConfig AutoscaleConfig `json:"autoscaleConfig"`

	// DefaultResources is the default resources to be assigned to Capp.
	// If other resources are specified then they override the default values.
	DefaultResources corev1.ResourceRequirements `json:"defaultResources"`

	// AllowedHostnamePatterns is a list of hostname patterns used to validate Capp hostnames.
	// If the Capp hostname matches a pattern, it is allowed to be created.
	// Defaults to an empty list (all hostnames denied) if not specified.
	// +kubebuilder:default:={}
	AllowedHostnamePatterns []HostnamePattern `json:"allowedHostnamePatterns"`

	// RevisionHistoryLimit defines how many CappRevisions will be retained
	// +kubebuilder:default:=10
	// +kubebuilder:validation:Minimum=1
	RevisionHistoryLimit int `json:"revisionHistoryLimit,omitempty"`

	// GatewayAPI makes the operator route Capp hostnames through Gateway API objects that it creates itself,
	// instead of through Knative DomainMappings. Set it when Knative uses the net-gateway-api ingress, where a
	// DomainMapping's backend is an ExternalName Service that implementations such as Envoy Gateway refuse.
	// When unset, hostnames are served through DomainMappings. See docs/gateway-api-routing.md.
	// +optional
	GatewayAPI *GatewayAPIConfig `json:"gatewayAPI,omitempty"`

	// ImageUpdate configures registry polling for tracked Capps.
	// +optional
	// +kubebuilder:default:={pollInterval:"5m"}
	ImageUpdate CappConfigImageUpdate `json:"imageUpdate,omitempty"`
}

// CappConfigImageUpdate configures registry polling for all tracked Capps.
type CappConfigImageUpdate struct {
	// PollInterval is the interval between registry observations.
	// +kubebuilder:default:="5m"
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m')",message="pollInterval must be at least one minute"
	PollInterval string `json:"pollInterval,omitempty"`
}

// GatewayTLSMode selects how HTTPS is served for a Capp hostname when GatewayAPI is set.
type GatewayTLSMode string

const (
	// GatewayTLSModeListenerSet creates a cert-manager Certificate and a ListenerSet with an HTTPS listener
	// for each Capp with tlsEnabled. The ListenerSet is attached to the Gateway.
	GatewayTLSModeListenerSet GatewayTLSMode = "ListenerSet"

	// GatewayTLSModeGateway creates no per-Capp Certificate or listener. An HTTPS listener of the Gateway itself,
	// such as a wildcard listener for the DNS zone, serves the hostname.
	GatewayTLSModeGateway GatewayTLSMode = "Gateway"
)

// GatewayAPIConfig defines the Gateway API objects that Capp hostnames are routed through.
type GatewayAPIConfig struct {
	// Gateway is the Gateway that hostname routes and ListenerSets attach to. It is normally the Gateway
	// of the external-gateways entry in Knative's config-gateway ConfigMap.
	Gateway NamespacedName `json:"gateway"`

	// LocalGatewayService is the Service in front of Knative's cluster-local gateway: the service of the
	// local-gateways entry in Knative's config-gateway ConfigMap. Hostname traffic is sent to it with the
	// Host header rewritten to the Knative Service's cluster-local name, which is the path a DomainMapping takes.
	LocalGatewayService ServiceReference `json:"localGatewayService"`

	// TLSMode selects how HTTPS is served for Capps with tlsEnabled.
	// +kubebuilder:validation:Enum=ListenerSet;Gateway
	// +kubebuilder:default:=ListenerSet
	// +optional
	TLSMode GatewayTLSMode `json:"tlsMode,omitempty"`

	// HTTPSPort is the port of the HTTPS listener in each ListenerSet. It must be a port that the
	// Gateway's load balancer exposes.
	// +kubebuilder:default:=443
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	HTTPSPort int32 `json:"httpsPort,omitempty"`
}

// NamespacedName identifies a namespaced object.
type NamespacedName struct {
	// Name is the name of the object.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Namespace is the namespace of the object.
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
}

// ServiceReference identifies a port of a Service.
type ServiceReference struct {
	// Name is the name of the Service.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Namespace is the namespace of the Service.
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
	// Port is the Service port that serves HTTP.
	// +kubebuilder:default:=80
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`
}

// IssuerRef identifies a cert-manager issuer by name, kind, and API group.
type IssuerRef struct {
	// Name is the name of the certificate issuer.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Kind is the kind of the certificate issuer (e.g. ClusterIssuer).
	// +kubebuilder:validation:MinLength=1
	Kind string `json:"kind"`
	// Group is the API group of the certificate issuer (e.g. cert-manager.io).
	// +kubebuilder:validation:MinLength=1
	Group string `json:"group"`
}

type DNSConfig struct {
	// Zone defines the DNS zone for Capp Hostnames.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self.endsWith('.')",message="zone must end with '.'"
	Zone string `json:"zone"`
	// CNAME defines the CNAME record that will be used for Capp Hostnames.
	// +kubebuilder:validation:MinLength=1
	CNAME string `json:"cname"`
	// TTL defines the TTL, in seconds, of the CNAME records created for Capp Hostnames.
	// When unset, the DNS provider default (3600) is used.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TTL *int32 `json:"ttl,omitempty"`
	// Provider defines the DNS provider.
	// +kubebuilder:validation:MinLength=1
	Provider string `json:"provider"`
	// IssuerRef identifies the cert-manager issuer used to issue certificates.
	IssuerRef IssuerRef `json:"issuerRef"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.maxActivationScale) || self.maxActivationScale >= self.activationScale",message="maxActivationScale must be greater than or equal to activationScale"
// +kubebuilder:validation:XValidation:rule="!has(self.maxActivationScale) || self.maxActivationScale <= self.maxReplicasLimit",message="maxActivationScale must be less than or equal to maxReplicasLimit"
type AutoscaleConfig struct {
	// RPS is the desired requests per second to trigger upscaling.
	// +kubebuilder:validation:Minimum=1
	RPS int `json:"rps"`
	// CPU is the desired CPU utilization to trigger upscaling.
	// +kubebuilder:validation:Minimum=1
	CPU int `json:"cpu"`
	// Memory is the desired memory utilization to trigger upscaling.
	// +kubebuilder:validation:Minimum=1
	Memory int `json:"memory"`
	// Concurrency is the maximum concurrency of a Capp.
	// +kubebuilder:validation:Minimum=1
	Concurrency int `json:"concurrency"`
	// ActivationScale is the default activationScale for Capps that do not set one:
	// the minimum number of replicas a scale-to-zero Capp scales up to when activated.
	// A value of 1 uses Knative's default behavior (a single replica on activation).
	// +kubebuilder:default:=3
	// +kubebuilder:validation:Minimum=1
	ActivationScale int `json:"activationScale"`
	// MaxActivationScale is the maximum allowed value for a Capp's activationScale.
	// It must be at least activationScale. When unset, Capps may not exceed activationScale.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxActivationScale *int `json:"maxActivationScale,omitempty"`
	// MinReplicasLimit is the global minimum scale. (maximum allowed value for minReplicas).
	// +kubebuilder:validation:Minimum=1
	MinReplicasLimit int `json:"minReplicasLimit"`
	// MaxReplicasLimit is the global maximum scale (maximum allowed value for maxReplicas).
	// +kubebuilder:validation:Minimum=1
	MaxReplicasLimit int `json:"maxReplicasLimit"`
	// MaxScaleDelay is the maximum delay in seconds before the Autoscaler scales down the Capp to zero.
	// +kubebuilder:default:=3600
	// +kubebuilder:validation:Minimum=0
	MaxScaleDelay int `json:"maxScaleDelay"`
}

// CappConfigStatus defines the observed state of CappConfig
type CappConfigStatus struct{}

// +kubebuilder:object:root=true

// CappConfig is the Schema for the cappconfigs API
type CappConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CappConfigSpec   `json:"spec,omitempty"`
	Status CappConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// CappConfigList contains a list of CappConfig
type CappConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CappConfig `json:"items"`
}

// GetMaxActivationScale returns the maximum allowed Capp activationScale,
// falling back to ActivationScale when MaxActivationScale is unset.
func (a AutoscaleConfig) GetMaxActivationScale() int {
	if a.MaxActivationScale == nil {
		return a.ActivationScale
	}
	return *a.MaxActivationScale
}
