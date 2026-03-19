package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	multienvv1alpha1 "github.com/example/multienv-operator/api/v1alpha1"
)

var virtualServiceGVK = schema.GroupVersionKind{
	Group:   "networking.istio.io",
	Version: "v1beta1",
	Kind:    "VirtualService",
}

func vsRoutingName(svcName string) string {
	return fmt.Sprintf("%s-routing", svcName)
}

// reconcileVirtualService ensures an Istio VirtualService exists for the service
// with a header-match route directing x-version traffic to the versioned service.
// If this BranchEnvironment is marked as default, it also sets the fallback route.
func (r *BranchEnvironmentReconciler) reconcileVirtualService(
	ctx context.Context,
	be *multienvv1alpha1.BranchEnvironment,
	svc multienvv1alpha1.ServiceSpec,
) error {
	logger := log.FromContext(ctx)
	vsName := vsRoutingName(svc.Name)
	versionedHost := branchDeploymentName(svc.Name, be.Spec.Version)

	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(virtualServiceGVK)
	err := r.Get(ctx, types.NamespacedName{Name: vsName, Namespace: be.Namespace}, existing)

	if apierrors.IsNotFound(err) {
		vs := buildNewVirtualService(vsName, be.Namespace, svc.Name, be.Spec.Version, versionedHost, be.Spec.Default)
		if err := r.Create(ctx, vs); err != nil {
			if apierrors.IsNotFound(err) {
				logger.Info("Istio VirtualService CRD not installed, skipping routing", "service", svc.Name)
				return nil
			}
			return fmt.Errorf("create virtualservice %s: %w", vsName, err)
		}
		logger.Info("created VirtualService", "name", vsName)
		return nil
	}
	if err != nil {
		if isNoMatchError(err) {
			logger.Info("Istio CRDs not found, skipping VirtualService reconciliation")
			return nil
		}
		return fmt.Errorf("get virtualservice %s: %w", vsName, err)
	}

	if err := ensureRouteInVS(existing, be.Spec.Version, versionedHost, be.Spec.Default); err != nil {
		return err
	}
	if err := r.Update(ctx, existing); err != nil {
		return fmt.Errorf("update virtualservice %s: %w", vsName, err)
	}
	logger.Info("updated VirtualService", "name", vsName)
	return nil
}

// removeVirtualServiceRoute removes the route for a specific version from a shared VirtualService.
func (r *BranchEnvironmentReconciler) removeVirtualServiceRoute(
	ctx context.Context,
	be *multienvv1alpha1.BranchEnvironment,
	svc multienvv1alpha1.ServiceSpec,
) error {
	logger := log.FromContext(ctx)
	vsName := vsRoutingName(svc.Name)

	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(virtualServiceGVK)
	err := r.Get(ctx, types.NamespacedName{Name: vsName, Namespace: be.Namespace}, existing)
	if apierrors.IsNotFound(err) || isNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}

	httpRoutes, found, _ := unstructured.NestedSlice(existing.Object, "spec", "http")
	if !found {
		return nil
	}

	filtered := make([]interface{}, 0, len(httpRoutes))
	for _, route := range httpRoutes {
		routeMap, ok := route.(map[string]interface{})
		if !ok {
			filtered = append(filtered, route)
			continue
		}
		// Remove both the header-match route and the default route for this version
		if isVersionRoute(routeMap, be.Spec.Version) || (be.Spec.Default && isDefaultRoute(routeMap)) {
			continue
		}
		filtered = append(filtered, route)
	}

	if len(filtered) == 0 {
		if err := r.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		logger.Info("deleted VirtualService (no more routes)", "name", vsName)
		return nil
	}

	if err := unstructured.SetNestedSlice(existing.Object, filtered, "spec", "http"); err != nil {
		return err
	}
	return r.Update(ctx, existing)
}

// buildNewVirtualService creates a VirtualService with one version's route.
func buildNewVirtualService(
	name, namespace, svcName, version, versionedHost string, isDefault bool,
) *unstructured.Unstructured {
	routes := []interface{}{
		buildHTTPRoute(version, versionedHost),
	}
	if isDefault {
		routes = append(routes, buildFallbackRoute(versionedHost))
	}

	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "networking.istio.io/v1beta1",
			"kind":       "VirtualService",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
				"labels": map[string]interface{}{
					"managed-by": "multienv-operator",
				},
			},
			"spec": map[string]interface{}{
				"hosts": []interface{}{svcName},
				"http":  routes,
			},
		},
	}
}

// buildHTTPRoute returns a header-match route for a specific version.
func buildHTTPRoute(version, versionedHost string) map[string]interface{} {
	return map[string]interface{}{
		"match": []interface{}{
			map[string]interface{}{
				"headers": map[string]interface{}{
					"x-version": map[string]interface{}{
						"exact": version,
					},
				},
			},
		},
		"route": []interface{}{
			map[string]interface{}{
				"destination": map[string]interface{}{
					"host": versionedHost,
				},
			},
		},
	}
}

// buildFallbackRoute returns a catch-all route (no match conditions) for the default version.
func buildFallbackRoute(defaultHost string) map[string]interface{} {
	return map[string]interface{}{
		"route": []interface{}{
			map[string]interface{}{
				"destination": map[string]interface{}{
					"host": defaultHost,
				},
			},
		},
	}
}

// ensureRouteInVS ensures the VirtualService contains the route for the given version.
// If isDefault, also ensures a fallback route at the end.
func ensureRouteInVS(
	vs *unstructured.Unstructured,
	version, versionedHost string, isDefault bool,
) error {
	httpRoutes, _, _ := unstructured.NestedSlice(vs.Object, "spec", "http")

	// Update or insert the header-match route
	found := false
	for i, route := range httpRoutes {
		routeMap, ok := route.(map[string]interface{})
		if !ok {
			continue
		}
		if isVersionRoute(routeMap, version) {
			httpRoutes[i] = buildHTTPRoute(version, versionedHost)
			found = true
			break
		}
	}

	if !found {
		// Insert before any fallback route (last entry without "match")
		newRoute := buildHTTPRoute(version, versionedHost)
		inserted := false
		for i, route := range httpRoutes {
			routeMap, ok := route.(map[string]interface{})
			if !ok {
				continue
			}
			if isDefaultRoute(routeMap) {
				httpRoutes = append(httpRoutes[:i], append([]interface{}{newRoute}, httpRoutes[i:]...)...)
				inserted = true
				break
			}
		}
		if !inserted {
			httpRoutes = append(httpRoutes, newRoute)
		}
	}

	// Handle default fallback route
	if isDefault {
		// Remove old fallback, add new one at the end
		filtered := make([]interface{}, 0, len(httpRoutes))
		for _, route := range httpRoutes {
			routeMap, ok := route.(map[string]interface{})
			if ok && isDefaultRoute(routeMap) {
				continue
			}
			filtered = append(filtered, route)
		}
		filtered = append(filtered, buildFallbackRoute(versionedHost))
		httpRoutes = filtered
	}

	return unstructured.SetNestedSlice(vs.Object, httpRoutes, "spec", "http")
}

// isVersionRoute checks whether a route has a header match for the given version.
func isVersionRoute(routeMap map[string]interface{}, version string) bool {
	matches, ok := routeMap["match"]
	if !ok {
		return false
	}
	matchList, ok := matches.([]interface{})
	if !ok || len(matchList) == 0 {
		return false
	}
	firstMatch, ok := matchList[0].(map[string]interface{})
	if !ok {
		return false
	}
	headers, ok := firstMatch["headers"]
	if !ok {
		return false
	}
	headersMap, ok := headers.(map[string]interface{})
	if !ok {
		return false
	}
	xVersion, ok := headersMap["x-version"]
	if !ok {
		return false
	}
	xvMap, ok := xVersion.(map[string]interface{})
	if !ok {
		return false
	}
	exact, _ := xvMap["exact"].(string)
	return exact == version
}

// isDefaultRoute checks whether a route has no "match" conditions (i.e. catch-all fallback).
func isDefaultRoute(routeMap map[string]interface{}) bool {
	_, hasMatch := routeMap["match"]
	return !hasMatch
}

func isNoMatchError(err error) bool {
	_, ok := err.(*meta.NoResourceMatchError)
	return ok
}
