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

package sandboxcr

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

func tagFixture(name, id string, created int64, phase v1alpha1.SandboxTemplateBuildPhase, tags string) *v1alpha1.SandboxTemplate {
	v := readyBuildVersion()
	v.Name = id
	v.UID = types.UID(id + "-uid")
	v.CreationTimestamp = metav1.NewTime(time.Unix(created, 0))
	v.Labels[v1alpha1.LabelTemplateName] = name
	v.Status.Phase = phase
	if tags != "" {
		v.Annotations = map[string]string{sandboxtemplate.TemplateTagsAnnotation: tags}
	}
	return v
}

func TestResolveTemplateBuildByTag(t *testing.T) {
	t.Run("latest ready holder", func(t *testing.T) {
		i, c := NewTestInfra(t)
		fixtures := []*v1alpha1.SandboxTemplate{
			tagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z"}`),
			tagFixture("app", "st-b", 200, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T11:00:00Z","v2":"2026-12-08T12:00:00Z"}`),
			tagFixture("app", "st-c", 300, v1alpha1.SandboxTemplatePhasePending, `{"v1":"2026-12-08T13:00:00Z"}`),
			tagFixture("other", "st-d", 400, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T14:00:00Z"}`),
		}
		for _, v := range fixtures {
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
		}
		build, err := i.ResolveTemplateBuild(t.Context(), infra.ResolveTemplateBuildOptions{Namespace: "default", Name: "app", Tag: "v1"})
		require.NoError(t, err)
		require.NotNil(t, build)
		assert.Equal(t, "st-b", build.BuildID, "the latest-created Ready holder wins even when a newer holder is not Ready")
		assert.Equal(t, map[string]time.Time{
			"v1": time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC),
			"v2": time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		}, build.Tags)

		build, err = i.ResolveTemplateBuild(t.Context(), infra.ResolveTemplateBuildOptions{Namespace: "default", Name: "app", Tag: "v2"})
		require.NoError(t, err)
		require.NotNil(t, build)
		assert.Equal(t, "st-b", build.BuildID)

		_, err = i.ResolveTemplateBuild(t.Context(), infra.ResolveTemplateBuildOptions{Namespace: "default", Name: "app", Tag: "missing"})
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	})
}

func TestCreateTemplateBuildWritesTagAnnotation(t *testing.T) {
	i, c := NewTestInfra(t)
	opts := infra.CreateTemplateBuildOptions{
		Namespace: "default", Name: "app", BuildID: "st-01234567890123456789", CPUCount: 1, MemoryMB: 256,
		Runtimes: []string{"agent-runtime"}, Tags: []string{"v1", "latest"},
	}
	build, err := i.CreateTemplateBuild(t.Context(), opts)
	require.NoError(t, err)
	assert.Len(t, build.Tags, 2)
	v := &v1alpha1.SandboxTemplate{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: opts.BuildID}, v))
	decoded := sandboxtemplate.TemplateTags(v)
	require.Len(t, decoded, 2)
	assignedAt, held := decoded["v1"]
	require.True(t, held)
	assert.WithinDuration(t, time.Now(), assignedAt, time.Minute)
	assert.Equal(t, assignedAt, decoded["latest"], "one reservation stamps every tag with the same time")
}

func TestAssignTemplateBuildTags(t *testing.T) {
	t.Run("merge keeps held assignment time", func(t *testing.T) {
		i, c := NewTestInfra(t)
		v := tagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z"}`)
		require.NoError(t, c.Create(t.Context(), v))
		require.NoError(t, c.Status().Update(t.Context(), v))
		build, err := i.AssignTemplateBuildTags(t.Context(), infra.AssignTemplateBuildTagsOptions{
			Namespace: "default", Name: "app", BuildID: "st-a", Tags: []string{"v1", "prod"},
		})
		require.NoError(t, err)
		assert.Equal(t, map[string]time.Time{
			"v1":   time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC),
			"prod": build.Tags["prod"],
		}, build.Tags)
		assert.WithinDuration(t, time.Now(), build.Tags["prod"], time.Minute)
		updated := &v1alpha1.SandboxTemplate{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "st-a"}, updated))
		assert.Equal(t, build.Tags, sandboxtemplate.TemplateTags(updated))
	})
	t.Run("no tags", func(t *testing.T) {
		i, _ := NewTestInfra(t)
		_, err := i.AssignTemplateBuildTags(t.Context(), infra.AssignTemplateBuildTagsOptions{Namespace: "default", Name: "app", BuildID: "st-a"})
		assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	})
	t.Run("absent build", func(t *testing.T) {
		i, _ := NewTestInfra(t)
		_, err := i.AssignTemplateBuildTags(t.Context(), infra.AssignTemplateBuildTagsOptions{
			Namespace: "default", Name: "app", BuildID: "st-missing", Tags: []string{"v1"},
		})
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	})
	t.Run("wrong name and deleting", func(t *testing.T) {
		i, c := NewTestInfra(t)
		v := tagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, "")
		require.NoError(t, c.Create(t.Context(), v))
		require.NoError(t, c.Status().Update(t.Context(), v))
		_, err := i.AssignTemplateBuildTags(t.Context(), infra.AssignTemplateBuildTagsOptions{
			Namespace: "default", Name: "other", BuildID: "st-a", Tags: []string{"v1"},
		})
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))

		v2 := tagFixture("app", "st-b", 200, v1alpha1.SandboxTemplatePhaseReady, "")
		v2.Finalizers = []string{"keep"}
		require.NoError(t, c.Create(t.Context(), v2))
		require.NoError(t, c.Status().Update(t.Context(), v2))
		require.NoError(t, c.Delete(t.Context(), v2))
		_, err = i.AssignTemplateBuildTags(t.Context(), infra.AssignTemplateBuildTagsOptions{
			Namespace: "default", Name: "app", BuildID: "st-b", Tags: []string{"v1"},
		})
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	})
}

func TestRemoveTemplateBuildTags(t *testing.T) {
	i, c := NewTestInfra(t)
	a := tagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z","v2":"2026-12-08T11:00:00Z"}`)
	b := tagFixture("app", "st-b", 200, v1alpha1.SandboxTemplatePhasePending, `{"v1":"2026-12-08T12:00:00Z"}`)
	deleting := tagFixture("app", "st-c", 300, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T13:00:00Z"}`)
	deleting.Finalizers = []string{"keep"}
	for _, v := range []*v1alpha1.SandboxTemplate{a, b, deleting} {
		require.NoError(t, c.Create(t.Context(), v))
		require.NoError(t, c.Status().Update(t.Context(), v))
	}
	require.NoError(t, c.Delete(t.Context(), deleting))
	err := i.RemoveTemplateBuildTags(t.Context(), infra.RemoveTemplateBuildTagsOptions{Namespace: "default", Name: "app", Tags: []string{"v1"}})
	require.NoError(t, err)

	stillHeld := func(id string) map[string]time.Time {
		v := &v1alpha1.SandboxTemplate{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: id}, v))
		return sandboxtemplate.TemplateTags(v)
	}
	assert.Equal(t, map[string]time.Time{"v2": time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)}, stillHeld("st-a"), "unrelated tags survive")
	assert.Empty(t, stillHeld("st-b"), "an emptied annotation is removed")
	assert.Equal(t, map[string]time.Time{"v1": time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)}, stillHeld("st-c"), "deleting Builds are left alone")

	err = i.RemoveTemplateBuildTags(t.Context(), infra.RemoveTemplateBuildTagsOptions{Namespace: "default", Name: "app", Tags: []string{"v1"}})
	require.NoError(t, err, "removal is idempotent")

	err = i.RemoveTemplateBuildTags(t.Context(), infra.RemoveTemplateBuildTagsOptions{Namespace: "default", Name: "app"})
	assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	for _, name := range []string{"", "missing"} {
		err := i.RemoveTemplateBuildTags(t.Context(), infra.RemoveTemplateBuildTagsOptions{Namespace: "default", Name: name, Tags: []string{"v2"}})
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	}
	assert.Contains(t, stillHeld("st-a"), "v2")
}

func TestTemplateTagMutationFromStaleCache(t *testing.T) {
	const annotation = `{"v1":"2026-12-08T10:00:00Z"}`
	for _, assign := range []bool{false, true} {
		name := "remove"
		if assign {
			name = "assign"
		}
		t.Run(name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := tagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, "")
			if assign {
				v.Annotations = map[string]string{sandboxtemplate.TemplateTagsAnnotation: annotation}
			}
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
			stale := v.DeepCopy()
			if assign {
				delete(v.Annotations, sandboxtemplate.TemplateTagsAnnotation)
			} else {
				v.Annotations = map[string]string{sandboxtemplate.TemplateTagsAnnotation: annotation}
			}
			require.NoError(t, c.Update(t.Context(), v))
			reads := 0
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					if reads == 1 {
						*obj.(*v1alpha1.SandboxTemplate) = *stale.DeepCopy()
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})}
			if assign {
				_, err := i.AssignTemplateBuildTags(t.Context(), infra.AssignTemplateBuildTagsOptions{Namespace: v.Namespace, Name: "app", BuildID: v.Name, Tags: []string{"v1"}})
				require.NoError(t, err)
			} else {
				require.NoError(t, i.RemoveTemplateBuildTags(t.Context(), infra.RemoveTemplateBuildTagsOptions{Namespace: v.Namespace, Name: "app", Tags: []string{"v1"}}))
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
			_, held := sandboxtemplate.TemplateTags(v)["v1"]
			assert.Equal(t, assign, held)
			assert.GreaterOrEqual(t, reads, 2)
		})
	}
}
