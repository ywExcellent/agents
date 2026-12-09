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

package e2b

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
)

func withTagAnnotation(tags string, conditions ...metav1.Condition) func(*v1alpha1.SandboxTemplate) {
	return func(v *v1alpha1.SandboxTemplate) {
		v.Annotations = map[string]string{sandboxtemplate.TemplateTagsAnnotation: tags}
		if len(conditions) > 0 {
			v.Status.Conditions = conditions
		}
	}
}

func TestTemplateTagReadRoutes(t *testing.T) {
	finished := metav1.NewTime(time.Unix(150, 0))
	buildReady := metav1.Condition{Type: v1alpha1.SandboxTemplateConditionBuildReady, Status: metav1.ConditionTrue, LastTransitionTime: finished}

	t.Run("views", func(t *testing.T) {
		sc, c, cleanup := Setup(t)
		defer cleanup()
		newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`))
		newCatalogFixture(t, c, "sandbox-system", "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhasePending, 200, withTagAnnotation(`{"v1":"2026-12-08T12:00:00Z"}`))
		newCatalogFixture(t, c, "sandbox-system", "app", "st-22222222222222222222", v1alpha1.SandboxTemplatePhaseReady, 300, withTagAnnotation(`{"prod":"2026-12-08T13:00:00Z"}`, buildReady))

		resp, err := sc.ListTemplateTags(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require.Nil(t, err)
		require.Equal(t, http.StatusOK, resp.Code)
		require.Len(t, resp.Body, 3, "the listing covers Builds ready or not")
		assert.Equal(t, models.TemplateTag{Tag: "prod", BuildID: "st-22222222222222222222", CreatedAt: time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)}, resp.Body[0])
		assert.Equal(t, models.TemplateTag{Tag: "v1", BuildID: "st-00000000000000000000", CreatedAt: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}, resp.Body[1])
		assert.Equal(t, models.TemplateTag{Tag: "v1", BuildID: "st-11111111111111111111", CreatedAt: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}, resp.Body[2])

		groups, err := sc.ListTemplateTagGroups(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require.Nil(t, err)
		require.Equal(t, http.StatusOK, groups.Code)
		require.Len(t, groups.Body.Tags, 2, "groups are ready scoped")
		assert.Equal(t, "prod", groups.Body.Tags[0].Tag)
		require.Len(t, groups.Body.Tags[0].Assignments, 1)
		assignment := groups.Body.Tags[0].Assignments[0]
		assert.Equal(t, "st-22222222222222222222", assignment.BuildID)
		assert.Equal(t, time.Unix(300, 0), assignment.BuildCreatedAt)
		require.NotNil(t, assignment.BuildFinishedAt)
		assert.Equal(t, time.Unix(150, 0), *assignment.BuildFinishedAt)
		assert.False(t, groups.Body.Tags[0].HasMore)
		assert.Nil(t, groups.Body.NextCursor)
		assert.Equal(t, "v1", groups.Body.Tags[1].Tag)

		count, err := sc.CountTemplateTags(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require.Nil(t, err)
		assert.Equal(t, 2, count.Body.Total)

		exists, err := sc.TemplateTagExists(NewRequest(t, map[string]string{"tag": "v1"}, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require.Nil(t, err)
		assert.True(t, exists.Body.Exists)
		assert.Equal(t, "v1", exists.Body.NormalizedTag)
		exists, err = sc.TemplateTagExists(NewRequest(t, map[string]string{"tag": "missing"}, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require.Nil(t, err)
		assert.False(t, exists.Body.Exists)

		assignments, err := sc.ListTemplateTagAssignments(NewRequest(t, nil, nil, map[string]string{"templateID": "app", "tag": "v1"}, adminTestUser()))
		require.Nil(t, err)
		require.Len(t, assignments.Body.Data, 1)
		assert.Equal(t, "st-00000000000000000000", assignments.Body.Data[0].BuildID)
		assert.NotEmpty(t, assignments.Body.Data[0].AssignmentID, "assignment IDs are derived and never empty")
		assert.Nil(t, assignments.Body.Data[0].BuildFinishedAt)
		assert.Nil(t, assignments.Body.NextCursor)
	})
	t.Run("assignment IDs are deterministic", func(t *testing.T) {
		sc, c, cleanup := Setup(t)
		defer cleanup()
		newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`))
		ids := map[string]bool{}
		for range 2 {
			assignments, err := sc.ListTemplateTagAssignments(NewRequest(t, nil, nil, map[string]string{"templateID": "app", "tag": "v1"}, adminTestUser()))
			require.Nil(t, err)
			ids[assignments.Body.Data[0].AssignmentID] = true
		}
		assert.Len(t, ids, 1, "repeated listings agree on the assignment ID")
	})
	t.Run("missing template", func(t *testing.T) {
		sc, _, cleanup := Setup(t)
		defer cleanup()
		_, err := sc.ListTemplateTags(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require404(t, err)
		_, err = sc.ListTemplateTagGroups(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require404(t, err)
		_, err = sc.CountTemplateTags(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require404(t, err)
		_, err = sc.TemplateTagExists(NewRequest(t, map[string]string{"tag": "v1"}, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require404(t, err)
		_, err = sc.ListTemplateTagAssignments(NewRequest(t, nil, nil, map[string]string{"templateID": "app", "tag": "v1"}, adminTestUser()))
		require404(t, err)
		_, err = sc.RemoveTemplateTags(NewRequest(t, nil, map[string]any{"name": "app", "tags": []string{"v1"}}, nil, adminTestUser()))
		require404(t, err)
	})
}

func require404(t *testing.T, err *web.ApiError) {
	t.Helper()
	require.NotNil(t, err)
	assert.Equal(t, 404, err.Code)
}

func TestAssignAndRemoveTemplateTags(t *testing.T) {
	t.Run("assign and remove through the manager", func(t *testing.T) {
		sc, c, cleanup := Setup(t)
		defer cleanup()
		v1 := newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`))
		newCatalogFixture(t, c, "sandbox-system", "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhaseReady, 200, nil)

		assigned, err := sc.AssignTemplateTags(NewRequest(t, nil, map[string]any{"target": "app:v1", "tags": []string{"v1", "prod"}}, nil, adminTestUser()))
		require.Nil(t, err)
		require.Equal(t, http.StatusCreated, assigned.Code)
		assert.Equal(t, v1.Name, assigned.Body.BuildID)
		assert.Equal(t, []string{"prod", "v1"}, assigned.Body.Tags, "the response lists the Build's held tags")

		entries, err := sc.ListTemplateTags(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require.Nil(t, err)
		require.Len(t, entries.Body, 2, "v1 and prod on the target Build; the untagged sibling holds none")
		held := map[string]time.Time{}
		for _, entry := range entries.Body {
			if entry.BuildID == v1.Name {
				held[entry.Tag] = entry.CreatedAt
			}
		}
		assert.Equal(t, time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), held["v1"], "a held tag keeps its assignment time")
		assert.WithinDuration(t, time.Now(), held["prod"], time.Minute)

		removed, err := sc.RemoveTemplateTags(NewRequest(t, nil, map[string]any{"name": "app", "tags": []string{"prod"}}, nil, adminTestUser()))
		require.Nil(t, err)
		assert.Equal(t, http.StatusNoContent, removed.Code)
		assert.True(t, removed.EmptyBody)
		entries, err = sc.ListTemplateTags(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
		require.Nil(t, err)
		assert.Len(t, entries.Body, 1)
	})
	t.Run("validation", func(t *testing.T) {
		sc, c, cleanup := Setup(t)
		defer cleanup()
		newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`))
		for _, tt := range []struct {
			name   string
			assign map[string]any
			remove map[string]any
		}{
			{name: "assign empty tags", assign: map[string]any{"target": "app:v1", "tags": []string{"default"}}},
			{name: "assign empty tag value", assign: map[string]any{"target": "app:v1", "tags": []string{"v1", ""}}},
			{name: "assign reserved name", assign: map[string]any{"target": "tags:v1", "tags": []string{"prod"}}},
			{name: "remove name with tag", remove: map[string]any{"name": "app:v1", "tags": []string{"prod"}}},
			{name: "remove empty tags", remove: map[string]any{"name": "app", "tags": []string{"default"}}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				if tt.assign != nil {
					_, err := sc.AssignTemplateTags(NewRequest(t, nil, tt.assign, nil, adminTestUser()))
					require.NotNil(t, err)
					assert.Equal(t, 400, err.Code)
				} else {
					_, err := sc.RemoveTemplateTags(NewRequest(t, nil, tt.remove, nil, adminTestUser()))
					require.NotNil(t, err)
					assert.Equal(t, 400, err.Code)
				}
			})
		}
		_, err := sc.AssignTemplateTags(NewRequest(t, nil, map[string]any{"target": "app:missing", "tags": []string{"prod"}}, nil, adminTestUser()))
		require.NotNil(t, err)
		assert.Equal(t, 404, err.Code)
	})
}

func TestTemplateTagGroupsPaging(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	for index, tag := range []string{"alpha", "beta", "gamma", "delta", "epsilon"} {
		// alpha and beta share a timestamp; latest sorts break ties by name.
		hour := string(rune('0' + max(0, index-1)))
		newCatalogFixture(t, c, "sandbox-system", "app", "st-0000000000000000000"+string(rune('0'+index)), v1alpha1.SandboxTemplatePhaseReady, int64(100+index), withTagAnnotation(`{"`+tag+`":"2026-12-08T1`+hour+`:00:00Z"}`))
	}
	for _, tt := range []struct {
		sort string
		want []string
	}{
		{"name_asc", []string{"alpha", "beta", "delta", "epsilon", "gamma"}},
		{"name_desc", []string{"gamma", "epsilon", "delta", "beta", "alpha"}},
		{"latest_asc", []string{"alpha", "beta", "gamma", "delta", "epsilon"}},
		{"latest_desc", []string{"epsilon", "delta", "gamma", "alpha", "beta"}},
	} {
		t.Run(tt.sort, func(t *testing.T) {
			query := map[string]string{"tagsLimit": "2", "sort": tt.sort}
			var tags []string
			for page := range 3 {
				resp, err := sc.ListTemplateTagGroups(NewRequest(t, query, nil, map[string]string{"templateID": "app"}, adminTestUser()))
				require.Nil(t, err)
				require.Len(t, resp.Body.Tags, min(2, 5-2*page))
				for _, group := range resp.Body.Tags {
					tags = append(tags, group.Tag)
				}
				if page == 2 {
					require.Nil(t, resp.Body.NextCursor)
				} else {
					require.NotNil(t, resp.Body.NextCursor)
					query["tagsCursor"] = *resp.Body.NextCursor
				}
			}
			assert.Equal(t, tt.want, tags)
		})
	}

	resp, err := sc.ListTemplateTagGroups(NewRequest(t, map[string]string{"search": "delta"}, nil, map[string]string{"templateID": "app"}, adminTestUser()))
	require.Nil(t, err)
	require.Len(t, resp.Body.Tags, 1)
	assert.Equal(t, "delta", resp.Body.Tags[0].Tag)
}

func TestTemplateTagGroupsQueryValidation(t *testing.T) {
	for _, raw := range []string{
		"sort=unknown", "search=UPPER", "search=" + string(make([]byte, 65)), "tagsLimit=0", "tagsLimit=101", "tagsLimit=no",
		"assignmentLimit=0", "assignmentLimit=26", "tagsCursor=latest_desc|notatime|v1", "tagsCursor=name_asc|2026-12-08T10:00:00Z",
		"tagsCursor=latest_desc|2026-12-08T10:00:00Z|", "other=1", "tagsLimit=1&tagsLimit=2",
	} {
		t.Run(raw, func(t *testing.T) {
			_, err := parseTemplateTagGroupsQuery(raw)
			require.NotNil(t, err)
			assert.Equal(t, 400, err.Code)
		})
	}
}

func TestTemplateTagAssignmentsPaging(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	// One tag shared by three Ready Builds with distinct assignment times.
	for index := range 3 {
		assignedAt := `"v1":"2026-12-08T1` + string(rune('0'+index)) + `:00:00Z"`
		newCatalogFixture(t, c, "sandbox-system", "app", "st-0000000000000000000"+string(rune('0'+index)), v1alpha1.SandboxTemplatePhaseReady, int64(100+index), withTagAnnotation(`{`+assignedAt+`}`))
	}

	resp, err := sc.ListTemplateTagAssignments(NewRequest(t, map[string]string{"limit": "2"}, nil, map[string]string{"templateID": "app", "tag": "v1"}, adminTestUser()))
	require.Nil(t, err)
	require.Len(t, resp.Body.Data, 2, "assignments are latest first")
	assert.Equal(t, "st-00000000000000000002", resp.Body.Data[0].BuildID)
	assert.Equal(t, "st-00000000000000000001", resp.Body.Data[1].BuildID)
	require.NotNil(t, resp.Body.NextCursor)

	resp, err = sc.ListTemplateTagAssignments(NewRequest(t, map[string]string{"limit": "2", "cursor": *resp.Body.NextCursor}, nil, map[string]string{"templateID": "app", "tag": "v1"}, adminTestUser()))
	require.Nil(t, err)
	require.Len(t, resp.Body.Data, 1)
	assert.Equal(t, "st-00000000000000000000", resp.Body.Data[0].BuildID)
	assert.Nil(t, resp.Body.NextCursor)

	for _, raw := range []string{"limit=0", "limit=101", "limit=no", "cursor=notatime|id", "cursor=2026-12-08T10:00:00Z|", "other=1", "cursor=a|b&cursor=c|d"} {
		t.Run(raw, func(t *testing.T) {
			_, err := parseTemplateTagAssignmentsQuery(raw)
			require.NotNil(t, err)
			assert.Equal(t, 400, err.Code)
		})
	}
}

func TestTemplateTagAssignmentsPagingTies(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	for index := range 3 {
		newCatalogFixture(t, c, "sandbox-system", "app", "st-0000000000000000000"+string(rune('0'+index)), v1alpha1.SandboxTemplatePhaseReady, int64(100+index), withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`))
	}
	query := map[string]string{"limit": "1"}
	var previous string
	for page := range 3 {
		resp, err := sc.ListTemplateTagAssignments(NewRequest(t, query, nil, map[string]string{"templateID": "app", "tag": "v1"}, adminTestUser()))
		require.Nil(t, err)
		require.Len(t, resp.Body.Data, 1)
		id := resp.Body.Data[0].AssignmentID
		if page > 0 {
			assert.Greater(t, previous, id)
		}
		previous = id
		if page == 2 {
			assert.Nil(t, resp.Body.NextCursor)
		} else {
			require.NotNil(t, resp.Body.NextCursor)
			query["cursor"] = *resp.Body.NextCursor
		}
	}
}

func TestTemplateTagExistsQueryValidation(t *testing.T) {
	for _, raw := range []string{"", "tag=", "tag=v1&tag=v1", "other=1"} {
		t.Run("query "+raw, func(t *testing.T) {
			_, err := singleTagQuery(raw)
			require.NotNil(t, err)
			assert.Equal(t, 400, err.Code)
		})
	}
}

func TestReserveTemplateTags(t *testing.T) {
	sc, _, cleanup := Setup(t)
	defer cleanup()
	invoke := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set(models.HeaderApiKey, InitKey)
		w := httptest.NewRecorder()
		sc.mux.ServeHTTP(w, r)
		return w
	}
	w := invoke(http.MethodPost, "/v3/templates", `{"name":"app","tags":["v1","default","v1"]}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	var reservation models.TemplateRequestResponseV3
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reservation))
	assert.Equal(t, "app", reservation.TemplateID)
	assert.Equal(t, []string{"default", "v1"}, reservation.Tags, "default is normalized away and never stored")

	entries, err := sc.ListTemplateTags(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
	require.Nil(t, err)
	require.Len(t, entries.Body, 1)
	assert.Equal(t, "v1", entries.Body[0].Tag)

	exists, err := sc.TemplateTagExists(NewRequest(t, map[string]string{"tag": "v1"}, nil, map[string]string{"templateID": "app"}, adminTestUser()))
	require.Nil(t, err)
	assert.False(t, exists.Body.Exists, "existence is ready scoped and a Draft is not ready")

	w = invoke(http.MethodPost, "/v3/templates", `{"name":"tagged:v2","tags":["v1","v2"]}`)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reservation))
	assert.Equal(t, "tagged", reservation.TemplateID)
	assert.Equal(t, []string{"default", "v1", "v2"}, reservation.Tags)
	entries, err = sc.ListTemplateTags(NewRequest(t, nil, nil, map[string]string{"templateID": "tagged"}, adminTestUser()))
	require.Nil(t, err)
	require.Len(t, entries.Body, 2)
	assert.Equal(t, "v1", entries.Body[0].Tag)
	assert.Equal(t, "v2", entries.Body[1].Tag)
}

func TestGetTemplateByTag(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`))
	newCatalogFixture(t, c, "sandbox-system", "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhaseReady, 200, nil)

	details, err := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app:v1"}, adminTestUser()))
	require.Nil(t, err)
	require.Len(t, details.Body.Builds, 1)
	assert.Equal(t, "st-00000000000000000000", details.Body.Builds[0].BuildID)
	assert.Equal(t, "app", details.Body.TemplateID)

	_, err = sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app:missing"}, adminTestUser()))
	require404(t, err)

	existence, err := sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app:v1"}, adminTestUser()))
	require.Nil(t, err)
	assert.Equal(t, 200, existence.Code)
	assert.Equal(t, "app", existence.Body.TemplateID)
	existence, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app:missing"}, adminTestUser()))
	require404(t, err)
}

func TestTemplateTagRoutesRegistered(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`))
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		requests := []struct {
			method, path string
			code         int
		}{
			{http.MethodPost, "/templates/tags", http.StatusCreated},
			{http.MethodDelete, "/templates/tags", http.StatusNoContent},
			{http.MethodGet, "/templates/app/tags", http.StatusOK},
			{http.MethodGet, "/templates/app/tags/groups", http.StatusOK},
			{http.MethodGet, "/templates/app/tags/count", http.StatusOK},
			{http.MethodGet, "/templates/app/tags/exists?tag=v1", http.StatusOK},
			{http.MethodGet, "/templates/app/tags/v1/assignments", http.StatusOK},
		}
		for _, request := range requests {
			t.Run(request.method+" "+prefix+request.path, func(t *testing.T) {
				var body string
				switch request.method {
				case http.MethodPost:
					body = `{"target":"app:v1","tags":["route"]}`
				case http.MethodDelete:
					body = `{"name":"app","tags":["route"]}`
				}
				req := httptest.NewRequest(request.method, prefix+request.path, strings.NewReader(body))
				req.Header.Set("X-API-Key", InitKey)
				rec := httptest.NewRecorder()
				sc.mux.ServeHTTP(rec, req)
				require.Equal(t, request.code, rec.Code, "%s: %s", req.URL.Path, rec.Body.String())
				if request.code != http.StatusNoContent {
					assert.True(t, json.Valid(rec.Body.Bytes()))
				}
			})
		}
	}
}
