package controller

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	releasecommon "helm.sh/helm/v4/pkg/release/common"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
	"github.com/educates/agentgateway-educates-operator/internal/helm"
	vendoredcharts "github.com/educates/agentgateway-educates-operator/vendored-charts"
)

// A gateway without its API-key policy answers requests that carry no key, on
// the cluster operator's credential. Nothing tells this operator that the policy
// is gone, so an installed platform is checked again and again, and these specs
// change it behind the operator's back.
var _ = Describe("AgentGatewayPlatform recheck", func() {
	var (
		mgrCancel context.CancelFunc
		mgrDone   chan error
		helmFac   *helm.MemoryHelmFactory
		namespace string
	)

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
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
			HelmClientFor: func(namespace string) (*helm.Client, error) {
				return helmFac.For(namespace)
			},
			RecheckInterval: time.Second,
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

		// The manager that would drain the finalizer is gone.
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

	// policyMode is how strictly the policy asks for a key, empty without one.
	policyMode := func() string {
		policy := newPolicy()
		if err := k8sClient.Get(ctx,
			types.NamespacedName{Namespace: namespace, Name: PolicyName}, policy); err != nil {
			return ""
		}
		mode, _, _ := unstructured.NestedString(policy.Object,
			"spec", "traffic", "apiKeyAuthentication", "mode")
		return mode
	}

	deletePolicy := func() {
		GinkgoHelper()
		policy := newPolicy()
		policy.SetNamespace(namespace)
		policy.SetName(PolicyName)
		Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
	}

	installPlatform := func() {
		GinkgoHelper()
		createPlatformIn(namespace)
		driveToReadyIn(namespace)
		Eventually(func() metav1.ConditionStatus {
			return conditionStatus(agentgatewayv1alpha1.ConditionReady)
		}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))
	}

	It("restores a deleted API-key policy", func() {
		installPlatform()
		deletePolicy()
		Eventually(policyMode, pollTimeout, pollInterval).Should(Equal("Strict"))
	})

	It("restores an API-key policy that no longer requires a key", func() {
		installPlatform()

		policy := newPolicy()
		policy.SetNamespace(namespace)
		policy.SetName(PolicyName)
		updateObject(policy, func(live *unstructured.Unstructured) {
			Expect(unstructured.SetNestedField(live.Object, "Optional",
				"spec", "traffic", "apiKeyAuthentication", "mode")).To(Succeed())
		})

		Eventually(policyMode, pollTimeout, pollInterval).Should(Equal("Strict"))
	})

	// A rate-limit service that can't start may stay that way for hours. The
	// gateway goes on serving meanwhile.
	It("restores the policy while the rate-limit service is down", func() {
		installPlatform()

		// The operator creates it again, and nothing here makes it available.
		Expect(k8sClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: RateLimitServiceName,
		}})).To(Succeed())
		Eventually(func() metav1.ConditionStatus {
			return conditionStatus(agentgatewayv1alpha1.ConditionRateLimitReady)
		}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionFalse))

		deletePolicy()
		Eventually(policyMode, pollTimeout, pollInterval).Should(Equal("Strict"))
		Expect(conditionStatus(agentgatewayv1alpha1.ConditionRateLimitReady)).
			To(Equal(metav1.ConditionFalse))
	})

	// The catalog, and with it every new grant, goes by Ready alone. A key handed
	// out while a step is missing doesn't work.
	It("is not ready while anything it needs is missing, and says what", func() {
		installPlatform()

		readyMessage := func() string {
			platform := getPlatform()
			cond := findCondition(platform.Status.Conditions, agentgatewayv1alpha1.ConditionReady)
			if cond == nil || cond.Status != metav1.ConditionFalse {
				return ""
			}
			return cond.Message
		}
		deleteDeployment := func(name string) {
			GinkgoHelper()
			Expect(k8sClient.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace, Name: name,
			}})).To(Succeed())
		}

		// From the last step back to the first, since the first one missing is
		// the one reported.
		deleteDeployment(RateLimitServiceName)
		Eventually(readyMessage, pollTimeout, pollInterval).Should(ContainSubstring(RateLimitServiceName))
		deleteDeployment(redisName)
		Eventually(readyMessage, pollTimeout, pollInterval).Should(ContainSubstring(redisName))
		deleteDeployment(GatewayName)
		Eventually(readyMessage, pollTimeout, pollInterval).Should(ContainSubstring("data-plane Deployment"))

		gateway := newGateway()
		gateway.SetNamespace(namespace)
		gateway.SetName(GatewayName)
		updateObjectStatus(gateway, func(live *unstructured.Unstructured) {
			unstructured.RemoveNestedField(live.Object, "status", "conditions")
		})
		Eventually(readyMessage, pollTimeout, pollInterval).Should(ContainSubstring("Programmed"))

		class := newGatewayClass()
		class.SetName(GatewayClassName)
		Expect(k8sClient.Delete(ctx, class)).To(Succeed())
		Eventually(readyMessage, pollTimeout, pollInterval).Should(ContainSubstring("GatewayClass"))
		deleteDeployment(AgentgatewayReleaseName)
		Eventually(readyMessage, pollTimeout, pollInterval).Should(ContainSubstring("control-plane Deployment"))

		driveToReadyIn(namespace)
		Eventually(func() metav1.ConditionStatus {
			return conditionStatus(agentgatewayv1alpha1.ConditionReady)
		}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))
	})

	It("recovers by itself from a rate-limit service it could not write", func() {
		ensureNamespaceExists(namespace)

		// A Deployment's selector can't be changed, so the operator can't turn
		// this one into its own.
		labels := map[string]string{"app": "in-the-way"}
		inTheWay := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: RateLimitServiceName},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "c", Image: "example.invalid/x:v1"}},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, inTheWay)).To(Succeed())

		createPlatformIn(namespace)
		driveToReadyIn(namespace)
		Eventually(func() string {
			return conditionReason(agentgatewayv1alpha1.ConditionRateLimitReady)
		}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonFailed))
		Expect(conditionReason(agentgatewayv1alpha1.ConditionReady)).
			To(Equal(agentgatewayv1alpha1.ReasonFailed))

		Expect(k8sClient.Delete(ctx, inTheWay)).To(Succeed())
		Eventually(func() error {
			deploy := &appsv1.Deployment{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(inTheWay), deploy); err != nil {
				return err
			}
			if deploy.Labels[ManagedByLabel] != ManagedByValue {
				return fmt.Errorf("still not the operator's: %v", deploy.Labels)
			}
			return nil
		}, pollTimeout, pollInterval).Should(Succeed())
	})

	It("installs once somebody else's release is out of the way", func() {
		hc, err := helmFac.For(namespace)
		Expect(err).NotTo(HaveOccurred())
		chrt, err := vendoredcharts.AgentgatewayCRDs()
		Expect(err).NotTo(HaveOccurred())
		Expect(hc.SeedRelease(AgentgatewayCRDsReleaseName, 1,
			releasecommon.StatusDeployed, chrt, map[string]any{},
			map[string]string{helm.OwnerLabel: "some-other-operator"})).To(Succeed())

		createPlatformIn(namespace)
		Eventually(func() string {
			return conditionReason(agentgatewayv1alpha1.ConditionReady)
		}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonReleaseConflict))

		// They uninstall it: a store without it.
		helmFac = helm.NewMemoryHelmFactory()
		Eventually(func() error {
			return releaseExists(helmFac, namespace, AgentgatewayReleaseName)
		}, pollTimeout, pollInterval).Should(Succeed())
	})

	// The gateway and the rate-limit service act on every write, and a
	// rewritten Deployment is a restart that loses the budget counters.
	It("writes nothing when nothing has changed", func() {
		installPlatform()

		gateway := newGateway()
		gateway.SetName(GatewayName)
		policy := newPolicy()
		policy.SetName(PolicyName)
		parameters := newParameters()
		parameters.SetName(ParametersName)
		objects := []client.Object{
			gateway, policy, parameters,
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: redisName}},
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: RateLimitServiceName}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: redisName}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: RateLimitServiceName}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: ratelimitConfigMapName}},
		}
		versions := func() map[string]string {
			GinkgoHelper()
			found := map[string]string{"platform": getPlatform().ResourceVersion}
			for _, obj := range objects {
				obj.SetNamespace(namespace)
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
				found[fmt.Sprintf("%T %s", obj, obj.GetName())] = obj.GetResourceVersion()
			}
			return found
		}

		before := versions()
		Consistently(versions, 5*time.Second, pollInterval).Should(Equal(before))

		// And it was looking all along.
		deletePolicy()
		Eventually(policyMode, pollTimeout, pollInterval).Should(Equal("Strict"))
	})
})
