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

package sandbox_manager

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

func managerTagFixture(name, id string, created int64, phase v1alpha1.SandboxTemplateBuildPhase, tags string) *v1alpha1.SandboxTemplate {
	v := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "builds", Name: id, UID: types.UID(id + "-uid"), CreationTimestamp: metav1.NewTime(time.Unix(created, 0)),
			Labels: map[string]string{v1alpha1.LabelTemplateName: name},
		},
		Spec:   v1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "business", Image: "busybox:1.37"}}}}},
		Status: v1alpha1.SandboxTemplateStatus{Phase: phase},
	}
	if tags != "" {
		v.Annotations = map[string]string{sandboxtemplate.TemplateTagsAnnotation: tags}
	}
	return v
}

func TestManagerTemplateTagViews(t *testing.T) {
	readyAt100 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	readyAt200 := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	readyAt300 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	for _, tt := range []struct {
		name   string
		tag    string
		want   any
		assert func(t *testing.T, m *SandboxManager, want any)
	}{
		{
			name: "entries cover non-deleting Builds ready or not",
			want: []infra.TemplateTagEntry{
				{Tag: "shared", BuildID: "st-b", AssignedAt: readyAt200},
				{Tag: "v1", BuildID: "st-a", AssignedAt: readyAt100},
				{Tag: "v1", BuildID: "st-c", AssignedAt: readyAt300},
				{Tag: "v2", BuildID: "st-b", AssignedAt: readyAt200},
			},
			assert: func(t *testing.T, m *SandboxManager, want any) {
				entries, err := m.ListTemplateTags(t.Context(), "builds", "app")
				require.NoError(t, err)
				assert.Equal(t, want, entries)
			},
		},
		{
			name: "groups are ready scoped with latest assignments",
			want: []infra.TemplateTagGroup{
				{Tag: "shared", Assignments: []infra.TemplateTagAssignment{
					{AssignmentID: templateTagAssignmentID("st-b-uid", "shared"), BuildID: "st-b", AssignedAt: readyAt200, BuildCreatedAt: time.Unix(200, 0)},
				}},
				{Tag: "v1", Assignments: []infra.TemplateTagAssignment{
					{AssignmentID: templateTagAssignmentID("st-a-uid", "v1"), BuildID: "st-a", AssignedAt: readyAt100, BuildCreatedAt: time.Unix(100, 0)},
				}},
				{Tag: "v2", Assignments: []infra.TemplateTagAssignment{
					{AssignmentID: templateTagAssignmentID("st-b-uid", "v2"), BuildID: "st-b", AssignedAt: readyAt200, BuildCreatedAt: time.Unix(200, 0)},
				}},
			},
			assert: func(t *testing.T, m *SandboxManager, want any) {
				groups, err := m.ListTemplateTagGroups(t.Context(), "builds", "app")
				require.NoError(t, err)
				assert.Equal(t, want, groups)
			},
		},
		{name: "count", want: 3, assert: func(t *testing.T, m *SandboxManager, want any) {
			total, err := m.CountTemplateTags(t.Context(), "builds", "app")
			require.NoError(t, err)
			assert.Equal(t, want, total)
		}},
		{name: "exists ready scoped", tag: "v1", want: true, assert: func(t *testing.T, m *SandboxManager, want any) {
			exists, err := m.TemplateTagExists(t.Context(), "builds", "app", "v1")
			require.NoError(t, err)
			assert.Equal(t, want, exists)
			exists, err = m.TemplateTagExists(t.Context(), "builds", "app", "missing")
			require.NoError(t, err)
			assert.False(t, exists)
		}},
		{name: "assignments latest first", tag: "v1", want: []infra.TemplateTagAssignment{
			{AssignmentID: templateTagAssignmentID("st-a-uid", "v1"), BuildID: "st-a", AssignedAt: readyAt100, BuildCreatedAt: time.Unix(100, 0)},
		}, assert: func(t *testing.T, m *SandboxManager, want any) {
			assignments, err := m.ListTemplateTagAssignments(t.Context(), "builds", "app", "v1")
			require.NoError(t, err)
			assert.Equal(t, want, assignments)
			assignments, err = m.ListTemplateTagAssignments(t.Context(), "builds", "app", "missing")
			require.NoError(t, err)
			assert.Empty(t, assignments)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			versions := []*v1alpha1.SandboxTemplate{
				managerTagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z"}`),
				managerTagFixture("app", "st-b", 200, v1alpha1.SandboxTemplatePhaseReady, `{"v2":"2026-12-08T11:00:00Z","shared":"2026-12-08T11:00:00Z"}`),
				managerTagFixture("app", "st-c", 300, v1alpha1.SandboxTemplatePhasePending, `{"v1":"2026-12-08T12:00:00Z"}`),
			}
			for _, v := range versions {
				require.NoError(t, c.Create(t.Context(), v))
				require.NoError(t, c.Status().Update(t.Context(), v))
			}
			tt.assert(t, m, tt.want)
		})
	}
	t.Run("missing template", func(t *testing.T) {
		m, _ := setupTestManager(t)
		for _, err := range []error{
			func() error { _, err := m.ListTemplateTags(t.Context(), "builds", "app"); return err }(),
			func() error { _, err := m.ListTemplateTagGroups(t.Context(), "builds", "app"); return err }(),
			func() error { _, err := m.CountTemplateTags(t.Context(), "builds", "app"); return err }(),
			func() error { _, err := m.TemplateTagExists(t.Context(), "builds", "app", "v1"); return err }(),
			func() error { _, err := m.ListTemplateTagAssignments(t.Context(), "builds", "app", "v1"); return err }(),
			func() error { return m.RemoveTemplateTags(t.Context(), "builds", "app", []string{"v1"}) }(),
		} {
			assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
		}
	})
}

func TestManagerAssignAndRemoveTemplateTags(t *testing.T) {
	t.Run("assign targets the tag's ready holder", func(t *testing.T) {
		m, c := setupTestManager(t)
		a := managerTagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z"}`)
		b := managerTagFixture("app", "st-b", 200, v1alpha1.SandboxTemplatePhaseReady, `{"v2":"2026-12-08T11:00:00Z"}`)
		for _, v := range []*v1alpha1.SandboxTemplate{a, b} {
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
		}
		build, err := m.AssignTemplateTags(t.Context(), "builds", "app", "v2", []string{"v2", "prod"})
		require.NoError(t, err)
		assert.Equal(t, "st-b", build.BuildID)
		assert.Equal(t, time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC), build.Tags["v2"], "a held tag keeps its assignment time")
		assert.WithinDuration(t, time.Now(), build.Tags["prod"], time.Minute)

		entries, err := m.ListTemplateTags(t.Context(), "builds", "app")
		require.NoError(t, err)
		assert.Len(t, entries, 3, "v1 and prod on st-b, v2 on st-b")
	})
	t.Run("assign without a tag targets the latest ready Build", func(t *testing.T) {
		m, c := setupTestManager(t)
		a := managerTagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, "")
		b := managerTagFixture("app", "st-b", 200, v1alpha1.SandboxTemplatePhaseReady, "")
		for _, v := range []*v1alpha1.SandboxTemplate{a, b} {
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
		}
		build, err := m.AssignTemplateTags(t.Context(), "builds", "app", "", []string{"prod"})
		require.NoError(t, err)
		assert.Equal(t, "st-b", build.BuildID)
	})
	t.Run("assign rejects empty tags and unresolvable targets", func(t *testing.T) {
		m, c := setupTestManager(t)
		a := managerTagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhasePending, `{"v1":"2026-12-08T10:00:00Z"}`)
		require.NoError(t, c.Create(t.Context(), a))
		require.NoError(t, c.Status().Update(t.Context(), a))
		_, err := m.AssignTemplateTags(t.Context(), "builds", "app", "", nil)
		assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
		_, err = m.AssignTemplateTags(t.Context(), "builds", "app", "v1", []string{"prod"})
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err), "a tag held only by a Draft never resolves")
	})
	t.Run("remove deletes the tag from every holder", func(t *testing.T) {
		m, c := setupTestManager(t)
		a := managerTagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z","v2":"2026-12-08T11:00:00Z"}`)
		b := managerTagFixture("app", "st-b", 200, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T12:00:00Z"}`)
		for _, v := range []*v1alpha1.SandboxTemplate{a, b} {
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
		}
		require.NoError(t, m.RemoveTemplateTags(t.Context(), "builds", "app", []string{"v1"}))
		entries, err := m.ListTemplateTags(t.Context(), "builds", "app")
		require.NoError(t, err)
		assert.Equal(t, []infra.TemplateTagEntry{{Tag: "v2", BuildID: "st-a", AssignedAt: time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)}}, entries)
		assert.NoError(t, m.RemoveTemplateTags(t.Context(), "builds", "app", []string{"v1"}), "removal is idempotent")
		err = m.RemoveTemplateTags(t.Context(), "builds", "app", nil)
		assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	})
}

func TestManagerGetCatalogTemplateByTag(t *testing.T) {
	m, c := setupTestManager(t)
	a := managerTagFixture("app", "st-a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z"}`)
	b := managerTagFixture("app", "st-b", 200, v1alpha1.SandboxTemplatePhaseReady, "")
	for _, v := range []*v1alpha1.SandboxTemplate{a, b} {
		require.NoError(t, c.Create(t.Context(), v))
		require.NoError(t, c.Status().Update(t.Context(), v))
	}
	entry, err := m.GetCatalogTemplate(t.Context(), "pools", "builds", "app", "v1")
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, "st-a", entry.Build.BuildID)
	assert.Equal(t, 2, entry.BuildCount)

	entry, err = m.GetCatalogTemplate(t.Context(), "pools", "builds", "app", "missing")
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	assert.Nil(t, entry)
}
