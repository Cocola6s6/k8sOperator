package controller

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	multienvv1alpha1 "github.com/example/multienv-operator/api/v1alpha1"
)

func branchDeploymentName(svcName, version string) string {
	return fmt.Sprintf("%s-%s", svcName, version)
}

func commonLabels(svcName, version string) map[string]string {
	return map[string]string{
		"app":        svcName,
		"version":    version,
		"managed-by": "multienv-operator",
	}
}

// buildDeployment constructs a Deployment for a versioned service.
func buildDeployment(
	be *multienvv1alpha1.BranchEnvironment,
	svc multienvv1alpha1.ServiceSpec,
) *appsv1.Deployment {
	name := branchDeploymentName(svc.Name, be.Spec.Version)
	labels := commonLabels(svc.Name, be.Spec.Version)

	replicas := int32(1)
	if svc.Replicas != nil {
		replicas = *svc.Replicas
	}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: be.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: labels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  svc.Name,
							Image: svc.Image,
							Ports: []corev1.ContainerPort{
								{ContainerPort: svc.Port, Protocol: corev1.ProtocolTCP},
							},
							Env: svc.Env,
						},
					},
				},
			},
		},
	}
}

// buildService constructs a ClusterIP Service for a versioned service.
func buildService(
	be *multienvv1alpha1.BranchEnvironment,
	svc multienvv1alpha1.ServiceSpec,
) *corev1.Service {
	name := branchDeploymentName(svc.Name, be.Spec.Version)
	labels := commonLabels(svc.Name, be.Spec.Version)

	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: be.Namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: labels,
			Ports: []corev1.ServicePort{
				{
					Port:       svc.Port,
					TargetPort: intstr.FromInt32(svc.Port),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
}

// buildEntryService constructs a "unified entry" Service (e.g. service-a, service-b)
// that provides the base DNS name for Istio VirtualService routing.
// Its selector points to the default version's pods.
func buildEntryService(
	be *multienvv1alpha1.BranchEnvironment,
	svc multienvv1alpha1.ServiceSpec,
) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svc.Name,
			Namespace: be.Namespace,
			Labels: map[string]string{
				"managed-by":  "multienv-operator",
				"entry-point": "true",
			},
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: commonLabels(svc.Name, be.Spec.Version),
			Ports: []corev1.ServicePort{
				{
					Port:       svc.Port,
					TargetPort: intstr.FromInt32(svc.Port),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
}
