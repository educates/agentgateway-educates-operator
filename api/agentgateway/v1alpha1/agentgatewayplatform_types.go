package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AgentGatewayProvider selects whether this operator installs the gateway or
// configures one somebody else runs.
//
// This is an enum rather than a boolean in the v4 house style: the value encodes
// both whether we install and by what mechanism, with one optional sibling
// struct per variant. A boolean would not leave room for a third variant.
// +kubebuilder:validation:Enum=BundledAgentgateway;ExternalAgentgateway
type AgentGatewayProvider string

const (
	// ProviderBundled means this operator installs and reconciles the gateway.
	// The default.
	ProviderBundled AgentGatewayProvider = "BundledAgentgateway"

	// ProviderExternal means agentgateway is installed by someone else. This
	// operator creates a Gateway of its own on that installation, and never
	// upgrades, uninstalls, or takes over the installation itself.
	ProviderExternal AgentGatewayProvider = "ExternalAgentgateway"
)

// GatewayAPIProvider selects whether this operator installs the Gateway API
// CRDs. Skipping matters on a cluster where an ingress controller already owns
// them, which this operator must not fight.
// +kubebuilder:validation:Enum=Managed;Existing
type GatewayAPIProvider string

const (
	// GatewayAPIManaged means this operator applies the Gateway API CRDs.
	GatewayAPIManaged GatewayAPIProvider = "Managed"

	// GatewayAPIExisting means the CRDs are already present and this operator
	// leaves them alone.
	GatewayAPIExisting GatewayAPIProvider = "Existing"
)

// RateLimitFailureMode decides what happens to LLM traffic when the rate-limit
// service is unreachable.
//
// Deliberately a cluster-operator choice (ADR-0003): FailClosed makes an outage
// visibly stop traffic, FailOpen makes it silently remove all budget
// enforcement. For a workshop the former is usually the lesser evil, but it is
// not this operator's call to make.
// +kubebuilder:validation:Enum=FailClosed;FailOpen
type RateLimitFailureMode string

const (
	FailClosed RateLimitFailureMode = "FailClosed"
	FailOpen   RateLimitFailureMode = "FailOpen"
)

// BundledAgentgatewaySpec configures the gateway this operator installs.
type BundledAgentgatewaySpec struct {
	// Namespace is where agentgateway, its Gateway, and every key registration
	// live. Significant beyond placement: agentgateway resolves API-key
	// credentials only within its own namespace (ADR-0002), so this is the
	// namespace registrations must be written to.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:default=agentgateway-system
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// ExternalAgentgatewaySpec configures a Gateway of this operator's own on an
// agentgateway installation that belongs to somebody else.
//
// Its own Gateway, never one of theirs: the API-key policy refuses every
// request without a participant key, so on a shared Gateway it would lock out
// whatever else that Gateway serves (ADR-0010).
type ExternalAgentgatewaySpec struct {
	// Namespace is where this operator creates its Gateway, and where every key
	// registration lives. The existing installation has to accept Gateways
	// there, which it does unless it was told to watch only certain namespaces.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:default=agentgateway-educates
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// GatewayClassName is the GatewayClass the existing installation serves.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:default=agentgateway
	// +optional
	GatewayClassName string `json:"gatewayClassName,omitempty"`
}

// AdminInterfaceSpec exposes agentgateway's admin interface, which serves the
// read-only debugging UI at /ui on port 15000 of the data plane.
//
// Off by default, and deliberately a cluster-operator decision rather than
// something the operator turns on for everyone. agentgateway binds this
// listener to loopback (127.0.0.1 and [::1]) precisely because it carries no
// authentication and never will, upstream is explicit about that. Binding it to
// all interfaces makes it reachable by anything that can route to the pod,
// including every workshop session, and the surface is not read-only in the way
// the UI suggests: /quitquitquit shuts the data plane down for every attendee
// at once.
//
// What makes it defensible for a workshop is that the gateway is shared and its
// contents are not secret. In Kubernetes mode the data plane takes its
// configuration over xDS, so the local-config endpoints are empty and the UI
// shows routes and live traffic rather than credentials. Participant keys are
// held as hashes in the gateway namespace (ADR-0002) and never appear here.
//
// Attendees who reach the UI see one shared view of the whole cluster's
// gateway, not their own session. That is a teaching aid, not isolation.
type AdminInterfaceSpec struct {
	// Exposed binds the admin listener to all interfaces instead of loopback and
	// publishes port 15000 on the data-plane Service, making the UI reachable
	// over in-cluster DNS.
	//
	// Both halves are needed. agentgateway derives the generated Service's ports
	// from the Gateway's listeners, and the admin interface is not a listener, so
	// a gateway serving LLM traffic on 4000 has exactly one Service port until
	// this operator adds the second one.
	// +kubebuilder:default=false
	// +optional
	Exposed bool `json:"exposed,omitempty"`
}

// RateLimitSpec configures the token-budget enforcement path.
type RateLimitSpec struct {
	// FailureMode decides whether a rate-limit service outage stops LLM traffic
	// or removes enforcement. Always written explicitly into the rendered
	// policy: the agentgateway CRD declares no schema default, so an omitted
	// value leaves the field absent and only the data plane applies FailClosed.
	// +kubebuilder:default=FailClosed
	// +optional
	FailureMode RateLimitFailureMode `json:"failureMode,omitempty"`
}

// AgentGatewayPlatformSpec declares the running gateway.
type AgentGatewayPlatformSpec struct {
	// Provider selects whether this operator installs agentgateway or runs on an
	// installation that already exists. Either way the Gateway sessions use is
	// this operator's own.
	// +kubebuilder:default=BundledAgentgateway
	// +optional
	Provider AgentGatewayProvider `json:"provider,omitempty"`

	// GatewayAPI selects whether this operator installs the Gateway API CRDs.
	// +kubebuilder:default=Managed
	// +optional
	GatewayAPI GatewayAPIProvider `json:"gatewayAPI,omitempty"`

	// BundledAgentgateway configures the gateway this operator installs. Ignored
	// unless provider is BundledAgentgateway.
	// +optional
	BundledAgentgateway *BundledAgentgatewaySpec `json:"bundledAgentgateway,omitempty"`

	// ExternalAgentgateway configures the Gateway created on an installation
	// that already exists. Ignored unless provider is ExternalAgentgateway.
	// +optional
	ExternalAgentgateway *ExternalAgentgatewaySpec `json:"externalAgentgateway,omitempty"`

	// ExternalURL is an address that reaches the gateway from outside the
	// cluster's own DNS, such as an Ingress hostname. Something a session runs
	// that has DNS of its own, a virtual cluster for one, cannot resolve the
	// in-cluster address.
	//
	// Only recorded, and handed to sessions as external-base-url. Publishing it,
	// and giving it timeouts long enough for a model to answer, is up to
	// whoever sets it. Scheme, host and port only: the gateway serves its API at
	// the root of an address and nowhere else.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^https?://[^/?#\s]+$`
	// +optional
	ExternalURL string `json:"externalURL,omitempty"`

	// AdminInterface exposes agentgateway's unauthenticated debugging UI on the
	// data plane. Off unless set.
	// +optional
	AdminInterface *AdminInterfaceSpec `json:"adminInterface,omitempty"`
}

// PlatformPhase is an advisory summary of the install. Conditions are
// authoritative.
// +kubebuilder:validation:Enum=Pending;Installing;Ready;Failed;Uninstalling
type PlatformPhase string

const (
	PlatformPending      PlatformPhase = "Pending"
	PlatformInstalling   PlatformPhase = "Installing"
	PlatformReady        PlatformPhase = "Ready"
	PlatformFailed       PlatformPhase = "Failed"
	PlatformUninstalling PlatformPhase = "Uninstalling"
)

// ChartVersions reports what is actually installed, so a cluster operator can
// see it without cracking open the operator image.
type ChartVersions struct {
	// Agentgateway is the version of the agentgateway chart.
	// +optional
	Agentgateway string `json:"agentgateway,omitempty"`

	// AgentgatewayCRDs is the version of the agentgateway-crds chart.
	// +optional
	AgentgatewayCRDs string `json:"agentgatewayCRDs,omitempty"`
}

// AgentGatewayPlatformStatus is the published contract every other resource
// here reads.
type AgentGatewayPlatformStatus struct {
	// Phase is an advisory summary. Conditions are authoritative.
	// +optional
	Phase PlatformPhase `json:"phase,omitempty"`

	// Conditions are authoritative.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// ObservedGeneration is the .metadata.generation this status was computed
	// from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// GatewayURL is where sessions reach the gateway, over in-cluster DNS. Every
	// other resource reads the address from here rather than reconstructing it.
	// +optional
	GatewayURL string `json:"gatewayURL,omitempty"`

	// ExternalURL is the address declared for reaching the gateway from outside
	// the cluster's DNS, or empty when none is.
	// +optional
	ExternalURL string `json:"externalURL,omitempty"`

	// GatewayNamespace is where the Gateway and its key registrations live.
	// +optional
	GatewayNamespace string `json:"gatewayNamespace,omitempty"`

	// BundledChartVersions reports the installed chart versions.
	// +optional
	BundledChartVersions *ChartVersions `json:"bundledChartVersions,omitempty"`
}

// AgentGatewayPlatform installs and owns the running gateway.
//
// Cluster-scoped singleton named `cluster`, modelled on EducatesClusterConfig
// and enforced by a CEL rule the way the v4 installer does.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=agentgatewayplatforms,scope=Cluster,shortName=agwplatform
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Gateway URL",type=string,JSONPath=`.status.gatewayURL`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'cluster'",message="AgentGatewayPlatform is a singleton and must be named 'cluster'"
type AgentGatewayPlatform struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Spec AgentGatewayPlatformSpec `json:"spec,omitempty"`
	// +optional
	Status AgentGatewayPlatformStatus `json:"status,omitempty"`
}

// AgentGatewayPlatformList contains a list of AgentGatewayPlatform.
// +kubebuilder:object:root=true
type AgentGatewayPlatformList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AgentGatewayPlatform `json:"items"`
}

// GatewayNamespace returns the namespace the gateway runs in for either
// provider, so callers do not branch on the provider enum to find it.
func (p *AgentGatewayPlatform) GatewayNamespace() string {
	if p.Spec.Provider == ProviderExternal {
		if p.Spec.ExternalAgentgateway != nil && p.Spec.ExternalAgentgateway.Namespace != "" {
			return p.Spec.ExternalAgentgateway.Namespace
		}
		return DefaultExternalGatewayNamespace
	}
	if p.Spec.BundledAgentgateway != nil && p.Spec.BundledAgentgateway.Namespace != "" {
		return p.Spec.BundledAgentgateway.Namespace
	}
	return DefaultGatewayNamespace
}

// DefaultGatewayNamespace is where the bundled gateway is installed when the
// spec does not say otherwise.
const DefaultGatewayNamespace = "agentgateway-system"

// DefaultExternalGatewayNamespace is where this operator's Gateway goes on an
// installation it does not own, when the spec does not say otherwise. Not
// DefaultGatewayNamespace, which is where upstream's quickstart installs
// agentgateway itself.
const DefaultExternalGatewayNamespace = "agentgateway-educates"

// DefaultGatewayClassName is the GatewayClass agentgateway's controller creates.
const DefaultGatewayClassName = "agentgateway"

// GatewayClassName returns the GatewayClass this platform's Gateway uses.
func (p *AgentGatewayPlatform) GatewayClassName() string {
	if p.Spec.Provider == ProviderExternal &&
		p.Spec.ExternalAgentgateway != nil && p.Spec.ExternalAgentgateway.GatewayClassName != "" {
		return p.Spec.ExternalAgentgateway.GatewayClassName
	}
	return DefaultGatewayClassName
}

// SingletonName is the only permitted name for the cluster-scoped singletons in
// this group.
const SingletonName = "cluster"

func init() {
	register(&AgentGatewayPlatform{}, &AgentGatewayPlatformList{})
}
