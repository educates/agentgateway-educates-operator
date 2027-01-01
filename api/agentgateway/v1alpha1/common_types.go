package v1alpha1

// Conditions are authoritative; the Phase enums below are advisory summaries
// for humans reading `kubectl get`. This matches the v4 installer operator, and
// is deliberately not the status.educates.* nesting the Python components use,
// that is a kopf artefact.

// Condition types set by the AgentGatewayPlatform controller.
const (
	// ConditionClusterConfigAvailable reports whether EducatesClusterConfig has
	// published the status this operator reads. A missing cluster config is
	// "not ready yet", never an error.
	ConditionClusterConfigAvailable = "ClusterConfigAvailable"

	// ConditionGatewayAPIReady reports whether the Gateway API CRDs are present.
	ConditionGatewayAPIReady = "GatewayAPIReady"

	// ConditionControlPlaneReady reports whether both agentgateway charts are
	// converged and the controller Deployment is available.
	ConditionControlPlaneReady = "ControlPlaneReady"

	// ConditionGatewayProgrammed reports whether the Gateway reports Programmed
	// and its data-plane Deployment is available. Readiness deliberately does
	// not gate on the Gateway's addresses (ADR-0005).
	ConditionGatewayProgrammed = "GatewayProgrammed"

	// ConditionRateLimitReady reports whether the rate-limit service and its
	// counter store are converged and available.
	ConditionRateLimitReady = "RateLimitReady"

	// ConditionPolicyReady reports whether the single API-key policy is applied.
	ConditionPolicyReady = "PolicyReady"
)

// Condition types set by the AgentGatewayCatalog controller.
const (
	// ConditionPlatformReady reports whether the platform declaration this
	// catalog depends on is itself Ready.
	ConditionPlatformReady = "PlatformReady"

	// ConditionModelsRendered reports whether every catalog entry has been
	// rendered into agentgateway's own resources.
	ConditionModelsRendered = "ModelsRendered"

	// ConditionModelsAccepted reports whether the gateway serves every catalog
	// model. False names the models it does not serve and why.
	//
	// Separate from Ready, which stays True while any model is served: a
	// catalog that is not ready withholds every new attendee's key, and one
	// broken model is no reason to.
	ConditionModelsAccepted = "ModelsAccepted"

	// ConditionModelsPriced reports whether agentgateway has a price for every
	// model it serves. False names the models without one, on which a key with
	// a cost budget is refused. Unknown means the operator can't tell, and why.
	//
	// Separate from Ready, which it does not affect: a model without a price
	// works for every key that has no cost budget.
	ConditionModelsPriced = "ModelsPriced"
)

// Condition types set by the AgentGatewaySession controller.
const (
	// ConditionCatalogAvailable reports whether the referenced catalog resolved
	// and is Ready.
	ConditionCatalogAvailable = "CatalogAvailable"

	// ConditionSecretWritten reports whether the participant key Secret exists
	// in the workshop namespace.
	ConditionSecretWritten = "SecretWritten"

	// ConditionKeyRegistered reports whether the key registration exists in the
	// gateway namespace.
	ConditionKeyRegistered = "KeyRegistered"

	// ConditionPlacementValid reports whether the grant was created in a
	// namespace where the resulting Secret is reachable by the attendee's pod.
	// A grant in a session namespace is rejected here rather than reconciled.
	ConditionPlacementValid = "PlacementValid"

	// ConditionBudgetWithinLimits reports whether the grant is enforced at the
	// budget it asked for. False means the catalog's maximum brought it down.
	//
	// A condition rather than a rejection: the grant still becomes Ready and
	// the workshop still runs, at a budget the cluster operator is willing to
	// pay for. Rejecting instead would fail every attendee's session at start.
	// It is reported so an author can see their requested value did not
	// survive, rather than spending a workshop wondering why attendees hit a
	// limit earlier than planned.
	ConditionBudgetWithinLimits = "BudgetWithinLimits"
)

// ConditionReady is the summary condition on every kind in this group, set last.
const ConditionReady = "Ready"

// Condition reasons. Kept as constants so status output stays stable enough to
// assert on and to grep for in a support conversation.
const (
	ReasonReconciling         = "Reconciling"
	ReasonReady               = "Ready"
	ReasonFailed              = "Failed"
	ReasonWaiting             = "Waiting"
	ReasonNotFound            = "NotFound"
	ReasonReleaseConflict     = "ReleaseConflict"
	ReasonWrongNamespace      = "WrongNamespace"
	ReasonInstalling          = "Installing"
	ReasonUninstalling        = "Uninstalling"
	ReasonCustomResourceKinds = "CustomResourceKindsMissing"
	ReasonBudgetClamped       = "BudgetClamped"
	ReasonModelsRefused       = "ModelsRefused"
	ReasonModelsUnpriced      = "ModelsUnpriced"
	ReasonPricesNotListed     = "PricesNotListed"
)
