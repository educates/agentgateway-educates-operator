package controller

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
)

// The rate-limit service and its counter store.
//
// Rendered as plain objects rather than installed from a chart: they are static
// infrastructure with no per-workshop variation, and vendoring two more charts
// to express four objects would be more machinery than the problem needs.
//
// The counter store runs without persistence: no PVC, no volume. Counters
// reset on restart, which resets budgets. That is deliberate and acceptable for
// a disposable workshop cluster, and it keeps the "no long-term persistence"
// constraint ADR-0001 exists to protect (ADR-0003).

const (
	// Pinned to a commit tag. The project's last versioned release is v1.4.0,
	// from 2020; since then it publishes only commit tags and a moving
	// `master`, and an operator release has to keep deploying the rate-limit
	// service it was tested with.
	ratelimitImage = "envoyproxy/ratelimit:a7a61514"
	redisImage     = "redis:7-alpine"

	redisName = "agentgateway-ratelimit-redis"
	redisPort = 6379

	// redisUID and redisGID are the redis user and group redis:7-alpine
	// creates. They are stated here because the image does not declare a
	// default USER, so the pod has to name one, see ensureRedis.
	redisUID = 999
	redisGID = 1000

	// ratelimitConfigMapName holds the rate-limit service's domain
	// configuration.
	ratelimitConfigMapName = "agentgateway-ratelimit-config"
)

// reconcileRateLimit converges the rate-limit service and its counter store.
func (r *AgentGatewayPlatformReconciler) reconcileRateLimit(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform, namespace string) (bool, ctrl.Result, error) {
	for _, step := range []func(context.Context, *agentgatewayv1alpha1.AgentGatewayPlatform, string) error{
		r.ensureRateLimitConfig,
		r.ensureRedis,
		r.ensureRedisService,
		r.ensureRateLimitDeployment,
		r.ensureRateLimitService,
	} {
		if err := step(ctx, platform, namespace); err != nil {
			setCondition(&platform.Status.Conditions, platform.Generation,
				agentgatewayv1alpha1.ConditionRateLimitReady, metav1.ConditionFalse,
				agentgatewayv1alpha1.ReasonFailed, err.Error())
			platform.Status.Phase = agentgatewayv1alpha1.PlatformFailed
			if statusErr := r.updateStatus(ctx, platform); statusErr != nil {
				logf.FromContext(ctx).Error(statusErr, "recording a rate-limit failure")
			}
			return false, ctrl.Result{}, err
		}
	}

	// Both Deployments, not just the rate-limit service. The service starts and
	// reports Available with no counter store reachable: it retries redis in
	// the background and answers checks meanwhile, so gating on it alone let
	// the platform report Ready while the store was dead, which is what
	// ConditionRateLimitReady exists to rule out. Token budgets are not
	// enforceable without the store, and a workshop that believes it has a
	// budget when it does not is worse than one that waits.
	for _, name := range []string{redisName, RateLimitServiceName} {
		available, err := r.deploymentAvailable(ctx, namespace, name)
		if err != nil {
			return false, ctrl.Result{}, err
		}
		if !available {
			setCondition(&platform.Status.Conditions, platform.Generation,
				agentgatewayv1alpha1.ConditionRateLimitReady, metav1.ConditionFalse,
				agentgatewayv1alpha1.ReasonWaiting,
				fmt.Sprintf("waiting for the %s Deployment to become available", name))
			platform.Status.Phase = agentgatewayv1alpha1.PlatformInstalling
			return false, ctrl.Result{RequeueAfter: requeueShort}, r.updateStatus(ctx, platform)
		}
	}

	setCondition(&platform.Status.Conditions, platform.Generation,
		agentgatewayv1alpha1.ConditionRateLimitReady, metav1.ConditionTrue,
		agentgatewayv1alpha1.ReasonReady, "the rate-limit service is available")
	return true, ctrl.Result{}, nil
}

// ensureRateLimitConfig writes the rate-limit service's domain configuration.
//
// The descriptor here must match the one in the policy: the policy names the
// domain and the descriptor key, and this file declares that the key exists.
//
// A shared config file cannot hold a row per attendee: that is exactly the
// contention the one-registration-per-session design avoids, so a grant that
// asks for a specific ceiling carries it on its own registration and reaches
// the service through the policy's limitOverride (ADR-0003).
//
// This row is what every *other* grant is enforced at. A grant that names no
// budget registers none, so the gateway falls through to here, which is what
// makes the catalog's default live: editing the catalog rewrites this one
// ConfigMap and every inheriting session follows, with no grant reconciled and
// no registration rewritten. With no catalog default configured the row is the
// built-in constant, so a key with no budget is treated as an ordinary
// attendee rather than an unlimited one.
func (r *AgentGatewayPlatformReconciler) ensureRateLimitConfig(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform, namespace string) error {
	// Read across rather than passed in, as the policy's failure mode is: a
	// catalog that does not exist yet leaves the built-in constant in place,
	// and the catalog controller re-renders this when it becomes ready.
	defaultBudget := agentgatewayv1alpha1.DefaultTokenBudget
	catalog := &agentgatewayv1alpha1.AgentGatewayCatalog{}
	if err := r.Get(ctx, types.NamespacedName{Name: agentgatewayv1alpha1.SingletonName}, catalog); err == nil {
		defaultBudget = catalog.EffectiveDefaultTokenBudget()
	} else if !apierrors.IsNotFound(err) {
		return err
	}

	config := renderRateLimitConfig(string(agentgatewayv1alpha1.DefaultBudgetWindow), defaultBudget)

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ratelimitConfigMapName,
			Namespace: namespace,
			Labels:    map[string]string{ManagedByLabel: ManagedByValue},
		},
		Data: map[string]string{RateLimitDomain + ".yaml": config},
	}
	return r.applyOwned(ctx, platform, cm, func(live client.Object) {
		live.(*corev1.ConfigMap).Data = cm.Data
	})
}

// renderRateLimitConfig builds the rate-limit service's domain configuration.
//
// A pure function so the descriptor row, which decides what every inheriting
// grant is enforced at, can be asserted without an API server.
func renderRateLimitConfig(window string, defaultBudget int64) string {
	// The nested row declares the cost descriptor's two-entry key. The
	// per-attendee ceiling always arrives through the policy's limitOverride,
	// since a shared file cannot hold a row per attendee, but the service still
	// requires the descriptor to be declared before it will honour an override
	// for it. The value here is never the operative one, so it is set to the
	// same figure as the token row rather than to something permissive.
	return fmt.Sprintf(`domain: %s
descriptors:
  - key: %s
    rate_limit:
      unit: %s
      requests_per_unit: %d
    descriptors:
      - key: %s
        rate_limit:
          unit: %s
          requests_per_unit: %d
`,
		RateLimitDomain,
		metadataKeySession, window, defaultBudget,
		metadataKeyCostBudget, window, defaultBudget)
}

// ensureRedis renders the counter store, deliberately without persistence.
func (r *AgentGatewayPlatformReconciler) ensureRedis(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform, namespace string) error {
	labels := map[string]string{
		ManagedByLabel:           ManagedByValue,
		"app.kubernetes.io/name": redisName,
	}

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      redisName,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptrTo(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptrTo(true),
						// RunAsUser is mandatory here, unlike on the ratelimit
						// Deployment below. RunAsNonRoot alone makes the kubelet
						// check the image's declared user, and redis:7-alpine
						// declares none: its Dockerfile has no USER line, so it
						// defaults to root. The kubelet cannot prove the
						// container will not be root and refuses to start it at
						// all, with CreateContainerConfigError:
						//
						//   container has runAsNonRoot and image will run as root
						//
						// That is a permanent config error, not a crash loop: it
						// never resolves on retry. envoyproxy/ratelimit declares
						// USER 65532, which is why the same pod-level context
						// works there and only this one needs a UID.
						//
						// 999 is the redis user the image itself creates; the
						// group is 1000. Nothing is written to disk (there is no
						// volume at all, by design, ADR-0003) so the UID only
						// has to be non-root and to own nothing.
						RunAsUser:  ptrTo(int64(redisUID)),
						RunAsGroup: ptrTo(int64(redisGID)),
						FSGroup:    ptrTo(int64(redisGID)),
					},
					Containers: []corev1.Container{{
						Name:  "redis",
						Image: redisImage,
						// No volume of any kind: counters are ephemeral by
						// design (ADR-0003).
						Args:  []string{"--save", "", "--appendonly", "no"},
						Ports: []corev1.ContainerPort{{ContainerPort: redisPort}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptrTo(false),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
				},
			},
		},
	}

	return r.applyOwned(ctx, platform, deploy, func(live client.Object) {
		live.(*appsv1.Deployment).Spec = deploy.Spec
	})
}

func (r *AgentGatewayPlatformReconciler) ensureRedisService(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform, namespace string) error {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      redisName,
			Namespace: namespace,
			Labels:    map[string]string{ManagedByLabel: ManagedByValue},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app.kubernetes.io/name": redisName},
			Ports: []corev1.ServicePort{{
				Name:       "redis",
				Port:       redisPort,
				TargetPort: intstr.FromInt32(redisPort),
			}},
		},
	}
	return r.applyOwned(ctx, platform, svc, func(live client.Object) {
		l := live.(*corev1.Service)
		l.Spec.Selector = svc.Spec.Selector
		l.Spec.Ports = svc.Spec.Ports
	})
}

// ensureRateLimitDeployment renders the Envoy rate-limit service.
func (r *AgentGatewayPlatformReconciler) ensureRateLimitDeployment(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform, namespace string) error {
	labels := map[string]string{
		ManagedByLabel:           ManagedByValue,
		"app.kubernetes.io/name": RateLimitServiceName,
	}

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      RateLimitServiceName,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptrTo(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: ptrTo(true),
					},
					Containers: []corev1.Container{{
						Name:    "ratelimit",
						Image:   ratelimitImage,
						Command: []string{"/bin/ratelimit"},
						Env: []corev1.EnvVar{
							{Name: "USE_STATSD", Value: "false"},
							// With no sink chosen the service writes its
							// statistics to its log every few seconds, whatever
							// LOG_LEVEL says. Nothing collects them here.
							{Name: "DISABLE_STATS", Value: "true"},
							{Name: "LOG_LEVEL", Value: "warn"},
							{Name: "REDIS_SOCKET_TYPE", Value: "tcp"},
							{Name: "REDIS_URL", Value: fmt.Sprintf("%s:%d", redisName, redisPort)},
							{Name: "RUNTIME_ROOT", Value: "/data"},
							{Name: "RUNTIME_SUBDIRECTORY", Value: "ratelimit"},
							{Name: "RUNTIME_WATCH_ROOT", Value: "false"},
							{Name: "RUNTIME_IGNOREDOTFILES", Value: "true"},
							// The gRPC port agentgateway sends checks to.
							{Name: "GRPC_PORT", Value: fmt.Sprintf("%d", RateLimitPort)},
						},
						Ports: []corev1.ContainerPort{{
							Name:          "grpc",
							ContainerPort: RateLimitPort,
						}},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "config",
							MountPath: "/data/ratelimit/config",
						}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptrTo(false),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
					}},
					Volumes: []corev1.Volume{{
						Name: "config",
						VolumeSource: corev1.VolumeSource{
							ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: ratelimitConfigMapName,
								},
							},
						},
					}},
				},
			},
		},
	}

	return r.applyOwned(ctx, platform, deploy, func(live client.Object) {
		live.(*appsv1.Deployment).Spec = deploy.Spec
	})
}

func (r *AgentGatewayPlatformReconciler) ensureRateLimitService(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform, namespace string) error {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      RateLimitServiceName,
			Namespace: namespace,
			Labels:    map[string]string{ManagedByLabel: ManagedByValue},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app.kubernetes.io/name": RateLimitServiceName},
			Ports: []corev1.ServicePort{{
				Name:       "grpc",
				Port:       RateLimitPort,
				TargetPort: intstr.FromInt32(RateLimitPort),
			}},
		},
	}
	return r.applyOwned(ctx, platform, svc, func(live client.Object) {
		l := live.(*corev1.Service)
		l.Spec.Selector = svc.Spec.Selector
		l.Spec.Ports = svc.Spec.Ports
	})
}

// applyOwned creates an object owned by the platform, or updates the live one
// through the given mutation.
//
// Owned by the platform declaration so everything cascades when it is deleted,
// which is what keeps teardown from having to enumerate these by hand.
func (r *AgentGatewayPlatformReconciler) applyOwned(
	ctx context.Context,
	platform *agentgatewayv1alpha1.AgentGatewayPlatform,
	desired client.Object,
	mutate func(live client.Object),
) error {
	if err := controllerutil.SetControllerReference(platform, desired, r.Scheme); err != nil {
		return err
	}

	live, err := newEmptyLike(desired)
	if err != nil {
		return err
	}

	getErr := r.Get(ctx, types.NamespacedName{
		Namespace: desired.GetNamespace(), Name: desired.GetName(),
	}, live)
	if apierrors.IsNotFound(getErr) {
		if err := r.Create(ctx, desired); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create %T %s/%s: %w",
				desired, desired.GetNamespace(), desired.GetName(), err)
		}
		return nil
	}
	if getErr != nil {
		return getErr
	}

	mutate(live)
	if err := r.Update(ctx, live); err != nil {
		return fmt.Errorf("update %T %s/%s: %w",
			desired, desired.GetNamespace(), desired.GetName(), err)
	}
	return nil
}

// newEmptyLike returns an empty object of the same type, for a Get.
func newEmptyLike(obj client.Object) (client.Object, error) {
	switch obj.(type) {
	case *corev1.ConfigMap:
		return &corev1.ConfigMap{}, nil
	case *corev1.Service:
		return &corev1.Service{}, nil
	case *appsv1.Deployment:
		return &appsv1.Deployment{}, nil
	default:
		return nil, fmt.Errorf("no empty constructor for %T", obj)
	}
}

func ptrTo[T any](v T) *T { return &v }
