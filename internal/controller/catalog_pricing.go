package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
	"github.com/educates/agentgateway-educates-operator/internal/participantkey"
)

// A cost budget limits spending only on a model agentgateway can price, so a
// model without a price refuses the keys that carry one (ADR-0009). The gateway
// can't refuse them by itself: it knows what a request costs only once the
// provider has answered. So the operator reads which models have a price from
// the gateway and renders the refusal on the others.

// noCostBudgetExpression is true for a key that carries no cost budget.
const noCostBudgetExpression = `!has(apiKey.` + metadataKeyCostBudget + `)`

// refuseCostBudgets is the authorization of a concrete model that refuses keys
// with a cost budget.
//
// Require rather than Deny: agentgateway lets a request through when a Deny
// rule fails to evaluate.
func refuseCostBudgets() map[string]any {
	return map[string]any{
		"action": "Require",
		"policy": map[string]any{
			"matchExpressions": []any{noCostBudgetExpression},
		},
	}
}

// refusesCostBudgets reports whether a rendered model carries that refusal.
func refusesCostBudgets(model *unstructured.Unstructured) bool {
	authorization, found, err := unstructured.NestedMap(model.Object, "spec", "policies", "authorization")
	return err == nil && found && equality.Semantic.DeepEqual(authorization, refuseCostBudgets())
}

const (
	// pricesListedSince is the first agentgateway version whose /v1/models says
	// which models have a price. An older one lists every model without, which
	// would read as a gateway on which nothing has a price.
	pricesListedSince = "1.9.0"

	// dataPlaneVersionLabel is where agentgateway records its version on the
	// data-plane Deployment.
	dataPlaneVersionLabel = "app.kubernetes.io/version"

	// priceSettleTime is how long after a write to wait before believing what
	// the gateway lists. It takes the gateway well under a second to pick a
	// change up, and until then it lists what it had before.
	priceSettleTime = 2 * time.Second

	// priceLossConfirmation is how long a model that is being served has to be
	// listed without a price before it refuses anybody. A gateway pod that is
	// starting or stopping can answer without the prices for a moment, and
	// believing it would stop running workshops. Shorter than requeueShort, so
	// the reading after the first one settles it.
	priceLossConfirmation = 10 * time.Second

	// OperatorKeyName names the registration of the operator's own key, and the
	// operator in the gateway's access log.
	OperatorKeyName = "agentgateway-educates-operator"
)

// ListedModel is one entry of the gateway's /v1/models.
type ListedModel struct {
	ID string `json:"id"`

	// Pricing is absent for a model agentgateway has no price for. What the
	// prices are does not matter here, only that there are some.
	Pricing map[string]any `json:"pricing"`
}

// ModelLister lists the models a gateway serves to a key. A function type so
// that tests can stand in for a gateway, which envtest does not run.
type ModelLister func(ctx context.Context, baseURL, key string) ([]ListedModel, error)

// gatewayHTTPClient is for the gateway alone.
//
// It uses no proxy, since the address is inside the cluster and the request
// carries a key. It keeps no connection open either: one kept across an upgrade
// goes on being answered by the pod that is on its way out.
var gatewayHTTPClient = &http.Client{
	Timeout:   5 * time.Second,
	Transport: &http.Transport{DisableKeepAlives: true},
}

// listModels asks the gateway for its models.
func listModels(ctx context.Context, baseURL, key string) ([]ListedModel, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)

	resp, err := gatewayHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s/models: %s", baseURL, resp.Status)
	}

	var list struct {
		Data []ListedModel `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&list); err != nil {
		return nil, fmt.Errorf("GET %s/models: %w", baseURL, err)
	}
	return list.Data, nil
}

// dataPlane is what the gateway's own Deployment says about it.
type dataPlane struct {
	// found is false while there is no Deployment to tell from.
	found bool

	// version is as agentgateway labelled it, empty when it didn't.
	version string

	// listsPrices means this version says which models have a price.
	listsPrices bool

	// settled means every pod runs the version and configuration the Deployment
	// asks for. During an upgrade a pod of the previous version still answers.
	settled bool
}

// readDataPlane reads the gateway's version off the Deployment agentgateway
// runs it in, which is named after the Gateway.
//
// The version and not the answer of /v1/models, because the answer of a gateway
// too old to list prices is the same as that of one with no price for any
// model. A version that is missing or can't be read counts as an old one.
func (r *AgentGatewayCatalogReconciler) readDataPlane(ctx context.Context, namespace string) (dataPlane, error) {
	deploy := &appsv1.Deployment{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: GatewayName}, deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return dataPlane{}, nil
		}
		return dataPlane{}, err
	}

	label := deploy.Labels[dataPlaneVersionLabel]
	return dataPlane{
		found:       true,
		version:     label,
		listsPrices: listsPrices(label),
		settled:     rolledOut(deploy),
	}, nil
}

// listsPrices reports whether an agentgateway of this version says which models
// have a price.
func listsPrices(label string) bool {
	v, err := version.ParseSemantic(label)
	return err == nil && v.AtLeast(version.MustParseSemantic(pricesListedSince))
}

// rolledOut reports whether a Deployment has only up-to-date, available pods.
func rolledOut(deploy *appsv1.Deployment) bool {
	want := int32(1)
	if deploy.Spec.Replicas != nil {
		want = *deploy.Spec.Replicas
	}
	status := deploy.Status
	return want > 0 && status.ObservedGeneration >= deploy.Generation &&
		status.Replicas == want && status.UpdatedReplicas == want && status.AvailableReplicas == want
}

// priceWatch is what the reconciler keeps between passes in order to read the
// prices.
//
// In memory only. A restart makes a new key, waits for it to be registered and
// starts over, and what matters, which models refuse, is on the models.
type priceWatch struct {
	// key is the operator's own key. Never written anywhere: only its hash is
	// registered, so a leaked registration is worth nothing (ADR-0004).
	key string

	// readAfter is when the gateway will have picked up the last write.
	readAfter time.Time

	// pricelessSince is when a model that does not refuse yet was first listed
	// without a price, by catalog name.
	pricelessSince map[string]time.Time
}

// wrote notes that the gateway needs a moment before what it lists is current.
func (w *priceWatch) wrote() {
	w.readAfter = time.Now().Add(priceSettleTime)
}

// ensureOperatorKey registers the key the operator reads the models with.
//
// It carries no cost budget, and a token budget of one token: listing models
// costs none, and the key is good for nothing else. It has no expiry because
// nobody but this process ever holds it.
func (r *AgentGatewayCatalogReconciler) ensureOperatorKey(ctx context.Context, namespace string) error {
	if r.prices.key == "" {
		key, err := participantkey.Generate()
		if err != nil {
			return err
		}
		r.prices.key = key
	}

	entry := buildRegistration(registrationInputs{
		keyHash:     participantkey.Hash(r.prices.key),
		sessionName: OperatorKeyName,
		tokenBudget: ptrTo(int64(1)),
		window:      agentgatewayv1alpha1.DefaultBudgetWindow,
	})

	live := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: OperatorKeyName}, live)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	exists := err == nil
	if exists && live.Labels[agentgatewayv1alpha1.RegistrationLabel] == "true" {
		if have, err := parseRegistration(live.Data[OperatorKeyName]); err == nil && have.equals(entry) {
			return nil
		}
	}

	payload, err := marshalRegistration(entry)
	if err != nil {
		return err
	}
	live.Name = OperatorKeyName
	live.Namespace = namespace
	live.Labels = map[string]string{
		agentgatewayv1alpha1.RegistrationLabel: "true",
		ManagedByLabel:                         ManagedByValue,
	}
	live.Data = map[string]string{OperatorKeyName: payload}

	r.prices.wrote()
	if exists {
		return r.Update(ctx, live)
	}
	if err := r.Create(ctx, live); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// reconcilePrices makes the models without a price refuse keys that carry a
// cost budget, and names them in the ModelsPriced condition.
//
// Whatever keeps it from reading the prices leaves every model as it is and is
// reported, not returned: the models work for every key without a cost budget,
// so the catalog's readiness does not depend on it.
//
// Returns how long to wait before looking again.
func (r *AgentGatewayCatalogReconciler) reconcilePrices(ctx context.Context, catalog *agentgatewayv1alpha1.AgentGatewayCatalog, namespace string, plane dataPlane) (time.Duration, error) {
	report := func(status metav1.ConditionStatus, reason, message string) {
		setCondition(&catalog.Status.Conditions, catalog.Generation,
			agentgatewayv1alpha1.ConditionModelsPriced, status, reason, message)
	}
	unknown := func(reason, message string) time.Duration {
		report(metav1.ConditionUnknown, reason, message)
		return requeueWaiting(findCondition(catalog.Status.Conditions, agentgatewayv1alpha1.ConditionModelsPriced))
	}

	if plane.found && !plane.listsPrices {
		running := "an agentgateway of unknown version"
		if plane.version != "" {
			running = "agentgateway " + plane.version
		}
		report(metav1.ConditionUnknown, agentgatewayv1alpha1.ReasonPricesNotListed,
			fmt.Sprintf("%s does not say which models have a price, %s or later does: a request to a model without one is charged %s against a cost budget",
				running, pricesListedSince, formatMicroDollars(unpricedRequestMicroDollars)))
		return requeueAccepted, nil
	}
	if !plane.settled {
		return unknown(agentgatewayv1alpha1.ReasonWaiting, "waiting for the gateway's pods to roll out before reading the prices"), nil
	}

	if err := r.ensureOperatorKey(ctx, namespace); err != nil {
		return 0, fmt.Errorf("register the operator's key: %w", err)
	}
	if time.Now().Before(r.prices.readAfter) {
		return unknown(agentgatewayv1alpha1.ReasonWaiting, "waiting for the gateway to pick up the models before reading the prices"), nil
	}

	list := r.ListModels
	if list == nil {
		list = listModels
	}
	listed, err := list(ctx, catalog.Status.GatewayURL+agentgatewayv1alpha1.APIBasePath, r.prices.key)
	if err != nil {
		return unknown(agentgatewayv1alpha1.ReasonFailed, "could not read the prices from the gateway: "+err.Error()), nil
	}
	priced := make(map[string]bool, len(listed))
	for _, model := range listed {
		priced[model.ID] = len(model.Pricing) > 0
	}

	var without, unread []string
	pricelessSince := map[string]time.Time{}
	for _, model := range catalog.Spec.Models {
		live := newModel()
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: internalModelName(model.Name)}, live); err != nil {
			return 0, err
		}
		gatewaySays := readModelReport(live, GatewayName)
		if gatewaySays.refusal != "" {
			// Served to nobody, which ModelsAccepted reports.
			continue
		}
		hasPrice, isListed := priced[model.Name]
		if gatewaySays.waiting || !isListed {
			unread = append(unread, model.Name)
			continue
		}

		refuse := !hasPrice
		if refuse {
			without = append(without, model.Name)
			if !refusesCostBudgets(live) {
				since, seen := r.prices.pricelessSince[model.Name]
				if !seen {
					since = time.Now()
				}
				if time.Since(since) < priceLossConfirmation {
					pricelessSince[model.Name] = since
					continue
				}
			}
		}
		if _, err := r.applyModel(ctx, namespace, internalModelName(model.Name), internalModelSpec(model, refuse)); err != nil {
			return 0, fmt.Errorf("apply the price of %q: %w", model.Name, err)
		}
	}
	r.prices.pricelessSince = pricelessSince

	switch {
	case len(without) > 0:
		report(metav1.ConditionFalse, agentgatewayv1alpha1.ReasonModelsUnpriced,
			fmt.Sprintf("agentgateway has no price for %s: keys with a cost budget are refused on a model without a price",
				strings.Join(without, ", ")))
		// Often enough that a price somebody just added shows soon.
		return requeueShort, nil
	case len(unread) > 0:
		return unknown(agentgatewayv1alpha1.ReasonWaiting,
			"the gateway has not listed: "+strings.Join(unread, ", ")), nil
	default:
		report(metav1.ConditionTrue, agentgatewayv1alpha1.ReasonReady, "every model the gateway serves has a price")
		return requeueAccepted, nil
	}
}
