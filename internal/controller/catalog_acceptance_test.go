package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// reportedModel builds a rendered model as the gateway leaves it: the
// conditions it reports for one parent, computed from a generation.
func reportedModel(name, parent string, generation, observed int64, accepted, resolved bool, message string) *unstructured.Unstructured {
	condition := func(condType string, ok bool) map[string]any {
		status := "True"
		msg := ""
		if !ok {
			status, msg = "False", message
		}
		return map[string]any{
			"type": condType, "status": status, "reason": "Test", "message": msg,
			"observedGeneration": observed, "lastTransitionTime": "2026-12-15T00:00:00Z",
		}
	}
	model := newModel()
	model.SetName(name)
	model.SetGeneration(generation)
	model.Object["status"] = map[string]any{"parents": []any{map[string]any{
		"controllerName": "agentgateway.dev/agentgateway",
		"parentRef":      map[string]any{"name": parent},
		"conditions":     []any{condition("Accepted", accepted), condition("ResolvedRefs", resolved)},
	}}}
	return model
}

// The cases and messages are the ones agentgateway 1.9.0 reports on a cluster.
func TestReadModelReport(t *testing.T) {
	silent := newModel()
	silent.SetName("fast")
	silent.SetGeneration(1)

	tests := []struct {
		name        string
		model       *unstructured.Unstructured
		wantServing bool
		wantWaiting bool
		wantRefusal string
	}{
		{
			name:        "accepted with its references resolved",
			model:       reportedModel("fast", GatewayName, 1, 1, true, true, ""),
			wantServing: true,
		},
		{
			name: "a listener that does not name the kind",
			model: reportedModel("fast", GatewayName, 1, 1, false, true,
				`kind AgentgatewayModel is not allowed by Gateway agw/unlisted listener "llm" (allowed kinds: HTTPRoute, GRPCRoute)`),
			wantRefusal: `kind AgentgatewayModel is not allowed by Gateway agw/unlisted listener "llm" (allowed kinds: HTTPRoute, GRPCRoute)`,
		},
		{
			// Accepted, and every request to it still fails.
			name:        "a credential Secret that does not exist",
			model:       reportedModel("fast", GatewayName, 1, 1, true, false, "secret agw/missing not found"),
			wantRefusal: "secret agw/missing not found",
		},
		{
			name:        "no report at all",
			model:       silent,
			wantWaiting: true,
		},
		{
			// What another Gateway says about a model is no answer about ours.
			name:        "a report for another Gateway only",
			model:       reportedModel("fast", "somebody-elses", 1, 1, true, true, ""),
			wantWaiting: true,
		},
		{
			// Just edited. The data plane still serves the previous version.
			name:        "an out-of-date report that accepted it",
			model:       reportedModel("fast", GatewayName, 2, 1, true, true, ""),
			wantServing: true,
			wantWaiting: true,
		},
		{
			name:        "an out-of-date report that refused it",
			model:       reportedModel("fast", GatewayName, 2, 1, true, false, "secret agw/missing not found"),
			wantWaiting: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := readModelReport(tt.model, GatewayName)
			if got.serving != tt.wantServing || got.waiting != tt.wantWaiting || got.refusal != tt.wantRefusal {
				t.Errorf("got %+v, want serving=%v waiting=%v refusal=%q",
					got, tt.wantServing, tt.wantWaiting, tt.wantRefusal)
			}
		})
	}
}

// A catalog entry is a pair, and an attendee reaches it only through both.
func TestCombineReports(t *testing.T) {
	serving := modelReport{serving: true}
	refused := modelReport{refusal: "secret agw/missing not found"}
	waiting := modelReport{waiting: true}

	if got := combineReports(serving, serving); !got.serving || got.waiting || got.refusal != "" {
		t.Errorf("two serving halves: %+v", got)
	}
	if got := combineReports(refused, serving); got.serving || !strings.Contains(got.refusal, "not found") {
		t.Errorf("a refused upstream must refuse the entry: %+v", got)
	}
	if got := combineReports(serving, waiting); got.serving || !got.waiting {
		t.Errorf("an unreported alias must hold the entry back: %+v", got)
	}
	if got := combineReports(refused, waiting); got.refusal == "" {
		t.Errorf("a refusal is the more useful answer than a wait: %+v", got)
	}
}
