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

type ImageAccelerationBuilderPhase string

const (
	ImageAccelerationBuilderPending  ImageAccelerationBuilderPhase = "Pending"
	ImageAccelerationBuilderCreating ImageAccelerationBuilderPhase = "Creating"
	ImageAccelerationBuilderReady    ImageAccelerationBuilderPhase = "Ready"
	ImageAccelerationBuilderFailed   ImageAccelerationBuilderPhase = "Failed"
)

// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="image acceleration builder spec is immutable"
type ImageAccelerationBuilderSpec struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	Image string `json:"image"`
}

type ImageAccelerationBuilderStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +kubebuilder:validation:Enum=Pending;Creating;Ready;Failed
	// +optional
	Phase ImageAccelerationBuilderPhase `json:"phase,omitempty"`
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +genclient
// +genclient:nonNamespaced
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=imageaccelerationbuilders,scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=".spec.image"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
type ImageAccelerationBuilder struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ImageAccelerationBuilderSpec `json:"spec"`
	// +optional
	Status ImageAccelerationBuilderStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ImageAccelerationBuilderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ImageAccelerationBuilder `json:"items"`
}

var ImageAccelerationBuilderControllerKind = GroupVersion.WithKind("ImageAccelerationBuilder")

func init() {
	SchemeBuilder.Register(&ImageAccelerationBuilder{}, &ImageAccelerationBuilderList{})
}
