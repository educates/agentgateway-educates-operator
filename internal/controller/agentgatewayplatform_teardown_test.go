package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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
		namespace string
	)

	// Each spec gets its own gateway namespace.
	//
	// Teardown deletes the namespace, and envtest runs no namespace controller
	// to finish the job, so a shared one would sit in Terminating and every
	// later spec would fail to create anything in it.
	BeforeEach(func() {
		helmFac = helm.NewMemoryHelmFactory()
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
			Client:        mgr.GetClient(),
			Scheme:        mgr.GetScheme(),
			HelmClientFor: helmFac.For,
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

		It("survives a platform that names it as external", func() {
			createExternalPlatform(namespace, "my-gateway")
			Eventually(func() string {
				return conditionReason(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonUnsupported))
			expectUntouched()

			deletePlatformAndWait()
			expectUntouched()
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
		// Refused rather than half-done: the models would attach to a Gateway
		// this operator names, and nothing would ask for a participant key.
		It("is refused, with a message that says what to use instead", func() {
			createExternalPlatform(namespace, "someone-elses-gateway")

			Eventually(func() string {
				return conditionReason(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonUnsupported))
			Expect(conditionMessage(agentgatewayv1alpha1.ConditionReady)).To(ContainSubstring("BundledAgentgateway"))
			Expect(getPlatform().Status.Phase).To(Equal(agentgatewayv1alpha1.PlatformFailed))

			// No address, so nothing downstream can proceed on one.
			Expect(getPlatform().Status.GatewayURL).To(BeEmpty())
		})

		// A mistaken switch must cost nothing: attendees with a key are using
		// the bundled gateway.
		It("leaves a running bundled gateway alone, and resumes when switched back", func() {
			createPlatformIn(namespace)
			driveToReadyIn(namespace)
			Eventually(func() metav1.ConditionStatus {
				return conditionStatus(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			hc, err := helmFac.For(namespace)
			Expect(err).NotTo(HaveOccurred())

			switchTo := func(provider agentgatewayv1alpha1.AgentGatewayProvider) {
				GinkgoHelper()
				Eventually(func() error {
					platform := getPlatform()
					platform.Spec.Provider = provider
					platform.Spec.ExternalAgentgateway = &agentgatewayv1alpha1.ExternalAgentgatewaySpec{
						Namespace: "somewhere-else", GatewayName: "someone-elses-gateway",
					}
					return k8sClient.Update(ctx, platform)
				}, pollTimeout, pollInterval).Should(Succeed())
			}

			switchTo(agentgatewayv1alpha1.ProviderExternal)
			Eventually(func() string {
				return conditionReason(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonUnsupported))
			Expect(hc.Status(AgentgatewayReleaseName)).Error().NotTo(HaveOccurred())
			Expect(getPlatform().Status.GatewayNamespace).To(Equal(namespace),
				"registrations are still in the bundled gateway's namespace")

			switchTo(agentgatewayv1alpha1.ProviderBundled)
			Eventually(func() metav1.ConditionStatus {
				return conditionStatus(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// Deleting it while refused must still remove what was installed.
			switchTo(agentgatewayv1alpha1.ProviderExternal)
			Eventually(func() string {
				return conditionReason(agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonUnsupported))
			deletePlatformAndWait()
			Expect(hc.Status(AgentgatewayReleaseName)).Error().To(MatchError(helm.ErrReleaseNotFound))
			Expect(hc.Status(AgentgatewayCRDsReleaseName)).Error().To(MatchError(helm.ErrReleaseNotFound))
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
