package controller

import (
	"testing"
	"time"

	"github.com/google/cel-go/cel"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
)

// Evaluated rather than compared as text, for the same reason as the cost
// expression: the rule is a Require, so one that does not evaluate refuses the
// request, and a mistake here locks out every attendee.
func TestExpiryRule(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("apiKey", cel.DynType), cel.Variable("request", cel.DynType))
	if err != nil {
		t.Fatalf("build CEL environment: %v", err)
	}
	ast, issues := env.Compile(unexpiredExpression)
	if issues.Err() != nil {
		t.Fatalf("compile %s: %v", unexpiredExpression, issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatalf("plan %s: %v", unexpiredExpression, err)
	}

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// The metadata exactly as a registration carries it, so a change to how the
	// expiry is written is caught here too.
	registered := func(expiresAt time.Time) map[string]string {
		return buildRegistration(registrationInputs{
			keyHash: "sha256:x", sessionName: "ws-001",
			window: agentgatewayv1alpha1.DefaultBudgetWindow, expiresAt: expiresAt,
		}).Metadata
	}
	tests := []struct {
		name    string
		apiKey  map[string]string
		allowed bool
	}{
		{name: "a key within its TTL", apiKey: registered(now.Add(time.Hour)), allowed: true},
		{name: "a key one second from its expiry", apiKey: registered(now.Add(time.Second)), allowed: true},
		{name: "a key at its expiry", apiKey: registered(now)},
		{name: "a key past its expiry", apiKey: registered(now.Add(-time.Second))},
		{
			name:   "an expiry written in another time zone",
			apiKey: registered(now.Add(time.Minute).In(time.FixedZone("CET", 3600))), allowed: true,
		},
		{
			// A cluster operator may register a key of their own, which the
			// sweep leaves alone as well.
			name:   "a registration with no expiry",
			apiKey: map[string]string{metadataKeySession: "shared"}, allowed: true,
		},
		{
			// Refused, and only this key is.
			name:   "an expiry that is not a time",
			apiKey: map[string]string{metadataKeySession: "ws-001", metadataKeyExpiresAt: "tomorrow"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := program.Eval(map[string]any{
				"apiKey": tt.apiKey, "request": map[string]any{"startTime": now},
			})
			// As agentgateway reads a Require: anything but true is a refusal.
			allowed := err == nil && out.Value() == true
			if allowed != tt.allowed {
				t.Errorf("allowed = %v, want %v (%v, %v)", allowed, tt.allowed, out, err)
			}
		})
	}
}
