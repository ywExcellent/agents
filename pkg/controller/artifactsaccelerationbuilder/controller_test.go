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

package artifactsaccelerationbuilder

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/openkruise/agents/api/v1alpha1"
)

const testImage = "registry.example.test/business:v1"

func newBuilderClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&api.ArtifactsAccelerationBuilder{}).
		WithIndex(&api.ArtifactsAccelerationBuilder{}, IndexImage, func(obj client.Object) []string { return []string{obj.(*api.ArtifactsAccelerationBuilder).Spec.Image} }).Build()
}

func TestBuilderWithoutProvider(t *testing.T) {
	builder := &api.ArtifactsAccelerationBuilder{ObjectMeta: metav1.ObjectMeta{Name: "builder", UID: "builder-uid", Generation: 1}, Spec: api.ArtifactsAccelerationBuilderSpec{Image: testImage}}
	c := newBuilderClient(t, builder)
	r := &Reconciler{Client: c}
	for i := 0; i < 2; i++ {
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(builder)})
		require.NoError(t, err)
	}
	got := &api.ArtifactsAccelerationBuilder{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(builder), got))
	require.Equal(t, api.ArtifactsAccelerationBuilderPending, got.Status.Phase)
	condition := meta.FindStatusCondition(got.Status.Conditions, "Ready")
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, "ProviderNotConfigured", condition.Reason)
	require.Empty(t, got.Annotations)
}

func TestBuilderProviderOutcomes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		phase   api.ArtifactsAccelerationBuilderPhase
		err     error
		failed  bool
		requeue bool
	}{
		{name: "ready", phase: api.ArtifactsAccelerationBuilderReady},
		{name: "creating", phase: api.ArtifactsAccelerationBuilderCreating, requeue: true},
		{name: "terminal failure", phase: api.ArtifactsAccelerationBuilderFailed, err: errors.New("provider rejected image")},
		{name: "retryable failure", phase: api.ArtifactsAccelerationBuilderCreating, err: errors.New("provider unavailable"), failed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			builder := &api.ArtifactsAccelerationBuilder{ObjectMeta: metav1.ObjectMeta{Name: "builder", UID: "builder-uid", Generation: 1}, Spec: api.ArtifactsAccelerationBuilderSpec{Image: testImage}}
			c := newBuilderClient(t, builder)
			calls := 0
			r := &Reconciler{Client: c, Options: Options{Provision: func(ctx context.Context, input *api.ArtifactsAccelerationBuilder) (api.ArtifactsAccelerationBuilderPhase, error) {
				calls++
				got := &api.ArtifactsAccelerationBuilder{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(input), got))
				require.Equal(t, api.ArtifactsAccelerationBuilderCreating, got.Status.Phase)
				return tt.phase, tt.err
			}}}
			result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(builder)})
			require.Equal(t, tt.failed, err != nil)
			require.Equal(t, tt.requeue, result.RequeueAfter > 0)
			got := &api.ArtifactsAccelerationBuilder{}
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(builder), got))
			require.Equal(t, tt.phase, got.Status.Phase)
			if tt.failed {
				require.ErrorIs(t, err, tt.err)
				require.ErrorContains(t, err, testImage)
			}
			if tt.phase == api.ArtifactsAccelerationBuilderReady || tt.phase == api.ArtifactsAccelerationBuilderFailed {
				result, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(builder)})
				require.NoError(t, err)
				require.Equal(t, ctrl.Result{}, result)
				require.Equal(t, 1, calls, "terminal builders must not provision again")
			}
		})
	}
}
