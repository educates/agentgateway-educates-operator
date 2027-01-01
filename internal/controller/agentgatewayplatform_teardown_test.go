package controller

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
	"github.com/educates/agentgateway-educates-operator/internal/helm"
	vendoredcharts "github.com/educates/agentgateway-educates-operator/vendored-charts"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
)

// Ticket 04: teardown and provider switching.
//
// Both are things a cluster operator does deliberately and rarely, which is
// exactly when a silent failure goes unnoticed until it matters.
var _ = Describe("AgentGatewayPlatform teardown and provider switching", func() {
	var (
		mgrCancel context.CancelFunc
		mgrDone   chan error
		helmFac   *helm.MemoryHelmFactory
		helmErr   error // when set, no chart can be installed
		namespace string
	)

	// Each spec gets its own gateway namespace.
	//
	// Teardown deletes the namespace, and envtest runs no namespace controller
	// to finish the job, so a shared one would sit in Terminating and every
	// later spec would fail to create anything in it.
	BeforeEach(func() {
		helmFac = helm.NewMemoryHelmFactory()
		helmErr = nil
		namespace = uniqueGatewayNamespace()

		var mgrCtx context.Context
		mgrCtx, mgrCancel = context.WithCancel(ctx)

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:     k8sClient.Scheme(),
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: crconfig.Controller{SkipNameValidation: ptrTo(true)},
		})
		Expect(err).NotTo(HaveOccurred())

		Expect((&AgentGatewayPlatformReconciler{
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
			HelmClientFor: func(namespace string) (*helm.Client, error) {
				if helmErr != nil {
					return nil, helmErr
				}
				return helmFac.For(namespace)
			},
		}).SetupWithManager(mgr)).To(Succeed())

		mgrDone = make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			mgrDone <- mgr.Start(mgrCtx)
		}()
	})

	AfterEach(func() {
		mgrCancel()
		Eventually(mgrDone, 10*time.Second).Should(Receive())

		platform := &agentgatewayv1alpha1.AgentGatewayPlatform{}
		if err := k8sClient.Get(ctx,
			types.NamespacedName{Name: agentgatewayv1alpha1.SingletonName}, platform); err == nil {
			platform.Finalizers = nil
			_ = k8sClient.Update(ctx, platform)
			_ = k8sClient.Delete(ctx, platform)
		}
		Eventually(func() bool {
			err := k8sClient.Get(ctx, types.NamespacedName{Name: agentgatewayv1alpha1.SingletonName},
				&agentgatewayv1alpha1.AgentGatewayPlatform{})
			return apierrors.IsNotFound(err)
		}, pollTimeout, pollInterval).Should(BeTrue())

		cleanupGatewayObjectsIn(namespace)
	})

	Describe("deleting the platform declaration", func() {
		It("uninstalls the releases and releases the finalizer", func() {
			createPlatformIn(namespace)
			driveToReadyIn(namespace)

			Eventually(func() metav1.ConditionStatus {
				return conditionStatus(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			hc, err := helmFac.For(namespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(hc.Status(AgentgatewayReleaseName)).Error().NotTo(HaveOccurred())

			platform := getPlatform()
			Expect(k8sClient.Delete(ctx, platform)).To(Succeed())

			// Both releases go, not just the one.
			Eventually(func() error {
				_, err := hc.Status(AgentgatewayReleaseName)
				return err
			}, pollTimeout, pollInterval).Should(MatchError(helm.ErrReleaseNotFound))

			Eventually(func() error {
				_, err := hc.Status(AgentgatewayCRDsReleaseName)
				return err
			}, pollTimeout, pollInterval).Should(MatchError(helm.ErrReleaseNotFound))

			// And the declaration itself is gone rather than stuck behind its
			// own finalizer.
			Eventually(func() bool {
				err := k8sClient.Get(ctx,
					types.NamespacedName{Name: agentgatewayv1alpha1.SingletonName},
					&agentgatewayv1alpha1.AgentGatewayPlatform{})
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue())
		})

		It("removes the Gateway and the policy, so nothing is left configuring a gateway that is going away", func() {
			createPlatformIn(namespace)
			driveToReadyIn(namespace)

			Eventually(func() metav1.ConditionStatus {
				return conditionStatus(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// The policy is rendered as the last install step.
			Eventually(func() error {
				policy := newPolicy()
				return k8sClient.Get(ctx,
					types.NamespacedName{Namespace: namespace, Name: PolicyName}, policy)
			}, pollTimeout, pollInterval).Should(Succeed())

			platform := getPlatform()
			Expect(k8sClient.Delete(ctx, platform)).To(Succeed())

			Eventually(func() bool {
				policy := newPolicy()
				err := k8sClient.Get(ctx,
					types.NamespacedName{Namespace: namespace, Name: PolicyName}, policy)
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue())

			Eventually(func() bool {
				gw := newGateway()
				err := k8sClient.Get(ctx,
					types.NamespacedName{Namespace: namespace, Name: GatewayName}, gw)
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue())
		})

		// Models are the one kind here with no fixed name, so they are the one
		// teardown could quietly skip. They also carry no ownerReferences, so
		// nothing collects them: left behind, they outlive the Gateway they
		// were parented to and a later platform in the same namespace inherits
		// models from a catalog that may since have changed.
		It("deletes the models the catalog rendered", func() {
			createPlatformIn(namespace)
			driveToReadyIn(namespace)

			Eventually(func() metav1.ConditionStatus {
				return conditionStatus(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// A rendered pair, as the catalog controller would have written it.
			for _, name := range []string{"fast", "fast-upstream"} {
				model := newModel()
				model.SetName(name)
				model.SetNamespace(namespace)
				model.SetLabels(map[string]string{ManagedByLabel: ManagedByValue})
				Expect(unstructured.SetNestedMap(model.Object, map[string]any{
					"parentRefs": []any{
						map[string]any{
							"group": GatewayAPIGroup,
							"kind":  KindGateway,
							"name":  GatewayName,
						},
					},
					"provider":   "OpenAI",
					"visibility": "Public",
					"match":      map[string]any{"model": name},
				}, "spec")).To(Succeed())
				Expect(k8sClient.Create(ctx, model)).To(Succeed())
			}

			platform := getPlatform()
			Expect(k8sClient.Delete(ctx, platform)).To(Succeed())

			for _, name := range []string{"fast", "fast-upstream"} {
				Eventually(func() bool {
					err := k8sClient.Get(ctx,
						types.NamespacedName{Namespace: namespace, Name: name}, newModel())
					return apierrors.IsNotFound(err)
				}, pollTimeout, pollInterval).Should(BeTrue(),
					"%s must not outlive the platform", name)
			}
		})

		It("leaves a model it did not render", func() {
			createPlatformIn(namespace)
			driveToReadyIn(namespace)

			Eventually(func() metav1.ConditionStatus {
				return conditionStatus(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// No managed-by label: a cluster operator's own.
			foreign := newModel()
			foreign.SetName("hand-written")
			foreign.SetNamespace(namespace)
			Expect(unstructured.SetNestedMap(foreign.Object, map[string]any{
				"parentRefs": []any{
					map[string]any{
						"group": GatewayAPIGroup,
						"kind":  KindGateway,
						"name":  GatewayName,
					},
				},
				"provider":   "OpenAI",
				"visibility": "Public",
				"match":      map[string]any{"model": "hand-written"},
			}, "spec")).To(Succeed())
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			platform := getPlatform()
			Expect(k8sClient.Delete(ctx, platform)).To(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx,
					types.NamespacedName{Name: agentgatewayv1alpha1.SingletonName},
					&agentgatewayv1alpha1.AgentGatewayPlatform{})
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue())

			Expect(k8sClient.Get(ctx,
				types.NamespacedName{Namespace: namespace, Name: "hand-written"},
				newModel())).To(Succeed(),
				"a model without this operator's managed-by label must survive teardown")
		})

		// On an external agentgateway the namespace can outlive the platform, and
		// the operator's key has no session to clean up after it.
		It("removes the registration of the operator's own key, and no attendee's", func() {
			createPlatformIn(namespace)
			driveToReadyIn(namespace)

			registration := func(name string) *corev1.ConfigMap {
				return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace, Name: name,
					Labels: map[string]string{
						ManagedByLabel: ManagedByValue, agentgatewayv1alpha1.RegistrationLabel: "true",
					},
				}}
			}
			Expect(k8sClient.Create(ctx, registration(OperatorKeyName))).To(Succeed())
			Expect(k8sClient.Create(ctx, registration("ws-001-agentgateway"))).To(Succeed())

			deletePlatformAndWait()

			gone := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: OperatorKeyName}, &corev1.ConfigMap{})
			Expect(apierrors.IsNotFound(gone)).To(BeTrue())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "ws-001-agentgateway"},
				&corev1.ConfigMap{})).To(Succeed())
		})

		// Teardown is retried, so it must be safe to run against a cluster where
		// some of it has already happened.
		It("is idempotent: a drain with nothing left to remove still completes", func() {
			createPlatformIn(namespace)
			driveToReadyIn(namespace)

			Eventually(func() metav1.ConditionStatus {
				return conditionStatus(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// Remove the releases out from under the operator, as a
			// partially-completed earlier drain would have.
			hc, err := helmFac.For(namespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(hc.Uninstall(AgentgatewayReleaseName)).To(Succeed())
			Expect(hc.Uninstall(AgentgatewayCRDsReleaseName)).To(Succeed())

			platform := getPlatform()
			Expect(k8sClient.Delete(ctx, platform)).To(Succeed())

			// The drain must still finish rather than erroring on what is
			// already gone.
			Eventually(func() bool {
				err := k8sClient.Get(ctx,
					types.NamespacedName{Name: agentgatewayv1alpha1.SingletonName},
					&agentgatewayv1alpha1.AgentGatewayPlatform{})
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue())
		})
	})

	// Upstream's own quickstart installs agentgateway under the release names
	// this operator uses, into the namespace it uses by default, so the
	// releases found there may well be somebody else's.
	Describe("an agentgateway somebody else installed", func() {
		var hc *helm.Client

		BeforeEach(func() {
			ensureNamespaceExists(namespace)

			var err error
			hc, err = helmFac.For(namespace)
			Expect(err).NotTo(HaveOccurred())
			crds, err := vendoredcharts.AgentgatewayCRDs()
			Expect(err).NotTo(HaveOccurred())
			controlPlane, err := vendoredcharts.Agentgateway()
			Expect(err).NotTo(HaveOccurred())

			// No ownership label, as any other Helm client would leave it.
			Expect(hc.SeedRelease(AgentgatewayCRDsReleaseName, 1,
				releasecommon.StatusDeployed, crds, map[string]any{}, nil)).To(Succeed())
			Expect(hc.SeedRelease(AgentgatewayReleaseName, 1,
				releasecommon.StatusDeployed, controlPlane, map[string]any{}, nil)).To(Succeed())
		})

		expectUntouched := func() {
			GinkgoHelper()
			for _, name := range []string{AgentgatewayReleaseName, AgentgatewayCRDsReleaseName} {
				_, err := hc.Status(name)
				Expect(err).NotTo(HaveOccurred(), "release %s must survive", name)
			}
			ns := &corev1.Namespace{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: namespace}, ns)).To(Succeed())
			Expect(ns.DeletionTimestamp).To(BeNil(), "a namespace this operator did not create must survive")
		}

		It("survives a platform that refused to take it over and is then deleted", func() {
			createPlatformIn(namespace)
			Eventually(func() string {
				return conditionReason(agentgatewayv1alpha1.ConditionControlPlaneReady)
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReleaseConflict))

			deletePlatformAndWait()
			expectUntouched()
		})

		// In the same namespace, which is the hard case: everything of this
		// operator's goes and everything of theirs stays.
		It("survives a platform that runs on it and is then deleted", func() {
			createExternalPlatform(namespace)
			driveGatewayToReadyIn(namespace)
			Eventually(func() metav1.ConditionStatus {
				return conditionStatus(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))
			expectUntouched()

			deletePlatformAndWait()
			expectUntouched()
			for _, obj := range []*unstructured.Unstructured{newGateway(), newPolicy()} {
				name := GatewayName
				if obj.GetKind() == KindAgentgatewayPolicy {
					name = PolicyName
				}
				err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(), "this operator's own %s must go", obj.GetKind())
			}
		})

		It("keeps a Gateway that only shares this operator's name for one", func() {
			gw := newGateway()
			gw.SetName(GatewayName)
			gw.SetNamespace(namespace)
			Expect(unstructured.SetNestedMap(gw.Object, map[string]any{
				"gatewayClassName": GatewayClassName,
				"listeners": []any{map[string]any{
					"name": "llm", "port": int64(4000), "protocol": "HTTP",
				}},
			}, "spec")).To(Succeed())
			Expect(k8sClient.Create(ctx, gw)).To(Succeed())

			createPlatformIn(namespace)
			Eventually(func() string {
				return conditionReason(agentgatewayv1alpha1.ConditionControlPlaneReady)
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReleaseConflict))

			deletePlatformAndWait()
			Expect(k8sClient.Get(ctx,
				types.NamespacedName{Namespace: namespace, Name: GatewayName}, newGateway())).To(Succeed())
		})
	})

	Describe("the external provider", func() {
		isReady := func() metav1.ConditionStatus {
			return conditionStatus(agentgatewayv1alpha1.ConditionReady)
		}

		It("creates a protected Gateway of its own, and installs nothing", func() {
			createExternalPlatform(namespace)
			driveGatewayToReadyIn(namespace)
			Eventually(isReady, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			platform := getPlatform()
			Expect(platform.Status.GatewayNamespace).To(Equal(namespace))
			Expect(platform.Status.GatewayURL).To(ContainSubstring(GatewayName + "." + namespace + "."))

			// Served without this, the models would answer anyone.
			policy := newPolicy()
			Expect(k8sClient.Get(ctx,
				types.NamespacedName{Namespace: namespace, Name: PolicyName}, policy)).To(Succeed())
			mode, _, _ := unstructured.NestedString(policy.Object, "spec", "traffic", "apiKeyAuthentication", "mode")
			Expect(mode).To(Equal("Strict"))
			Expect(k8sClient.Get(ctx,
				types.NamespacedName{Namespace: namespace, Name: RateLimitServiceName}, &appsv1.Deployment{})).To(Succeed())

			hc, err := helmFac.For(namespace)
			Expect(err).NotTo(HaveOccurred())
			for _, name := range []string{AgentgatewayReleaseName, AgentgatewayCRDsReleaseName} {
				Expect(hc.Status(name)).Error().To(MatchError(helm.ErrReleaseNotFound))
			}
		})

		It("uses the GatewayClass the platform names, and follows it when it changes", func() {
			class := func() string {
				gw := newGateway()
				if err := k8sClient.Get(ctx,
					types.NamespacedName{Namespace: namespace, Name: GatewayName}, gw); err != nil {
					return ""
				}
				name, _, _ := unstructured.NestedString(gw.Object, "spec", "gatewayClassName")
				return name
			}
			createAcceptedGatewayClass()
			createExternalPlatform(namespace)
			Eventually(class, pollTimeout, pollInterval).Should(Equal(GatewayClassName))

			createAcceptedGatewayClassNamed("theirs")
			DeferCleanup(func() {
				gwc := newGatewayClass()
				gwc.SetName("theirs")
				_ = k8sClient.Delete(ctx, gwc)
			})
			updatePlatform(func(platform *agentgatewayv1alpha1.AgentGatewayPlatform) {
				platform.Spec.ExternalAgentgateway.GatewayClassName = "theirs"
			})
			Eventually(class, pollTimeout, pollInterval).Should(Equal("theirs"))
		})

		// "Disabling something actually removes it" (ADR-0005): the bundled
		// gateway goes, from the namespace it was in.
		It("removes the bundled gateway it replaces", func() {
			createPlatformIn(namespace)
			driveToReadyIn(namespace)
			Eventually(isReady, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			elsewhere := uniqueGatewayNamespace()
			updatePlatform(func(platform *agentgatewayv1alpha1.AgentGatewayPlatform) {
				platform.Spec.Provider = agentgatewayv1alpha1.ProviderExternal
				platform.Spec.ExternalAgentgateway = &agentgatewayv1alpha1.ExternalAgentgatewaySpec{Namespace: elsewhere}
			})
			DeferCleanup(func() { cleanupGatewayObjectsIn(elsewhere) })

			hc, err := helmFac.For(namespace)
			Expect(err).NotTo(HaveOccurred())
			for _, name := range []string{AgentgatewayReleaseName, AgentgatewayCRDsReleaseName} {
				Eventually(func() error {
					_, err := hc.Status(name)
					return err
				}, pollTimeout, pollInterval).Should(MatchError(helm.ErrReleaseNotFound))
			}
			driveGatewayToReadyIn(elsewhere)
			Eventually(func() string { return getPlatform().Status.GatewayNamespace },
				pollTimeout, pollInterval).Should(Equal(elsewhere))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx,
				types.NamespacedName{Namespace: namespace, Name: GatewayName}, newGateway()))).To(BeTrue())
		})
	})

	Describe("the external address", func() {
		It("is recorded on the status, and removed with the setting", func() {
			createPlatformIn(namespace)
			updatePlatform(func(platform *agentgatewayv1alpha1.AgentGatewayPlatform) {
				platform.Spec.ExternalURL = "https://llm.example.com:8443"
			})
			driveToReadyIn(namespace)
			external := func() string { return getPlatform().Status.ExternalURL }
			Eventually(external, pollTimeout, pollInterval).Should(Equal("https://llm.example.com:8443"))

			updatePlatform(func(platform *agentgatewayv1alpha1.AgentGatewayPlatform) {
				platform.Spec.ExternalURL = ""
			})
			Eventually(external, pollTimeout, pollInterval).Should(BeEmpty())
		})

		// The gateway serves its API at the root only, so an address with a path
		// would be accepted here and then fail at every request.
		It("is refused with a path, or without a scheme", func() {
			for _, url := range []string{
				"https://llm.example.com/v1", "https://llm.example.com/", "llm.example.com", "ftp://llm.example.com",
			} {
				err := k8sClient.Create(ctx, &agentgatewayv1alpha1.AgentGatewayPlatform{
					ObjectMeta: metav1.ObjectMeta{Name: agentgatewayv1alpha1.SingletonName},
					Spec:       agentgatewayv1alpha1.AgentGatewayPlatformSpec{ExternalURL: url},
				})
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: %v", url, err)
			}
		})
	})

	Describe("a bundled install that cannot go ahead", func() {
		// It used to be in the operator's log only, with an empty status.
		It("says so on the status, and names what is in the way", func() {
			helmErr = errors.New("cannot be imported into the current release")
			createPlatformIn(namespace)

			// envtest serves agentgateway's CRDs with no Helm annotations, as
			// an installation made without Helm leaves them.
			Eventually(func() string {
				return conditionReason(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReleaseConflict))
			message := conditionMessage(agentgatewayv1alpha1.ConditionReady)
			Expect(message).To(ContainSubstring("already installed on this cluster"))
			Expect(message).To(ContainSubstring("provider: ExternalAgentgateway"))
			Expect(message).To(ContainSubstring("cannot be imported"), "the original error must survive")
		})
	})

	Describe("tolerating a partially dismantled cluster", func() {
		// The Educates installer's teardown guard hardcodes the three platform
		// component kinds and will not wait for this operator's resources, so
		// cluster services, and the CRDs behind these kinds, can be removed
		// while this operator is still draining.
		It("completes teardown when the objects it would delete are already gone", func() {
			createPlatformIn(namespace)
			driveToReadyIn(namespace)

			Eventually(func() metav1.ConditionStatus {
				return conditionStatus(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// Delete the Gateway, policy and parameters out from under the
			// operator, as a teardown that ran ahead of it would have.
			cleanupGatewayObjectsIn(namespace)

			platform := getPlatform()
			Expect(k8sClient.Delete(ctx, platform)).To(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx,
					types.NamespacedName{Name: agentgatewayv1alpha1.SingletonName},
					&agentgatewayv1alpha1.AgentGatewayPlatform{})
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue(),
				"a delete of something already gone must not block teardown")
		})

		// A release left in a failed state must not be treated as ours to
		// converge, nor block a drain.
		It("drains a release that is in a failed state", func() {
			hc, err := helmFac.For(namespace)
			Expect(err).NotTo(HaveOccurred())

			chrt, err := vendoredcharts.AgentgatewayCRDs()
			Expect(err).NotTo(HaveOccurred())
			Expect(hc.SeedRelease(AgentgatewayCRDsReleaseName, 1,
				releasecommon.StatusFailed, chrt, map[string]any{},
				map[string]string{helm.OwnerLabel: helm.OwnerValue})).To(Succeed())

			createPlatformIn(namespace)

			// Held rather than churned, because the inputs have not changed.
			Eventually(func() string {
				return conditionReason(agentgatewayv1alpha1.ConditionControlPlaneReady)
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonFailed))

			platform := getPlatform()
			Expect(k8sClient.Delete(ctx, platform)).To(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx,
					types.NamespacedName{Name: agentgatewayv1alpha1.SingletonName},
					&agentgatewayv1alpha1.AgentGatewayPlatform{})
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue())
		})
	})
})
