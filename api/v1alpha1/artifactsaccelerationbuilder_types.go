/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

type ArtifactsAccelerationBuilderPhase string

const (
	ArtifactsAccelerationBuilderPending  ArtifactsAccelerationBuilderPhase = "Pending"
	ArtifactsAccelerationBuilderCreating ArtifactsAccelerationBuilderPhase = "Creating"
	ArtifactsAccelerationBuilderReady    ArtifactsAccelerationBuilderPhase = "Ready"
	ArtifactsAccelerationBuilderFailed   ArtifactsAccelerationBuilderPhase = "Failed"
)

// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="artifacts acceleration builder spec is immutable"
type ArtifactsAccelerationBuilderSpec struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Image string `json:"image"`
}

type ArtifactsAccelerationBuilderStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +kubebuilder:validation:Enum=Pending;Creating;Ready;Failed
	// +optional
	Phase ArtifactsAccelerationBuilderPhase `json:"phase,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=artifactsaccelerationbuilders,scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=".spec.image"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
type ArtifactsAccelerationBuilder struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ArtifactsAccelerationBuilderSpec `json:"spec"`
	// +optional
	Status ArtifactsAccelerationBuilderStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ArtifactsAccelerationBuilderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ArtifactsAccelerationBuilder `json:"items"`
}

var ArtifactsAccelerationBuilderControllerKind = GroupVersion.WithKind("ArtifactsAccelerationBuilder")

func init() {
	SchemeBuilder.Register(&ArtifactsAccelerationBuilder{}, &ArtifactsAccelerationBuilderList{})
}
