package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
)

// How long to wait before reading the gateway's reports again.
//
// Read on a timer rather than watched. agentgateway's CRDs arrive after this
// operator starts, so a watch on its kinds could not be set up with the
// controller, and most of what changes a report, a Secret created or deleted,
// is not a change to the model anyway.
const (
	// requeueUnreported is for a model the gateway has yet to report on, which
	// it does within a second of the model being written. Past unreportedGrace
	// something is wrong, and requeueShort is often enough.
	requeueUnreported = 2 * time.Second
	unreportedGrace   = 30 * time.Second

	// requeueAccepted is for a catalog with nothing wrong, to notice what
	// breaks later, such as a deleted credential.
	requeueAccepted = time.Minute
)

// requeueWaiting is how soon to look again at what the gateway normally does at
// once, given the condition that reports it is still to come.
func requeueWaiting(condition *metav1.Condition) time.Duration {
	if time.Since(condition.LastTransitionTime.Time) > unreportedGrace {
		return requeueShort
	}
	return requeueUnreported
}

// modelReport is what the gateway says about a model.
type modelReport struct {
	// serving means requests for the model can succeed.
	serving bool

	// waiting means the gateway has not reported on the model as it is now. A
	// model can be both serving and waiting: one just edited, whose previous
	// version the data plane goes on serving until the edit is processed.
	waiting bool

	// refusal is the gateway's own message for a model it does not serve.
	refusal string
}

// readModelReport reads the gateway's verdict off a rendered model.
//
// Both conditions matter. Accepted is False when the model could not attach,
// which is what a listener that does not name the kind does (ADR-0008).
// ResolvedRefs is False when it attached but points at something missing, such
// as its credential Secret, and every request to it then fails.
//
// A model with no report for this Gateway is not being served: the Gateway does
// not exist, or no agentgateway controller runs it.
func readModelReport(model *unstructured.Unstructured, gatewayName string) modelReport {
	parents, _, _ := unstructured.NestedSlice(model.Object, "status", "parents")
	for _, raw := range parents {
		parent, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(parent, "parentRef", "name"); name != gatewayName {
			continue
		}

		report := modelReport{serving: true}
		conditions, _, _ := unstructured.NestedSlice(parent, "conditions")
		for _, condType := range []string{"Accepted", "ResolvedRefs"} {
			condition := findRawCondition(conditions, condType)
			if condition == nil {
				return modelReport{waiting: true}
			}
			if observed, _, _ := unstructured.NestedInt64(condition, "observedGeneration"); observed != model.GetGeneration() {
				report.waiting = true
			}
			if condition["status"] != string(metav1.ConditionTrue) && report.serving {
				report.serving = false
				report.refusal, _ = condition["message"].(string)
				if report.refusal == "" {
					report.refusal = fmt.Sprintf("%s is %v", condType, condition["status"])
				}
			}
		}
		if report.waiting {
			// The refusal may be what the edit just fixed.
			report.refusal = ""
		}
		return report
	}
	return modelReport{waiting: true}
}

// findRawCondition returns a condition from an unstructured list, or nil.
func findRawCondition(conditions []any, condType string) map[string]any {
	for _, raw := range conditions {
		if condition, ok := raw.(map[string]any); ok && condition["type"] == condType {
			return condition
		}
	}
	return nil
}

// combineReports is the verdict on a catalog entry, which is served only
// through both of its models: the alias an attendee addresses and the upstream
// behind it.
func combineReports(upstream, alias modelReport) modelReport {
	combined := modelReport{
		serving: upstream.serving && alias.serving,
		waiting: upstream.waiting || alias.waiting,
		refusal: upstream.refusal,
	}
	if combined.refusal == "" {
		combined.refusal = alias.refusal
	}
	return combined
}

// reconcileAcceptance reports what the gateway made of the rendered models, and
// decides whether the catalog is ready.
//
// Ready while at least one entry is served. A catalog that is not ready
// withholds every new attendee's key, so one mistyped credential must not stop
// the workshops that use the other models. What it must catch is the gateway
// serving none of them while everything else looks healthy (ADR-0008).
//
// Returns how long to wait before looking again.
func (r *AgentGatewayCatalogReconciler) reconcileAcceptance(ctx context.Context, catalog *agentgatewayv1alpha1.AgentGatewayCatalog, namespace string) (time.Duration, error) {
	models := newModelList()
	if err := r.List(ctx, models,
		client.InNamespace(namespace),
		client.MatchingLabels{ManagedByLabel: ManagedByValue},
	); err != nil {
		return 0, fmt.Errorf("read the rendered models: %w", err)
	}
	reports := make(map[string]modelReport, len(models.Items))
	for i := range models.Items {
		reports[models.Items[i].GetName()] = readModelReport(&models.Items[i], GatewayName)
	}

	var available, refused, waiting []string
	for _, model := range catalog.Spec.Models {
		report := combineReports(reports[internalModelName(model.Name)], reports[model.Name])
		if report.serving {
			available = append(available, model.Name)
		}
		switch {
		case report.refusal != "":
			refused = append(refused, model.Name+": "+report.refusal)
		case report.waiting:
			waiting = append(waiting, model.Name)
		}
	}
	catalog.Status.AvailableModels = available

	total := len(catalog.Spec.Models)
	requeue := requeueAccepted
	switch {
	case len(refused) > 0:
		requeue = requeueShort
		setCondition(&catalog.Status.Conditions, catalog.Generation,
			agentgatewayv1alpha1.ConditionModelsAccepted, metav1.ConditionFalse,
			agentgatewayv1alpha1.ReasonModelsRefused, strings.Join(refused, "; "))
	case len(waiting) > 0:
		setCondition(&catalog.Status.Conditions, catalog.Generation,
			agentgatewayv1alpha1.ConditionModelsAccepted, metav1.ConditionFalse,
			agentgatewayv1alpha1.ReasonWaiting,
			fmt.Sprintf("Gateway %s/%s has not reported on: %s", namespace, GatewayName, strings.Join(waiting, ", ")))
	default:
		setCondition(&catalog.Status.Conditions, catalog.Generation,
			agentgatewayv1alpha1.ConditionModelsAccepted, metav1.ConditionTrue,
			agentgatewayv1alpha1.ReasonReady,
			fmt.Sprintf("the gateway serves all %d catalog models", total))
	}
	if len(waiting) > 0 {
		requeue = requeueWaiting(findCondition(catalog.Status.Conditions, agentgatewayv1alpha1.ConditionModelsAccepted))
	}

	switch {
	case len(available) == total:
		catalog.Status.Phase = agentgatewayv1alpha1.CatalogReady
		setCondition(&catalog.Status.Conditions, catalog.Generation,
			agentgatewayv1alpha1.ConditionReady, metav1.ConditionTrue,
			agentgatewayv1alpha1.ReasonReady, "the catalog is rendered and serving")
	case len(available) > 0:
		catalog.Status.Phase = agentgatewayv1alpha1.CatalogReady
		setCondition(&catalog.Status.Conditions, catalog.Generation,
			agentgatewayv1alpha1.ConditionReady, metav1.ConditionTrue,
			agentgatewayv1alpha1.ReasonReady,
			fmt.Sprintf("serving %d of %d models, see ModelsAccepted", len(available), total))
	default:
		catalog.Status.Phase = agentgatewayv1alpha1.CatalogPending
		reason := agentgatewayv1alpha1.ReasonWaiting
		if len(refused) > 0 {
			reason = agentgatewayv1alpha1.ReasonModelsRefused
		}
		setCondition(&catalog.Status.Conditions, catalog.Generation,
			agentgatewayv1alpha1.ConditionReady, metav1.ConditionFalse,
			reason, "the gateway serves none of the models, see ModelsAccepted")
	}
	return requeue, nil
}
