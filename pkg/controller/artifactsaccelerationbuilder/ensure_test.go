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
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/openkruise/agents/api/v1alpha1"
)

func TestEnsureBuilder(t *testing.T) {
	for _, tt := range []struct {
		name      string
		image     string
		phase     api.ArtifactsAccelerationBuilderPhase
		created   bool
		noPrepare bool
	}{
		{name: "new image", created: true},
		{name: "no provider metadata", created: true, noPrepare: true},
		{name: "existing Ready", image: testImage, phase: api.ArtifactsAccelerationBuilderReady},
		{name: "existing Creating", image: testImage, phase: api.ArtifactsAccelerationBuilderCreating},
		{name: "existing Failed", image: testImage, phase: api.ArtifactsAccelerationBuilderFailed},
		{name: "different image", image: "other:v1", created: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			if tt.image != "" {
				objects = append(objects, &api.ArtifactsAccelerationBuilder{ObjectMeta: metav1.ObjectMeta{Name: "existing"}, Spec: api.ArtifactsAccelerationBuilderSpec{Image: tt.image}, Status: api.ArtifactsAccelerationBuilderStatus{Phase: tt.phase}})
			}
			c := newBuilderClient(t, objects...)
			prepares := 0
			var prepare func(context.Context, *api.ArtifactsAccelerationBuilder) error
			if !tt.noPrepare {
				prepare = func(_ context.Context, builder *api.ArtifactsAccelerationBuilder) error {
					prepares++
					builder.Annotations = map[string]string{"provider.example.test/config": "fixed"}
					return nil
				}
			}
			err := EnsureBuilder(t.Context(), c, c, testImage, prepare)
			require.NoError(t, err)
			if tt.created {
				builder := &api.ArtifactsAccelerationBuilder{}
				require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: builderName(testImage)}, builder))
				require.Equal(t, testImage, builder.Spec.Image)
				if tt.noPrepare {
					require.Zero(t, prepares)
					require.Empty(t, builder.Annotations)
				} else {
					require.Equal(t, 1, prepares)
					require.Equal(t, "fixed", builder.Annotations["provider.example.test/config"])
				}
				require.Empty(t, builder.Namespace)
				require.Empty(t, builder.OwnerReferences)
				require.Empty(t, builder.Finalizers)
			} else {
				require.Zero(t, prepares)
			}
		})
	}
}

func TestEnsureBuilderStaleInformer(t *testing.T) {
	reader := newBuilderClient(t)
	existing := &api.ArtifactsAccelerationBuilder{ObjectMeta: metav1.ObjectMeta{Name: builderName(testImage)}, Spec: api.ArtifactsAccelerationBuilderSpec{Image: testImage}}
	writer := newBuilderClient(t, existing)
	require.NoError(t, EnsureBuilder(context.Background(), reader, writer, testImage, nil))
	list := &api.ArtifactsAccelerationBuilderList{}
	require.NoError(t, writer.List(context.Background(), list))
	require.Len(t, list.Items, 1)
}

func TestEnsureBuilderErrors(t *testing.T) {
	failure := errors.New("injected builder error")
	for _, tt := range []struct {
		name    string
		funcs   interceptor.Funcs
		prepare bool
	}{
		{name: "informer read", funcs: interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return failure }}},
		{name: "creation", funcs: interceptor.Funcs{Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return failure }}},
		{name: "metadata preparation", prepare: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := newBuilderClient(t)
			c := interceptor.NewClient(base, tt.funcs)
			var prepare func(context.Context, *api.ArtifactsAccelerationBuilder) error
			if tt.prepare {
				prepare = func(context.Context, *api.ArtifactsAccelerationBuilder) error { return failure }
			}
			require.ErrorIs(t, EnsureBuilder(context.Background(), c, c, testImage, prepare), failure)
			list := &api.ArtifactsAccelerationBuilderList{}
			require.NoError(t, base.List(context.Background(), list))
			require.Empty(t, list.Items)
		})
	}
}

func TestEnsureBuilderConcurrent(t *testing.T) {
	reader := newBuilderClient(t)
	writer := newBuilderClient(t)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < cap(errs); i++ {
		wg.Go(func() { errs <- EnsureBuilder(context.Background(), reader, writer, testImage, nil) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	list := &api.ArtifactsAccelerationBuilderList{}
	require.NoError(t, writer.List(context.Background(), list))
	require.Len(t, list.Items, 1)
}
