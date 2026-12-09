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

package sandboxtemplate

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/artifactsaccelerationbuilder"
)

func TestCommunityTemplateArtifactsAcceleration(t *testing.T) {
	version := modelFixtures()
	version.Spec.Template.Spec.Containers[0].Image = "business:v1"
	version.Spec.ArtifactsAcceleration = &api.ArtifactsAccelerationStrategy{Enable: true}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, api.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(version).
		WithStatusSubresource(&api.SandboxTemplate{}, &api.Sandbox{}, &corev1.Pod{}, &api.Checkpoint{}, &api.ArtifactsAccelerationBuilder{}).
		WithIndex(&api.ArtifactsAccelerationBuilder{}, artifactsaccelerationbuilder.IndexImage, func(obj client.Object) []string { return []string{obj.(*api.ArtifactsAccelerationBuilder).Spec.Image} }).Build()
	r := &Reconciler{Client: c, Options: Options{Timeout: time.Minute, ArtifactsAcceleration: func(ctx context.Context, input *api.SandboxTemplate) error {
		return requestArtifactsAcceleration(ctx, c, c, input, nil)
	}}, Recorder: record.NewFakeRecorder(64)}
	_, err := r.ReconcileVersion(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(version)})
	require.NoError(t, err)
	got := &api.SandboxTemplate{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(version), got))
	require.Equal(t, api.SandboxTemplatePhaseReady, got.Status.Phase)
	builders := &api.ArtifactsAccelerationBuilderList{}
	require.NoError(t, c.List(context.Background(), builders))
	require.Len(t, builders.Items, 1)
	builder := &builders.Items[0]
	require.Equal(t, "business:v1", builder.Spec.Image)
	require.Empty(t, builder.Annotations)
	require.Empty(t, builder.Namespace)
	require.Empty(t, builder.OwnerReferences)
	builderController := &artifactsaccelerationbuilder.Reconciler{Client: c}
	_, err = builderController.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(builder)})
	require.NoError(t, err)
	pending := &api.ArtifactsAccelerationBuilder{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(builder), pending))
	require.Equal(t, api.ArtifactsAccelerationBuilderPending, pending.Status.Phase)
}
