package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/google/cel-go/cel"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
	"github.com/educates/agentgateway-educates-operator/internal/participantkey"
)

// Evaluated rather than compared as text, like the expiry rule: it is a
// Require, so one that does not evaluate refuses every key.
func TestNoCostBudgetRule(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("apiKey", cel.DynType))
	if err != nil {
		t.Fatalf("build CEL environment: %v", err)
	}
	ast, issues := env.Compile(noCostBudgetExpression)
	if issues.Err() != nil {
		t.Fatalf("compile %s: %v", noCostBudgetExpression, issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatalf("plan %s: %v", noCostBudgetExpression, err)
	}

	// The metadata as a registration carries it, so a change to how the budget
	// is written is caught here too.
	registered := func(tokens, microDollars *int64) map[string]string {
		return buildRegistration(registrationInputs{
			keyHash: "sha256:x", sessionName: "ws-001", tokenBudget: tokens, costMicroDollars: microDollars,
			window: agentgatewayv1alpha1.DefaultBudgetWindow, expiresAt: time.Now(),
		}).Metadata
	}
	tests := []struct {
		name    string
		apiKey  map[string]string
		allowed bool
	}{
		{name: "a key with no budget of its own", apiKey: registered(nil, nil), allowed: true},
		{name: "a key with a token budget", apiKey: registered(ptrTo(int64(1000)), nil), allowed: true},
		{name: "a key with a cost budget", apiKey: registered(nil, ptrTo(int64(30_000)))},
		{name: "a key with both", apiKey: registered(ptrTo(int64(1000)), ptrTo(int64(30_000)))},
		{name: "a key registered by hand", apiKey: map[string]string{metadataKeySession: "shared"}, allowed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := program.Eval(map[string]any{"apiKey": tt.apiKey})
			if err != nil {
				t.Fatalf("the rule does not evaluate, which refuses everybody: %v", err)
			}
			if out.Value() != tt.allowed {
				t.Errorf("allowed = %v, want %v", out.Value(), tt.allowed)
			}
		})
	}
}

func TestListsPrices(t *testing.T) {
	for label, want := range map[string]bool{
		"v1.9.0":         true,
		"1.9.0":          true,
		"v1.9.1":         true,
		"v1.10.0":        true,
		"v2.0.0":         true,
		"v1.10.0-beta.1": true,
		"v1.8.1":         false,
		"v1.6.0":         false,
		// Not every pre-release of the first version has the feature.
		"v1.9.0-alpha.1": false,
		"":               false,
		"latest":         false,
	} {
		if got := listsPrices(label); got != want {
			t.Errorf("listsPrices(%q) = %v, want %v", label, got, want)
		}
	}
}

func TestRolledOut(t *testing.T) {
	deployment := func(replicas *int32, status appsv1.DeploymentStatus) *appsv1.Deployment {
		deploy := &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Replicas: replicas}, Status: status}
		deploy.Generation = 2
		return deploy
	}
	tests := []struct {
		name   string
		deploy *appsv1.Deployment
		want   bool
	}{
		{
			name:   "every pod is current and available",
			deploy: deployment(nil, appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}),
			want:   true,
		},
		{
			// The case that matters: the previous version still answers.
			name:   "the new pod is up and the old one still there",
			deploy: deployment(nil, appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 2}),
		},
		{
			name:   "the new pod is not available",
			deploy: deployment(nil, appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1}),
		},
		{
			name:   "a change the Deployment controller has not seen",
			deploy: deployment(nil, appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}),
		},
		{
			name:   "scaled to nothing",
			deploy: deployment(ptrTo(int32(0)), appsv1.DeploymentStatus{ObservedGeneration: 2}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := rolledOut(tt.deploy); got != tt.want {
				t.Errorf("rolledOut() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The body is what agentgateway 1.9.0 answers, shortened.
func TestListModels(t *testing.T) {
	const body = `{"object":"list","data":[
		{"id":"fast","object":"model","created":1,"owned_by":"virtual","pricing":{"prompt":"0.00000015","completion":"0.0000006"}},
		{"id":"local","object":"model","created":1,"owned_by":"virtual"}]}`

	var path, authorization string
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, authorization = r.URL.Path, r.Header.Get("Authorization")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()

	models, err := listModels(context.Background(), server.URL+agentgatewayv1alpha1.APIBasePath, "sk-x")
	if err != nil {
		t.Fatalf("listModels() error: %v", err)
	}
	if path != "/v1/models" || authorization != "Bearer sk-x" {
		t.Errorf("requested %q with %q", path, authorization)
	}
	if len(models) != 2 || models[0].ID != "fast" || len(models[0].Pricing) == 0 || models[1].ID != "local" || len(models[1].Pricing) != 0 {
		t.Errorf("read %+v", models)
	}

	status = http.StatusUnauthorized
	if _, err := listModels(context.Background(), server.URL+agentgatewayv1alpha1.APIBasePath, "sk-x"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a refusal must be an error that says so, got %v", err)
	}
}

// fakePriceList answers /v1/models as the gateway would.
type fakePriceList struct {
	mu     sync.Mutex
	priced map[string]bool // catalog name to whether it has a price; absent is not listed
	err    error
	key    string // the last key it was asked with
}

func (l *fakePriceList) set(name string, priced bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.priced[name] = priced
}

func (l *fakePriceList) fail(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.err = err
}

func (l *fakePriceList) lastKey() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.key
}

func (l *fakePriceList) list(_ context.Context, _, key string) ([]ListedModel, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.key = key
	if l.err != nil {
		return nil, l.err
	}
	var models []ListedModel
	for name, priced := range l.priced {
		model := ListedModel{ID: name}
		if priced {
			model.Pricing = map[string]any{"prompt": "0.000001"}
		}
		models = append(models, model)
	}
	return models, nil
}

// runDataPlane stands in for agentgateway running the gateway at a version.
func runDataPlane(version string, settled bool) {
	GinkgoHelper()
	markDeploymentAvailable(testGatewayNamespace, GatewayName)

	named := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: testGatewayNamespace, Name: GatewayName}}
	live := updateObject(named, func(live *appsv1.Deployment) {
		if live.Labels == nil {
			live.Labels = map[string]string{}
		}
		live.Labels[dataPlaneVersionLabel] = version
	})
	updateObjectStatus(named, func(status *appsv1.Deployment) {
		status.Status.ObservedGeneration = live.Generation
		status.Status.Replicas, status.Status.UpdatedReplicas = 1, 1
		status.Status.ReadyReplicas, status.Status.AvailableReplicas = 1, 1
		if !settled {
			status.Status.Replicas = 2
		}
	})
}

var _ = Describe("the prices of the catalog's models", func() {
	var (
		mgrCancel context.CancelFunc
		mgrDone   chan error
		prices    *fakePriceList
	)

	BeforeEach(func() {
		ensureNamespaceExists(testGatewayNamespace)
		createReadyPlatform()

		var mgrCtx context.Context
		mgrCtx, mgrCancel = context.WithCancel(ctx)

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:     k8sClient.Scheme(),
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: crconfig.Controller{SkipNameValidation: ptrTo(true)},
		})
		Expect(err).NotTo(HaveOccurred())

		prices = &fakePriceList{priced: map[string]bool{}}
		Expect((&AgentGatewayCatalogReconciler{
			Client:     mgr.GetClient(),
			Scheme:     mgr.GetScheme(),
			ListModels: prices.list,
		}).SetupWithManager(mgr)).To(Succeed())

		mgrDone = make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			mgrDone <- mgr.Start(mgrCtx)
		}()
		go (&fakeGateway{}).run(mgrCtx)
	})

	AfterEach(func() {
		mgrCancel()
		Eventually(mgrDone, 10*time.Second).Should(Receive())
		cleanupCatalog()
		_ = k8sClient.DeleteAllOf(ctx, &appsv1.Deployment{}, client.InNamespace(testGatewayNamespace))
		_ = k8sClient.Delete(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: testGatewayNamespace, Name: OperatorKeyName},
		})
	})

	// What a key with a cost budget meets on a model.
	refuses := func(name string) func() (bool, error) {
		return func() (bool, error) {
			live := newModel()
			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: internalModelName(name),
			}, live)
			return refusesCostBudgets(live), err
		}
	}
	reason := func() string { return catalogConditionReason(agentgatewayv1alpha1.ConditionModelsPriced) }
	message := func() string {
		cond := findCondition(getCatalog().Status.Conditions, agentgatewayv1alpha1.ConditionModelsPriced)
		if cond == nil {
			return ""
		}
		return cond.Message
	}
	// Longer than it takes to notice a change on the timer.
	const nextReading = requeueShort + 10*time.Second

	model := func(name string) agentgatewayv1alpha1.CatalogModel {
		m := defaultCatalogModel()
		m.Name = name
		return m
	}

	It("refuses cost budgets on the models without a price, and names them", func() {
		runDataPlane("v1.9.0", true)
		prices.set("fast", true)
		prices.set("smart", false)
		createCatalogWithModels(model("fast"), model("smart"))

		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonModelsUnpriced))
		Expect(message()).To(ContainSubstring("no price for smart:"))
		Expect(refuses("fast")()).To(BeFalse())
		Expect(refuses("smart")()).To(BeTrue())

		// They serve every key without a cost budget, so nothing else changes.
		Expect(catalogCondition(agentgatewayv1alpha1.ConditionReady)).To(Equal(metav1.ConditionTrue))
		Expect(getCatalog().Status.AvailableModels).To(Equal([]string{"fast", "smart"}))

		By("giving the model a price")
		prices.set("smart", true)
		Eventually(reason, nextReading, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReady))
		Expect(refuses("smart")()).To(BeFalse())
	})

	It("refuses cost budgets on a new model until its price is read", func() {
		runDataPlane("v1.9.0", true)
		prices.fail(errors.New("connection refused"))
		createCatalog()

		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonFailed))
		Expect(message()).To(ContainSubstring("connection refused"))
		Expect(refuses("fast")()).To(BeTrue())
		Expect(catalogCondition(agentgatewayv1alpha1.ConditionReady)).To(Equal(metav1.ConditionTrue),
			"keys without a cost budget work, so sessions must not wait for this")

		prices.set("fast", true)
		prices.fail(nil)
		Eventually(refuses("fast"), nextReading, pollInterval).Should(BeFalse())
	})

	It("refuses cost budgets again when the upstream model changes", func() {
		runDataPlane("v1.9.0", true)
		prices.set("fast", true)
		createCatalog()
		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReady))
		Expect(refuses("fast")()).To(BeFalse())

		prices.set("fast", false)
		updateCatalog(func(live *agentgatewayv1alpha1.AgentGatewayCatalog) {
			live.Spec.Models[0].Model = "gpt-5"
		})
		// Before the gateway can have listed anything about the new one.
		Eventually(refuses("fast"), priceSettleTime, pollInterval).Should(BeTrue())
		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonModelsUnpriced))
	})

	// A pod that is starting can answer without the prices, and an operator
	// upgrade meets models that never refused anybody. Neither may stop a
	// running workshop on one reading.
	It("refuses on a model being served only once a second reading agrees", func() {
		runDataPlane("v1.9.0", true)
		prices.set("fast", true)
		createCatalog()
		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReady))

		prices.set("fast", false)
		// A reading now rather than on the next minute.
		updateCatalog(func(live *agentgatewayv1alpha1.AgentGatewayCatalog) { live.Spec.RequestTimeout = "90s" })
		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonModelsUnpriced))
		Expect(refuses("fast")()).To(BeFalse())

		Eventually(refuses("fast"), nextReading, pollInterval).Should(BeTrue())
	})

	It("leaves a model as it is while the prices can't be read", func() {
		runDataPlane("v1.9.0", true)
		prices.set("fast", true)
		createCatalog()
		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReady))

		prices.fail(errors.New("connection refused"))
		updateCatalog(func(live *agentgatewayv1alpha1.AgentGatewayCatalog) { live.Spec.RequestTimeout = "90s" })
		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonFailed))
		Consistently(refuses("fast"), 3*time.Second, pollInterval).Should(BeFalse())
	})

	It("waits out a rollout, during which a pod of the old version still answers", func() {
		runDataPlane("v1.9.0", false)
		prices.set("fast", false)
		createCatalog()

		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonWaiting))
		Consistently(prices.lastKey, 3*time.Second, pollInterval).Should(BeEmpty(), "nothing may be read during a rollout")

		prices.set("fast", true)
		runDataPlane("v1.9.0", true)
		Eventually(reason, nextReading, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReady))
	})

	DescribeTable("refuses nothing on a gateway that doesn't list prices, and says so",
		func(version, named string) {
			runDataPlane(version, true)
			prices.set("fast", false)
			createCatalog()

			Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonPricesNotListed))
			Expect(message()).To(And(ContainSubstring(named), ContainSubstring("$0.001")))
			Consistently(refuses("fast"), 3*time.Second, pollInterval).Should(BeFalse())
			Expect(catalogCondition(agentgatewayv1alpha1.ConditionReady)).To(Equal(metav1.ConditionTrue))
		},
		Entry("an older version", "v1.8.1", "agentgateway v1.8.1"),
		Entry("no version", "", "unknown version"),
	)

	It("reads them with a key of its own that has no cost budget", func() {
		runDataPlane("v1.9.0", true)
		prices.set("fast", true)
		createCatalog()
		Eventually(reason, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReady))

		registration := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{
			Namespace: testGatewayNamespace, Name: OperatorKeyName,
		}, registration)).To(Succeed())
		Expect(registration.Labels).To(HaveKeyWithValue(agentgatewayv1alpha1.RegistrationLabel, "true"))

		entry, err := parseRegistration(registration.Data[OperatorKeyName])
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.KeyHash).To(Equal(participantkey.Hash(prices.lastKey())))
		Expect(entry.Metadata).NotTo(HaveKey(metadataKeyCostBudget), "it would be refused")
		Expect(entry.Metadata).To(HaveKeyWithValue(metadataKeyTokenBudget, "1"), "it is not for calling models")

		By("losing the registration")
		Expect(k8sClient.Delete(ctx, registration)).To(Succeed())
		updateCatalog(func(live *agentgatewayv1alpha1.AgentGatewayCatalog) { live.Spec.RequestTimeout = "90s" })
		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKeyFromObject(registration), &corev1.ConfigMap{})
		}, pollTimeout, pollInterval).Should(Succeed())
	})
})
