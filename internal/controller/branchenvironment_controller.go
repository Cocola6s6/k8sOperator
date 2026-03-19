package controller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	multienvv1alpha1 "github.com/example/multienv-operator/api/v1alpha1"
)

const (
	finalizerName = "multienv.example.com/finalizer"
)

// BranchEnvironmentReconciler reconciles a BranchEnvironment object.
type BranchEnvironmentReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=multienv.example.com,resources=branchenvironments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=multienv.example.com,resources=branchenvironments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=multienv.example.com,resources=branchenvironments/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.istio.io,resources=virtualservices,verbs=get;list;watch;create;update;patch;delete

func (r *BranchEnvironmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// 1. Fetch the BranchEnvironment CR
	var be multienvv1alpha1.BranchEnvironment
	if err := r.Get(ctx, req.NamespacedName, &be); err != nil {
		if apierrors.IsNotFound(err) {
			logger.Info("BranchEnvironment deleted, skipping")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// 2. Handle deletion with finalizer
	if !be.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&be, finalizerName) {
			if err := r.cleanupOwnedResources(ctx, &be); err != nil {
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(&be, finalizerName)
			if err := r.Update(ctx, &be); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// 3. Add finalizer if missing
	if !controllerutil.ContainsFinalizer(&be, finalizerName) {
		controllerutil.AddFinalizer(&be, finalizerName)
		if err := r.Update(ctx, &be); err != nil {
			return ctrl.Result{}, err
		}
	}

	// 4. Set initial phase
	if be.Status.Phase == "" {
		be.Status.Phase = "Pending"
	}

	// 5. Reconcile each service override
	desiredNames := map[string]bool{}
	serviceStatuses := make([]multienvv1alpha1.ServiceDeployStatus, 0, len(be.Spec.Services))

	allReady := true
	for _, svc := range be.Spec.Services {
		deployName := branchDeploymentName(svc.Name, be.Spec.Version)
		desiredNames[deployName] = true

		// --- Deployment ---
		deployReady, err := r.reconcileDeployment(ctx, &be, svc)
		if err != nil {
			logger.Error(err, "failed to reconcile deployment", "service", svc.Name)
			r.setCondition(&be, "DeploymentsReady", metav1.ConditionFalse, "ReconcileError", err.Error())
			allReady = false
			continue
		}
		if !deployReady {
			allReady = false
		}

		// --- Service ---
		if err := r.reconcileService(ctx, &be, svc); err != nil {
			logger.Error(err, "failed to reconcile service", "service", svc.Name)
			allReady = false
			continue
		}

		// --- VirtualService (Istio routing) ---
		if err := r.reconcileVirtualService(ctx, &be, svc); err != nil {
			logger.Error(err, "failed to reconcile virtualservice", "service", svc.Name)
		}

		// --- Entry Service (unified DNS for Istio) ---
		if be.Spec.Default {
			if err := r.reconcileEntryService(ctx, &be, svc); err != nil {
				logger.Error(err, "failed to reconcile entry service", "service", svc.Name)
			}
		}

		serviceStatuses = append(serviceStatuses, multienvv1alpha1.ServiceDeployStatus{
			Name:       svc.Name,
			Deployment: deployName,
			Ready:      deployReady,
		})
	}

	// 6. Cleanup orphaned resources (removed from spec)
	if err := r.cleanupOrphans(ctx, &be, desiredNames); err != nil {
		logger.Error(err, "failed to cleanup orphaned resources")
	}

	// 7. Update status
	be.Status.Services = serviceStatuses
	be.Status.ActiveServices = len(serviceStatuses)

	if allReady && len(be.Spec.Services) > 0 {
		be.Status.Phase = "Running"
		r.setCondition(&be, "DeploymentsReady", metav1.ConditionTrue, "AllReady", "All branch deployments are ready")
	} else if len(be.Spec.Services) == 0 {
		be.Status.Phase = "Pending"
		r.setCondition(&be, "DeploymentsReady", metav1.ConditionFalse, "NoServices", "No services defined")
	} else {
		be.Status.Phase = "Pending"
	}

	r.setCondition(&be, "RoutingConfigured", metav1.ConditionTrue, "Configured",
		fmt.Sprintf("Routing rules configured for %d services", len(be.Spec.Services)))

	if err := r.Status().Update(ctx, &be); err != nil {
		logger.Error(err, "failed to update BranchEnvironment status")
		return ctrl.Result{}, err
	}

	if !allReady {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	return ctrl.Result{}, nil
}

// reconcileDeployment creates or updates the branch Deployment.
// Returns whether the deployment is ready.
func (r *BranchEnvironmentReconciler) reconcileDeployment(
	ctx context.Context,
	be *multienvv1alpha1.BranchEnvironment,
	svc multienvv1alpha1.ServiceSpec,
) (bool, error) {
	desired := buildDeployment(be, svc)

	if err := controllerutil.SetControllerReference(be, desired, r.Scheme); err != nil {
		return false, fmt.Errorf("set owner reference on deployment: %w", err)
	}

	existing := &appsv1.Deployment{}
	err := r.Get(ctx, types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}, existing)

	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err != nil {
			return false, fmt.Errorf("create deployment %s: %w", desired.Name, err)
		}
		log.FromContext(ctx).Info("created deployment", "name", desired.Name)
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get deployment %s: %w", desired.Name, err)
	}

	// Update if spec changed
	if !equality.Semantic.DeepEqual(existing.Spec.Template.Spec, desired.Spec.Template.Spec) ||
		!equality.Semantic.DeepEqual(existing.Spec.Replicas, desired.Spec.Replicas) {
		existing.Spec.Template.Spec = desired.Spec.Template.Spec
		existing.Spec.Replicas = desired.Spec.Replicas
		if err := r.Update(ctx, existing); err != nil {
			return false, fmt.Errorf("update deployment %s: %w", desired.Name, err)
		}
		log.FromContext(ctx).Info("updated deployment", "name", desired.Name)
	}

	ready := existing.Status.ReadyReplicas > 0 &&
		existing.Status.ReadyReplicas == existing.Status.Replicas
	return ready, nil
}

// reconcileService creates or updates the branch ClusterIP Service.
func (r *BranchEnvironmentReconciler) reconcileService(
	ctx context.Context,
	be *multienvv1alpha1.BranchEnvironment,
	svc multienvv1alpha1.ServiceSpec,
) error {
	desired := buildService(be, svc)

	if err := controllerutil.SetControllerReference(be, desired, r.Scheme); err != nil {
		return fmt.Errorf("set owner reference on service: %w", err)
	}

	existing := &corev1.Service{}
	err := r.Get(ctx, types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}, existing)

	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err != nil {
			return fmt.Errorf("create service %s: %w", desired.Name, err)
		}
		log.FromContext(ctx).Info("created service", "name", desired.Name)
		return nil
	}
	if err != nil {
		return fmt.Errorf("get service %s: %w", desired.Name, err)
	}

	// Update ports and selector if changed
	if !equality.Semantic.DeepEqual(existing.Spec.Ports, desired.Spec.Ports) ||
		!equality.Semantic.DeepEqual(existing.Spec.Selector, desired.Spec.Selector) {
		existing.Spec.Ports = desired.Spec.Ports
		existing.Spec.Selector = desired.Spec.Selector
		if err := r.Update(ctx, existing); err != nil {
			return fmt.Errorf("update service %s: %w", desired.Name, err)
		}
		log.FromContext(ctx).Info("updated service", "name", desired.Name)
	}
	return nil
}

// reconcileEntryService creates or updates the unified "entry" Service (e.g. service-a, service-b).
// Only called for the default BranchEnvironment; provides base DNS names for Istio routing.
func (r *BranchEnvironmentReconciler) reconcileEntryService(
	ctx context.Context,
	be *multienvv1alpha1.BranchEnvironment,
	svc multienvv1alpha1.ServiceSpec,
) error {
	desired := buildEntryService(be, svc)

	if err := controllerutil.SetControllerReference(be, desired, r.Scheme); err != nil {
		return fmt.Errorf("set owner reference on entry service: %w", err)
	}

	existing := &corev1.Service{}
	err := r.Get(ctx, types.NamespacedName{Name: desired.Name, Namespace: desired.Namespace}, existing)

	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err != nil {
			return fmt.Errorf("create entry service %s: %w", desired.Name, err)
		}
		log.FromContext(ctx).Info("created entry service", "name", desired.Name)
		return nil
	}
	if err != nil {
		return fmt.Errorf("get entry service %s: %w", desired.Name, err)
	}

	if !equality.Semantic.DeepEqual(existing.Spec.Ports, desired.Spec.Ports) ||
		!equality.Semantic.DeepEqual(existing.Spec.Selector, desired.Spec.Selector) {
		existing.Spec.Ports = desired.Spec.Ports
		existing.Spec.Selector = desired.Spec.Selector
		if err := r.Update(ctx, existing); err != nil {
			return fmt.Errorf("update entry service %s: %w", desired.Name, err)
		}
		log.FromContext(ctx).Info("updated entry service", "name", desired.Name)
	}
	return nil
}

// cleanupOrphans removes Deployments and Services owned by this CR but
// no longer listed in spec.services.
func (r *BranchEnvironmentReconciler) cleanupOrphans(
	ctx context.Context,
	be *multienvv1alpha1.BranchEnvironment,
	desiredNames map[string]bool,
) error {
	// Cleanup orphaned deployments
	var deployList appsv1.DeploymentList
	if err := r.List(ctx, &deployList,
		client.InNamespace(be.Namespace),
		client.MatchingLabels{"managed-by": "multienv-operator", "version": be.Spec.Version},
	); err != nil {
		return err
	}
	for i := range deployList.Items {
		dep := &deployList.Items[i]
		if !desiredNames[dep.Name] && isOwnedBy(dep, be) {
			if err := r.Delete(ctx, dep); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			log.FromContext(ctx).Info("deleted orphaned deployment", "name", dep.Name)
		}
	}

	// Cleanup orphaned services
	var svcList corev1.ServiceList
	if err := r.List(ctx, &svcList,
		client.InNamespace(be.Namespace),
		client.MatchingLabels{"managed-by": "multienv-operator", "version": be.Spec.Version},
	); err != nil {
		return err
	}
	for i := range svcList.Items {
		s := &svcList.Items[i]
		if !desiredNames[s.Name] && isOwnedBy(s, be) {
			if err := r.Delete(ctx, s); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			log.FromContext(ctx).Info("deleted orphaned service", "name", s.Name)
		}
	}
	return nil
}

// cleanupOwnedResources deletes all resources owned by this BranchEnvironment (for finalizer).
func (r *BranchEnvironmentReconciler) cleanupOwnedResources(ctx context.Context, be *multienvv1alpha1.BranchEnvironment) error {
	logger := log.FromContext(ctx)
	logger.Info("cleaning up all owned resources", "branchEnvironment", be.Name)

	// K8s GC handles most cleanup via OwnerReference, but we also
	// clean up VirtualService entries that may be shared across BranchEnvironments.
	for _, svc := range be.Spec.Services {
		if err := r.removeVirtualServiceRoute(ctx, be, svc); err != nil {
			logger.Error(err, "failed to remove virtualservice route", "service", svc.Name)
		}
	}
	return nil
}

func (r *BranchEnvironmentReconciler) setCondition(
	be *multienvv1alpha1.BranchEnvironment,
	condType string,
	status metav1.ConditionStatus,
	reason, message string,
) {
	meta.SetStatusCondition(&be.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})
}

func isOwnedBy(obj metav1.Object, owner *multienvv1alpha1.BranchEnvironment) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID == owner.UID {
			return true
		}
	}
	return false
}

// SetupWithManager registers the controller with the manager.
func (r *BranchEnvironmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&multienvv1alpha1.BranchEnvironment{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Complete(r)
}
