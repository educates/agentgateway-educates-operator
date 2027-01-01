package controller

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
	"github.com/educates/agentgateway-educates-operator/internal/helm"
)

// reconcileDelete drains everything this operator installed, then releases the
// finalizer.
//
// Order is the strict reverse of install. Every step tolerates a missing object
// and a missing kind, because the Educates installer's teardown guard does not
// wait for this operator and can remove cluster services, and the CRDs behind
// these kinds, first.
func (r *AgentGatewayPlatformReconciler) reconcileDelete(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !controllerutil.ContainsFinalizer(platform, PlatformFinalizer) {
		return ctrl.Result{}, nil
	}

	platform.Status.Phase = agentgatewayv1alpha1.PlatformUninstalling
	setCondition(&platform.Status.Conditions, platform.Generation,
		agentgatewayv1alpha1.ConditionReady, metav1.ConditionFalse,
		agentgatewayv1alpha1.ReasonUninstalling, "uninstalling the gateway")
	if err := r.updateStatus(ctx, platform); err != nil {
		log.V(1).Info("could not record uninstalling status; continuing with teardown", "error", err)
	}

	if err := r.drainPrevious(ctx, platform); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.drainAll(ctx, platform, platform.GatewayNamespace()); err != nil {
		return ctrl.Result{}, err
	}
	return r.releaseFinalizer(ctx, platform)
}

// drainPrevious removes what an earlier version of the spec installed and the
// current one does not: everything in a namespace the platform has moved away
// from, and the bundled agentgateway of a platform switched to an external one.
//
// Like any drain it removes only what this operator created, so it is safe in a
// namespace somebody else's agentgateway also lives in.
func (r *AgentGatewayPlatformReconciler) drainPrevious(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform) error {
	namespace := platform.GatewayNamespace()
	if previous := platform.Status.GatewayNamespace; previous != "" && previous != namespace {
		if err := r.drainAll(ctx, platform, previous); err != nil {
			return err
		}
	}
	if platform.Spec.Provider == agentgatewayv1alpha1.ProviderExternal {
		return r.drainReleases(ctx, namespace)
	}
	return nil
}

// drainAll removes everything, in strict reverse install order.
//
// Idempotent throughout: a retried drain after a partial failure re-attempts
// only what is still there, because every step tolerates absence.
//
// Removes only what this operator created. The namespace and the release names
// are the ones upstream's quickstart uses, so a platform that refused to take
// over somebody else's agentgateway still passes through here when deleted.
func (r *AgentGatewayPlatformReconciler) drainAll(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform, namespace string) error {
	// 7, 6: the policy and the Gateway, which takes its data-plane pods with it
	// by owner reference.
	if err := r.drainConfiguration(ctx, namespace); err != nil {
		return err
	}

	// 5, 4, 3: the rate-limit service, the control plane, then its CRDs.
	if err := r.drainReleases(ctx, namespace); err != nil {
		return err
	}

	// The namespace is deleted last, and only if this platform created it.
	// Nothing agentgateway installs carries a finalizer, so nothing here can
	// block the namespace delete (ADR-0005).
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, types.NamespacedName{Name: namespace}, ns); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(ns, platform) {
		return nil
	}
	return r.deleteIfPresent(ctx, ns)
}

// drainConfiguration removes the objects this operator creates directly, as
// opposed to via Helm.
func (r *AgentGatewayPlatformReconciler) drainConfiguration(ctx context.Context, namespace string) error {
	if err := r.deleteIfManaged(ctx, newPolicy(), namespace, PolicyName); err != nil {
		return fmt.Errorf("delete API-key policy: %w", err)
	}

	if err := r.deleteIfManaged(ctx, newGateway(), namespace, GatewayName); err != nil {
		return fmt.Errorf("delete Gateway: %w", err)
	}

	// Also the pre-rename Gateway, in case teardown is the first thing an
	// upgraded operator does and reconcile never got the chance to prune it.
	// Label-guarded exactly as pruneLegacyGateway is: a Gateway of that name
	// this operator did not create is not ours to remove, on teardown either.
	if err := r.pruneLegacyGateway(ctx, namespace); err != nil {
		return fmt.Errorf("delete legacy Gateway: %w", err)
	}

	if err := r.deleteIfManaged(ctx, newParameters(), namespace, ParametersName); err != nil {
		return fmt.Errorf("delete parameters overlay: %w", err)
	}

	if err := r.drainModels(ctx, namespace); err != nil {
		return fmt.Errorf("delete catalog models: %w", err)
	}

	if err := r.drainOperatorKey(ctx, namespace); err != nil {
		return fmt.Errorf("delete the operator's key registration: %w", err)
	}

	return nil
}

// drainOperatorKey removes the registration of the key the catalog controller
// reads the models with. The registrations of attendees are the sessions' to
// remove.
func (r *AgentGatewayPlatformReconciler) drainOperatorKey(ctx context.Context, namespace string) error {
	registration := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: OperatorKeyName}, registration); err != nil {
		return client.IgnoreNotFound(err)
	}
	if registration.Labels[ManagedByLabel] != ManagedByValue {
		return nil
	}
	return r.deleteIfPresent(ctx, registration)
}

// drainModels removes the models the catalog rendered.
//
// Unlike everything else here these have no fixed name, a catalog names them,
// so they are found by label rather than constructed. They also carry no
// ownerReferences, so nothing collects them on their own: without this they
// outlive the Gateway they were parented to, and a later platform in the same
// namespace inherits models from a catalog that may since have changed.
//
// Label-scoped, so a model a cluster operator wrote by hand is left alone, and
// tolerant of a missing kind: agentgateway's CRDs may already be gone by the
// time this runs (ADR-0005).
func (r *AgentGatewayPlatformReconciler) drainModels(ctx context.Context, namespace string) error {
	models := newModelList()
	if err := r.List(ctx, models,
		client.InNamespace(namespace),
		client.MatchingLabels{ManagedByLabel: ManagedByValue},
	); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	for i := range models.Items {
		if err := r.deleteIfPresent(ctx, &models.Items[i]); err != nil {
			return err
		}
	}
	return nil
}

// drainReleases uninstalls this operator's Helm releases.
func (r *AgentGatewayPlatformReconciler) drainReleases(ctx context.Context, namespace string) error {
	for _, releaseName := range []string{
		RateLimitReleaseName,
		AgentgatewayReleaseName,
		AgentgatewayCRDsReleaseName,
	} {
		if err := r.uninstallRelease(ctx, namespace, releaseName); err != nil {
			return err
		}
	}
	return nil
}

// deleteIfManaged deletes an object this operator created, going by its
// managed-by label. One of the same name without it is somebody else's.
func (r *AgentGatewayPlatformReconciler) deleteIfManaged(ctx context.Context, obj *unstructured.Unstructured, namespace, name string) error {
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, obj); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}
	if obj.GetLabels()[ManagedByLabel] != ManagedByValue {
		return nil
	}
	return r.deleteIfPresent(ctx, obj)
}

// uninstallRelease removes one Helm release, tolerating its absence and leaving
// one this operator does not own.
func (r *AgentGatewayPlatformReconciler) uninstallRelease(ctx context.Context, namespace, releaseName string) error {
	hc, err := r.HelmClientFor(namespace)
	if err != nil {
		return fmt.Errorf("build helm client for %s: %w", namespace, err)
	}
	err = hc.Uninstall(releaseName)
	if errors.Is(err, helm.ErrNotOwned) {
		logf.FromContext(ctx).Info("leaving a Helm release this operator does not own",
			"release", releaseName, "namespace", namespace)
		return nil
	}
	if err != nil {
		return fmt.Errorf("uninstall %s: %w", releaseName, err)
	}
	return nil
}

// releaseFinalizer removes the finalizer so deletion can proceed.
func (r *AgentGatewayPlatformReconciler) releaseFinalizer(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform) (ctrl.Result, error) {
	live := &agentgatewayv1alpha1.AgentGatewayPlatform{}
	if err := r.Get(ctx, types.NamespacedName{Name: platform.Name}, live); err != nil {
		return ctrl.Result{}, nil
	}
	controllerutil.RemoveFinalizer(live, PlatformFinalizer)
	if err := r.Update(ctx, live); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}
