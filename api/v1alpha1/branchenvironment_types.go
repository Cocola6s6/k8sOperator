package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ServiceSpec defines a service to deploy in this environment.
type ServiceSpec struct {
	// Name of the service.
	Name string `json:"name"`

	// Container image for this version.
	Image string `json:"image"`

	// +kubebuilder:default=1
	Replicas *int32 `json:"replicas,omitempty"`

	// Container port the service listens on.
	Port int32 `json:"port"`

	// Additional environment variables.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`
}

// BranchEnvironmentSpec defines the desired state of an environment version.
type BranchEnvironmentSpec struct {
	// Version identifier, maps to the x-version request header value.
	Version string `json:"version"`

	// Default marks this version as the fallback when no x-version header is present.
	// Exactly one BranchEnvironment should be marked as default (typically master).
	// +optional
	Default bool `json:"default,omitempty"`

	// Services to deploy in this version.
	Services []ServiceSpec `json:"services"`
}

// ServiceDeployStatus tracks a single service's deployment state within the branch.
type ServiceDeployStatus struct {
	Name       string `json:"name"`
	Deployment string `json:"deployment"`
	Ready      bool   `json:"ready"`
}

// BranchEnvironmentStatus defines the observed state of BranchEnvironment.
type BranchEnvironmentStatus struct {
	// Phase is the high-level summary: Pending, Running, Failed.
	// +kubebuilder:validation:Enum=Pending;Running;Failed
	Phase string `json:"phase,omitempty"`

	// Number of services actively deployed for this branch.
	ActiveServices int `json:"activeServices,omitempty"`

	// Standard conditions for granular status reporting.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Per-service deployment status.
	// +optional
	Services []ServiceDeployStatus `json:"services,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Default",type=boolean,JSONPath=`.spec.default`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Services",type=integer,JSONPath=`.status.activeServices`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// BranchEnvironment is the Schema for the branchenvironments API.
// Each CR represents one version of the environment (e.g. master, dev1).
// All versions are equal; routing is based on x-version header.
type BranchEnvironment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BranchEnvironmentSpec   `json:"spec,omitempty"`
	Status BranchEnvironmentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BranchEnvironmentList contains a list of BranchEnvironment.
type BranchEnvironmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BranchEnvironment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BranchEnvironment{}, &BranchEnvironmentList{})
}
