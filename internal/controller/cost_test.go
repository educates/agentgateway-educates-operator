package controller

import (
	"strings"
	"testing"

	"github.com/google/cel-go/cel"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
)

// The condition message is what an author reads when their requested budget did
// not survive, so a micro-dollar figure has to render back as the dollars they
// wrote.
func TestFormatMicroDollars(t *testing.T) {
	tests := []struct {
		name   string
		micros int64
		want   string
	}{
		{name: "a whole dollar", micros: 1_000_000, want: "$1.00"},
		{name: "fifty cents", micros: 500_000, want: "$0.50"},
		{name: "a value with cents", micros: 12_340_000, want: "$12.34"},
		{name: "zero", micros: 0, want: "$0.00"},
		{name: "a sub-cent value keeps its precision", micros: 100, want: "$0.0001"},
		{name: "the smallest representable value", micros: 1, want: "$0.000001"},
		{name: "a value with an odd tail", micros: 1_234_567, want: "$1.234567"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatMicroDollars(tt.micros); got != tt.want {
				t.Errorf("formatMicroDollars(%d) = %q, want %q", tt.micros, got, tt.want)
			}
		})
	}
}

// A round trip, because the two halves are written independently and a mismatch
// would show up as a condition naming a figure the author never wrote.
func TestMicroDollarsRoundTrip(t *testing.T) {
	for _, in := range []string{"0.50", "1", "12.34", "0.0001", "2.5"} {
		micros, err := agentgatewayv1alpha1.ParseDollarsToMicroDollars(in)
		if err != nil {
			t.Fatalf("ParseDollarsToMicroDollars(%q) error: %v", in, err)
		}
		formatted := formatMicroDollars(micros)

		back, err := agentgatewayv1alpha1.ParseDollarsToMicroDollars(strings.TrimPrefix(formatted, "$"))
		if err != nil {
			t.Fatalf("re-parsing %q error: %v", formatted, err)
		}
		if back != micros {
			t.Errorf("round trip of %q: %d micro-dollars became %q, then %d", in, micros, formatted, back)
		}
	}
}

// Evaluated rather than compared as text. agentgateway skips a descriptor whose
// cost expression fails to evaluate, logging at debug level only, so a mistake
// here is a cost budget silently not enforced: an expression that reads well
// and mixes a float with an integer is exactly that.
//
// cel-go stands in for agentgateway's own CEL. Both refuse arithmetic across
// numeric types, and both reject a field that does not exist.
func TestCostExpression(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("llm", cel.DynType))
	if err != nil {
		t.Fatalf("build CEL environment: %v", err)
	}
	ast, issues := env.Compile(costExpression())
	if issues.Err() != nil {
		t.Fatalf("compile %s: %v", costExpression(), issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatalf("plan %s: %v", costExpression(), err)
	}

	// agentgateway exposes the realized cost as a float, under an object that
	// is absent when the model could not be priced.
	cost := func(dollars float64) map[string]any {
		return map[string]any{"cost": map[string]any{"total": dollars}}
	}
	tests := []struct {
		name string
		llm  map[string]any
		want int64
	}{
		{name: "a priced request is charged its cost in micro-dollars", llm: cost(0.0075), want: 7_500},
		{name: "a request above a dollar", llm: cost(1.5), want: 1_500_000},
		{name: "an unpriced request is charged the fallback", llm: map[string]any{}, want: unpricedRequestMicroDollars},
		{name: "a request priced at zero is charged the fallback", llm: cost(0), want: unpricedRequestMicroDollars},
		{name: "a request below one micro-dollar is charged the fallback", llm: cost(0.0000004), want: unpricedRequestMicroDollars},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, _, err := program.Eval(map[string]any{"llm": tt.llm})
			if err != nil {
				t.Fatalf("the descriptor would be skipped: %v", err)
			}
			if got.Value() != tt.want {
				t.Errorf("charged %v, want %d", got.Value(), tt.want)
			}
		})
	}
}
