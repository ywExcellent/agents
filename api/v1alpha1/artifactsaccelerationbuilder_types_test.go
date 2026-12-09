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

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

func TestArtifactsAccelerationBuilderCRDSchema(t *testing.T) {
	data, err := os.ReadFile("../../config/crd/bases/agents.kruise.io_artifactsaccelerationbuilders.yaml")
	require.NoError(t, err)
	var external apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.UnmarshalStrict(data, &external))
	require.Equal(t, apiextensionsv1.ClusterScoped, external.Spec.Scope)
	require.Equal(t, GroupVersion.Group, external.Spec.Group)
	require.Equal(t, "ArtifactsAccelerationBuilder", external.Spec.Names.Kind)
	require.Equal(t, "artifactsaccelerationbuilders", external.Spec.Names.Plural)
	require.NotNil(t, external.Spec.Versions[0].Subresources.Status)
	var crd apiextensions.CustomResourceDefinition
	require.NoError(t, apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&external, &crd, nil))
	crd.Status.StoredVersions = []string{"v1alpha1"}
	require.Empty(t, crdvalidation.ValidateCustomResourceDefinition(context.Background(), &crd))
	root := crd.Spec.Validation.OpenAPIV3Schema
	spec := root.Properties["spec"]
	require.Equal(t, []string{"image"}, spec.Required)
	for _, name := range []string{"securityGroupID", "vSwitchID", "imageCacheID"} {
		require.NotContains(t, spec.Properties, name)
		require.NotContains(t, root.Properties["status"].Properties, name)
	}
	structural, err := schema.NewStructural(root)
	require.NoError(t, err)
	validator := cel.NewValidator(structural, false, celconfig.PerCallLimit)
	for _, tt := range []struct {
		name     string
		image    string
		previous string
		valid    bool
	}{
		{name: "tag accepted", image: "registry.example.test/runtime:v1", valid: true},
		{name: "digest accepted", image: "registry.example.test/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", valid: true},
		{name: "metadata update", image: "registry.example.test/runtime:v1", previous: "registry.example.test/runtime:v1", valid: true},
		{name: "image immutable", image: "registry.example.test/runtime:v2", previous: "registry.example.test/runtime:v1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			obj := map[string]interface{}{"spec": map[string]interface{}{"image": tt.image}}
			var previous interface{}
			if tt.previous != "" {
				previous = map[string]interface{}{"spec": map[string]interface{}{"image": tt.previous}}
			}
			errs, _ := validator.Validate(context.Background(), field.NewPath("builder"), structural, obj, previous, celconfig.RuntimeCELCostBudget)
			require.Equal(t, tt.valid, len(errs) == 0, "%v", errs)
		})
	}
}

func TestArtifactsAccelerationBuilderSchemeAndDeepCopy(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, AddToScheme(scheme))
	obj, err := scheme.New(ArtifactsAccelerationBuilderControllerKind)
	require.NoError(t, err)
	require.IsType(t, &ArtifactsAccelerationBuilder{}, obj)
	builder := &ArtifactsAccelerationBuilder{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"provider.example.test/state": "original"}}, Spec: ArtifactsAccelerationBuilderSpec{Image: "original:v1"}, Status: ArtifactsAccelerationBuilderStatus{Conditions: []metav1.Condition{{Type: "Ready", Message: "original"}}}}
	copy := builder.DeepCopy()
	copy.Annotations["provider.example.test/state"] = "changed"
	copy.Spec.Image = "changed:v1"
	copy.Status.Conditions[0].Message = "changed"
	require.Equal(t, "original", builder.Annotations["provider.example.test/state"])
	require.Equal(t, "original:v1", builder.Spec.Image)
	require.Equal(t, "original", builder.Status.Conditions[0].Message)
}
