package controller

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
)

// Gateway API and agentgateway resources are handled as unstructured objects
// rather than typed ones.
//
// Their CRDs may not exist when the operator starts: the Gateway API ones
// arrive with this operator's Helm chart (ADR-0006) and agentgateway's arrive
// from the charts the platform installs, and a typed client caches a REST
// mapping at startup, so every typed call to a kind whose CRD appeared later
// fails until the pod restarts. Unstructured access with an explicit GVK
// sidesteps that entirely.

func newGatewayClass() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   GatewayAPIGroup,
		Version: GatewayAPIVersion,
		Kind:    KindGatewayClass,
	})
	return u
}

func newGateway() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   GatewayAPIGroup,
		Version: GatewayAPIVersion,
		Kind:    KindGateway,
	})
	return u
}

func newParameters() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   AgentgatewayGroup,
		Version: AgentgatewayVersion,
		Kind:    KindAgentgatewayParameters,
	})
	return u
}

func newPolicy() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   AgentgatewayGroup,
		Version: AgentgatewayVersion,
		Kind:    KindAgentgatewayPolicy,
	})
	return u
}

func newModel() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   AgentgatewayGroup,
		Version: AgentgatewayVersion,
		Kind:    KindAgentgatewayModel,
	})
	return u
}

// newModelList is newModel for a List call. Models are the one kind here with
// no fixed name, a catalog names them, so both the catalog's prune and the
// platform's teardown have to find them by label rather than construct them.
func newModelList() *unstructured.UnstructuredList {
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   AgentgatewayGroup,
		Version: AgentgatewayVersion,
		Kind:    KindAgentgatewayModel + "List",
	})
	return l
}

// unstructuredConditionTrue reads a status condition from an unstructured
// object.
//
// Used for Gateway's Programmed and GatewayClass's Accepted, both of which are
// standard Gateway API conditions.
func unstructuredConditionTrue(u *unstructured.Unstructured, condType string) bool {
	conditions, found, err := unstructured.NestedSlice(u.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	for _, raw := range conditions {
		cond, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if cond["type"] == condType {
			return cond["status"] == string(metav1.ConditionTrue)
		}
	}
	return false
}

// ensureParameters creates or updates the AgentgatewayParameters overlay that
// forces the data-plane Service to ClusterIP.
//
// agentgateway's own default is LoadBalancer, which never gets an address on a
// cluster with no load-balancer provider. Sessions reach the gateway over
// in-cluster DNS and nothing external ever connects to it, so this is not a
// user-facing field: a knob whose default is correct everywhere is surface
// without a decision behind it (ADR-0005).
//
// The overlay is a strategic-merge patch on the generated ServiceSpec. Creating
// it is only half the job: an overlay nothing references is inert, so the
// Gateway carries a spec.infrastructure.parametersRef pointing here. See
// ensureGatewayParametersRef.
func (r *AgentGatewayPlatformReconciler) ensureParameters(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform, namespace string) error {
	desired := newParameters()
	desired.SetName(ParametersName)
	desired.SetNamespace(namespace)
	desired.SetLabels(map[string]string{ManagedByLabel: ManagedByValue})
	if err := unstructured.SetNestedField(desired.Object,
		"ClusterIP", "spec", "service", "spec", "type"); err != nil {
		return err
	}
	if err := applyAdminInterface(desired, adminInterfaceExposed(platform)); err != nil {
		return err
	}

	live := newParameters()
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ParametersName}, live)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return r.Create(ctx, desired)
		}
		return err
	}

	// Only the field this operator owns is written, so a cluster operator who
	// has added their own overlay fields keeps them.
	if err := unstructured.SetNestedField(live.Object,
		"ClusterIP", "spec", "service", "spec", "type"); err != nil {
		return err
	}
	if err := applyAdminInterface(live, adminInterfaceExposed(platform)); err != nil {
		return err
	}
	return r.Update(ctx, live)
}

// applyAdminInterface writes, or clears, everything the admin interface needs:
// the listener's bind address and the Service port that reaches it.
//
// Both halves are required and neither is sufficient alone. Binding the
// listener without publishing the port leaves the UI reachable only from
// inside the pod; publishing the port without binding the listener leaves a
// Service port whose connections are refused. Splitting them across two places
// is what makes a half-configured gateway look like a working one.
func applyAdminInterface(u *unstructured.Unstructured, exposed bool) error {
	if err := applyAdminAddr(u, exposed); err != nil {
		return err
	}
	return applyAdminServicePort(u, exposed)
}

// applyAdminServicePort adds, or removes, the data-plane Service port for the
// admin interface.
//
// agentgateway derives the generated Service's ports from the Gateway's
// listeners, and the admin interface is not a listener: a Gateway serving LLM
// traffic on 4000 gets a Service with exactly one port, whatever the admin
// listener is bound to. The port therefore has to be added explicitly, through
// the same overlay that sets the Service type.
//
// The overlay is a strategic merge patch, and ServiceSpec.Ports merges on the
// `port` key, so naming only this port leaves the generated listener ports
// untouched rather than replacing the list. Removing it on the way back down
// matters as much as adding it: a Service port left pointing at a listener that
// is no longer bound accepts connections and then refuses them, which reads as
// a broken gateway rather than a disabled feature.
func applyAdminServicePort(u *unstructured.Unstructured, exposed bool) error {
	const (
		adminPortName = "admin"
		adminPort     = int64(15000)
	)

	ports, _, err := unstructured.NestedSlice(u.Object, "spec", "service", "spec", "ports")
	if err != nil {
		return err
	}

	// Drop any existing entry for this port first, so the write is idempotent
	// and so disabling is a plain removal. A cluster operator's own ports are
	// keyed by a different port number and survive untouched.
	kept := make([]any, 0, len(ports))
	for _, raw := range ports {
		port, ok := raw.(map[string]any)
		if !ok {
			kept = append(kept, raw)
			continue
		}
		if value, found, err := unstructured.NestedInt64(port, "port"); err == nil && found && value == adminPort {
			continue
		}
		kept = append(kept, raw)
	}

	if exposed {
		kept = append(kept, map[string]any{
			"name":       adminPortName,
			"port":       adminPort,
			"protocol":   "TCP",
			"targetPort": adminPort,
		})
	}

	if len(kept) == 0 {
		unstructured.RemoveNestedField(u.Object, "spec", "service", "spec", "ports")
		return nil
	}
	return unstructured.SetNestedSlice(u.Object, kept, "spec", "service", "spec", "ports")
}

// adminInterfaceExposed reports whether the admin interface should be bound to
// all interfaces.
func adminInterfaceExposed(platform *agentgatewayv1alpha1.AgentGatewayPlatform) bool {
	return platform != nil &&
		platform.Spec.AdminInterface != nil &&
		platform.Spec.AdminInterface.Exposed
}

// applyAdminAddr writes, or clears, the admin listener's bind address in the
// overlay's rawConfig.
//
// rawConfig is merged into the data plane's generated config file, and the key
// has to sit under a nested `config` block: agentgateway rejects a top-level
// adminAddr outright ("unknown field `adminAddr`, expected one of `config`,
// `binds`, ...") and the pod then crash-loops rather than starting with the
// setting ignored. That failure mode is why this is built by hand here instead
// of being handed to a cluster operator as raw YAML to get right.
//
// The value binds both address families, matching how agentgateway's own
// stats and readiness listeners are configured. Its absence is not neutral:
// leaving the key behind after the field is turned off would keep the interface
// exposed until someone edited the overlay, so disabling actively removes it.
// Only this one key is touched, so any other rawConfig a cluster operator has
// set survives, and an emptied config block is pruned rather than left as
// noise.
func applyAdminAddr(u *unstructured.Unstructured, exposed bool) error {
	const adminAddrAllInterfaces = "[::]:15000"

	if exposed {
		return unstructured.SetNestedField(u.Object,
			adminAddrAllInterfaces, "spec", "rawConfig", "config", "adminAddr")
	}

	unstructured.RemoveNestedField(u.Object, "spec", "rawConfig", "config", "adminAddr")

	// Prune the containers this operator would have created, but only when they
	// are empty: a cluster operator's own sibling keys keep them alive.
	cfg, found, err := unstructured.NestedMap(u.Object, "spec", "rawConfig", "config")
	if err != nil {
		return err
	}
	if found && len(cfg) == 0 {
		unstructured.RemoveNestedField(u.Object, "spec", "rawConfig", "config")
	}
	raw, found, err := unstructured.NestedMap(u.Object, "spec", "rawConfig")
	if err != nil {
		return err
	}
	if found && len(raw) == 0 {
		unstructured.RemoveNestedField(u.Object, "spec", "rawConfig")
	}
	return nil
}

// ensureGateway creates the Gateway, which is what causes agentgateway to
// provision data-plane pods.
//
// The GatewayClass is referenced but never created here: agentgateway's own
// controller creates it, after leader election.
func (r *AgentGatewayPlatformReconciler) ensureGateway(ctx context.Context, platform *agentgatewayv1alpha1.AgentGatewayPlatform, namespace string) error {
	if err := r.pruneLegacyGateway(ctx, namespace); err != nil {
		return err
	}

	live := newGateway()
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: GatewayName}, live)
	if err == nil {
		// The Gateway exists. Its spec is not rewritten wholesale on every
		// pass: doing so would fight anyone who attached an extra listener. Two
		// fields are written because a Gateway created by an earlier build is
		// broken without them, see ensureListenerRouteKinds and
		// ensureGatewayParametersRef, and its class because the platform
		// configures it.
		if err := r.ensureListenerRouteKinds(ctx, live); err != nil {
			return err
		}
		// Re-read: ensureListenerRouteKinds may have written, which makes the
		// copy above stale and the next Update a conflict.
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: GatewayName}, live); err != nil {
			return err
		}
		if err := r.ensureGatewayParametersRef(ctx, live); err != nil {
			return err
		}
		return r.ensureGatewayClass(ctx, live, platform.GatewayClassName())
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	gw := newGateway()
	gw.SetName(GatewayName)
	gw.SetNamespace(namespace)
	gw.SetLabels(map[string]string{ManagedByLabel: ManagedByValue})

	spec := map[string]any{
		"gatewayClassName": platform.GatewayClassName(),
		"infrastructure": map[string]any{
			"parametersRef": map[string]any{
				"group": AgentgatewayGroup,
				"kind":  KindAgentgatewayParameters,
				"name":  ParametersName,
			},
		},
		"listeners": []any{
			map[string]any{
				"name":     GatewayListenerName,
				"port":     int64(GatewayPort),
				"protocol": "HTTP",
				// Routes may attach from any namespace: models are rendered
				// into the gateway namespace, but leaving this open avoids a
				// second change if per-workshop routes are ever added.
				"allowedRoutes": map[string]any{
					"namespaces": map[string]any{"from": "All"},
					"kinds":      listenerRouteKinds(),
				},
			},
		},
	}
	if err := unstructured.SetNestedMap(gw.Object, spec, "spec"); err != nil {
		return err
	}

	if err := r.Create(ctx, gw); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create Gateway %s/%s: %w", namespace, GatewayName, err)
	}
	return nil
}

// listenerRouteKinds is what the listener accepts.
//
// AgentgatewayModel is strictly opt-in: agentgateway's default kinds for an
// HTTP listener are HTTPRoute and GRPCRoute, and a model attaching to a
// listener that does not name its kind is dropped: the listener still reports
// Accepted and Programmed while attachedRoutes stays 0, and every request then
// 404s with "route not found" while the Gateway looks healthy. Naming the kind
// is what enables the listener's built-in LLM paths, /v1/chat/completions and
// /v1/models.
//
// HTTPRoute is listed alongside it deliberately. Setting kinds at all narrows
// the listener to exactly what is listed, so omitting HTTPRoute would revoke
// the default. Nothing here creates one today, but a listener that silently
// stopped accepting them would be a trap for whoever adds the first.
func listenerRouteKinds() []any {
	return []any{
		map[string]any{
			"group": GatewayAPIGroup,
			"kind":  KindHTTPRoute,
		},
		map[string]any{
			"group": AgentgatewayGroup,
			"kind":  KindAgentgatewayModel,
		},
	}
}

// ensureListenerRouteKinds adds the model kind to a Gateway that predates it.
//
// The Gateway's spec is otherwise left alone once created, but this one field
// cannot be: a platform installed before this operator named the kind has a
// listener that ignores every model it renders, and nothing about that state
// self-corrects. Only allowedRoutes.kinds on the listener this operator owns is
// written; an extra listener someone else attached is untouched.
func (r *AgentGatewayPlatformReconciler) ensureListenerRouteKinds(ctx context.Context, gw *unstructured.Unstructured) error {
	listeners, found, err := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	if err != nil || !found {
		return err
	}

	changed := false
	for i, raw := range listeners {
		listener, ok := raw.(map[string]any)
		if !ok || listener["name"] != GatewayListenerName {
			continue
		}

		allowed, _ := listener["allowedRoutes"].(map[string]any)
		if allowed == nil {
			allowed = map[string]any{}
		}
		if equality.Semantic.DeepEqual(allowed["kinds"], listenerRouteKinds()) {
			continue
		}
		allowed["kinds"] = listenerRouteKinds()
		if allowed["namespaces"] == nil {
			allowed["namespaces"] = map[string]any{"from": "All"}
		}
		listener["allowedRoutes"] = allowed
		listeners[i] = listener
		changed = true
	}

	if !changed {
		return nil
	}
	if err := unstructured.SetNestedSlice(gw.Object, listeners, "spec", "listeners"); err != nil {
		return err
	}
	return r.Update(ctx, gw)
}

// ensureGatewayClass moves an existing Gateway to the class the platform names,
// the one field of its spec that is configuration.
func (r *AgentGatewayPlatformReconciler) ensureGatewayClass(ctx context.Context, gw *unstructured.Unstructured, className string) error {
	if current, _, _ := unstructured.NestedString(gw.Object, "spec", "gatewayClassName"); current == className {
		return nil
	}
	if err := unstructured.SetNestedField(gw.Object, className, "spec", "gatewayClassName"); err != nil {
		return err
	}
	return r.Update(ctx, gw)
}

// ensureGatewayParametersRef points an existing Gateway at the parameters
// overlay, so a Gateway created before this operator wrote the ref still gets
// ClusterIP.
//
// The ref goes on the Gateway rather than the GatewayClass because the
// GatewayClass is agentgateway's own object: its controller creates it after
// leader election (ADR-0005), and writing a field into a resource another
// controller owns invites a write loop where each side reasserts its version.
// The Gateway is this operator's, so nothing contends for it. agentgateway
// applies GatewayClass overlays first and Gateway overlays second, so the
// Gateway-level ref also wins outright over anything set cluster-wide.
//
// Only the ref is written; the rest of the spec is left alone.
func (r *AgentGatewayPlatformReconciler) ensureGatewayParametersRef(ctx context.Context, gw *unstructured.Unstructured) error {
	desired := map[string]any{
		"group": AgentgatewayGroup,
		"kind":  KindAgentgatewayParameters,
		"name":  ParametersName,
	}

	current, found, err := unstructured.NestedMap(gw.Object, "spec", "infrastructure", "parametersRef")
	if err != nil {
		return err
	}
	if found && equality.Semantic.DeepEqual(current, desired) {
		return nil
	}

	if err := unstructured.SetNestedMap(gw.Object, desired,
		"spec", "infrastructure", "parametersRef"); err != nil {
		return err
	}
	return r.Update(ctx, gw)
}

// pruneLegacyGateway removes the Gateway an earlier build created under the
// name the control-plane Helm release also uses.
//
// That Gateway can never become Programmed, see LegacyGatewayName, and
// renaming a Kubernetes object means creating a new one, so the wedged original
// would otherwise stay behind logging a rejected apply forever. Deleting it
// takes its data-plane Deployment and Service with it and leaves the
// control-plane objects of the same name untouched, since those belong to the
// Helm release and were never owned by the Gateway.
//
// Guarded on this operator's own managed-by label: a cluster operator who
// hand-wrote a Gateway called "agentgateway", or who points spec.provider at an
// external one, keeps it.
func (r *AgentGatewayPlatformReconciler) pruneLegacyGateway(ctx context.Context, namespace string) error {
	if LegacyGatewayName == GatewayName {
		return nil
	}

	legacy := newGateway()
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: LegacyGatewayName}, legacy)
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return err
	}

	if legacy.GetLabels()[ManagedByLabel] != ManagedByValue {
		return nil
	}

	if err := r.Delete(ctx, legacy); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete legacy Gateway %s/%s: %w", namespace, LegacyGatewayName, err)
	}
	return nil
}

// kindPresent reports whether a kind's CRD is established, by asking the REST
// mapper rather than reading CRD objects.
//
// A no-match is not taken at face value: the mapper caches, so it reports a
// miss both when the CRDs are genuinely absent and when they were installed
// after this mapper last looked. Those are indistinguishable from the error
// alone, so a miss resets the mapper and asks once more. Without that, the
// `gatewayAPI.install: false` path, where a cluster operator installs Gateway
// API themselves after this operator is already running, would sit in
// Installing until someone restarted the pod.
func (r *AgentGatewayPlatformReconciler) kindPresent(gk schema.GroupKind, version string) (bool, error) {
	_, err := r.RESTMapper().RESTMapping(gk, version)
	if err == nil {
		return true, nil
	}
	if !meta.IsNoMatchError(err) {
		return false, err
	}

	resetter, ok := r.RESTMapper().(meta.ResettableRESTMapper)
	if !ok {
		return false, nil
	}
	resetter.Reset()

	if _, err := r.RESTMapper().RESTMapping(gk, version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// deleteIfPresent deletes an object, tolerating both a missing object and a
// missing kind.
//
// Both cases are normal during teardown: EducatesClusterConfig's own teardown
// guard hardcodes the three platform component kinds and will not wait for this
// operator's resources, so cluster services, and the CRDs defining these
// kinds, can be removed while this operator is still draining (ADR-0005).
func (r *AgentGatewayPlatformReconciler) deleteIfPresent(ctx context.Context, obj client.Object) error {
	if err := r.Delete(ctx, obj); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || apierrors.IsMethodNotSupported(err) {
			return nil
		}
		// A CRD that has been removed surfaces as a no-kind-match, which the
		// typed client reports as a *meta.NoKindMatchError wrapped in a
		// discovery failure. Both are tolerated above.
		return err
	}
	return nil
}
