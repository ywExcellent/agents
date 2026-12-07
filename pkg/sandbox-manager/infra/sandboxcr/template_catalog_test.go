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
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

func TestCatalogCleanupMark(t *testing.T) {
	for _, tt := range []struct {
		name                                          string
		marker                                        string
		deleting, missing, replace, conflict, emptyID bool
		existing                                      bool
		code                                          managererrors.ErrorCode
	}{
		{name: "new marker"},
		{name: "reuse actual operation", marker: "other-operation", existing: true},
		{name: "already deleting", deleting: true, existing: true},
		{name: "absent idempotent", missing: true, existing: true},
		{name: "replacement UID", replace: true, code: managererrors.ErrorConflict},
		{name: "retry optimistic conflict", conflict: true},
		{name: "empty operation rejected", emptyID: true, code: managererrors.ErrorBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			v.Finalizers = []string{"test/retain"}
			v.Annotations = map[string]string{"preserved": "value"}
			if tt.marker != "" {
				v.Annotations[sandboxtemplate.CleanupAnnotation] = tt.marker
			}
			build := templateBuildFromVersion(v)
			if tt.replace {
				v.UID = "replacement-uid"
			}
			if !tt.missing {
				require.NoError(t, c.Create(t.Context(), v))
				require.NoError(t, c.Status().Update(t.Context(), v))
				if tt.deleting {
					require.NoError(t, c.Delete(t.Context(), v))
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
				}
			}
			patches := 0
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					data, err := patch.Data(obj)
					require.NoError(t, err)
					var payload struct {
						Metadata struct {
							ResourceVersion string `json:"resourceVersion"`
						} `json:"metadata"`
					}
					require.NoError(t, json.Unmarshal(data, &payload))
					assert.Equal(t, obj.GetResourceVersion(), payload.Metadata.ResourceVersion)
					assert.NotContains(t, string(data), "\"spec\"")
					assert.NotContains(t, string(data), "\"status\"")
					if tt.conflict && patches == 1 {
						return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name, nil)
					}
					return underlying.Patch(ctx, obj, patch, opts...)
				},
			})}
			id := "requested-operation"
			if tt.emptyID {
				id = ""
			}
			cleanup, err := i.MarkTemplateBuildCleanup(t.Context(), build, id)
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				assert.Zero(t, patches)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.existing, cleanup.Existing)
			wantID := id
			if tt.marker != "" {
				wantID = tt.marker
			}
			assert.Equal(t, wantID, cleanup.ID)
			assert.True(t, cleanup.Build.Deleting)
			if !tt.missing {
				stored := &v1alpha1.SandboxTemplate{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), stored))
				assert.Equal(t, v.Spec, stored.Spec)
				assert.Equal(t, v.Status, stored.Status)
				assert.Equal(t, v.Finalizers, stored.Finalizers)
				assert.Equal(t, "value", stored.Annotations["preserved"])
				if !tt.deleting {
					assert.Equal(t, wantID, stored.Annotations[sandboxtemplate.CleanupAnnotation])
				}
			}
			wantPatches := 1
			if tt.existing {
				wantPatches = 0
			}
			if tt.conflict {
				wantPatches = 2
			}
			assert.Equal(t, wantPatches, patches)
		})
	}
}

func TestCatalogCleanupCancelOwnership(t *testing.T) {
	for _, tt := range []struct {
		name                                                                     string
		replace, deleting, absent, another, noMarker, conflict, lagging, emptyID bool
		cleared                                                                  bool
		patches                                                                  int
	}{
		{name: "own marker", cleared: true, patches: 1},
		{name: "different operation", another: true, patches: 1},
		{name: "missing marker confirmed", noMarker: true, cleared: true, patches: 1},
		{name: "replacement UID", replace: true},
		{name: "deletion accepted", deleting: true},
		{name: "absent", absent: true},
		{name: "empty operation", emptyID: true},
		{name: "conflict retry", conflict: true, cleared: true, patches: 2},
		{name: "lagging cache without our marker", lagging: true, cleared: true, patches: 2},
		{name: "lagging cache with previous operation", lagging: true, another: true, cleared: true, patches: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			v.Finalizers = []string{"keep"}
			v.Annotations = map[string]string{sandboxtemplate.CleanupAnnotation: "ours", "preserved": "value"}
			cleanup := infra.TemplateCleanup{Build: templateBuildFromVersion(v), ID: "ours"}
			if tt.emptyID {
				cleanup.ID = ""
			}
			if tt.replace {
				v.UID = "replacement"
			}
			if tt.another {
				v.Annotations[sandboxtemplate.CleanupAnnotation] = "theirs"
			}
			if tt.noMarker || tt.lagging && !tt.another {
				delete(v.Annotations, sandboxtemplate.CleanupAnnotation)
			}
			var stale *v1alpha1.SandboxTemplate
			if !tt.absent {
				require.NoError(t, c.Create(t.Context(), v))
				if tt.lagging {
					stale = v.DeepCopy()
					v.Annotations[sandboxtemplate.CleanupAnnotation] = "ours"
					require.NoError(t, c.Update(t.Context(), v))
				}
				if tt.deleting {
					require.NoError(t, c.Delete(t.Context(), v))
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
				}
			}
			patches, reads := 0, 0
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					if tt.lagging && reads == 1 {
						*obj.(*v1alpha1.SandboxTemplate) = *stale.DeepCopy()
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					data, err := patch.Data(obj)
					require.NoError(t, err)
					var payload struct {
						Metadata struct {
							ResourceVersion string `json:"resourceVersion"`
						} `json:"metadata"`
					}
					require.NoError(t, json.Unmarshal(data, &payload))
					assert.Equal(t, obj.GetResourceVersion(), payload.Metadata.ResourceVersion)
					if tt.lagging && patches == 1 {
						assert.NotContains(t, string(data), "annotations", "first patch must conditionally confirm the stale view")
					}
					if tt.conflict && patches == 1 {
						return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name, nil)
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})}
			require.NoError(t, i.CancelTemplateBuildCleanup(t.Context(), cleanup))
			assert.Equal(t, tt.patches, patches)
			if !tt.absent {
				stored := &v1alpha1.SandboxTemplate{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), stored))
				assert.Equal(t, "value", stored.Annotations["preserved"])
				if tt.cleared {
					assert.Empty(t, stored.Annotations[sandboxtemplate.CleanupAnnotation])
				} else {
					assert.Equal(t, v.Annotations[sandboxtemplate.CleanupAnnotation], stored.Annotations[sandboxtemplate.CleanupAnnotation])
				}
			}
		})
	}
}

func TestCatalogCleanupDeletePreconditions(t *testing.T) {
	for _, tt := range []struct {
		name                                                                           string
		replace, markerChanged, noMarker, deleting, missing, staleRV, lagging, emptyID bool
		code                                                                           managererrors.ErrorCode
		calls, patches                                                                 int
	}{
		{name: "foreground UID RV", calls: 1},
		{name: "replacement never deleted", replace: true, code: managererrors.ErrorConflict},
		{name: "marker changed", markerChanged: true, code: managererrors.ErrorConflict, patches: 1},
		{name: "marker missing", noMarker: true, code: managererrors.ErrorConflict, patches: 1},
		{name: "empty operation", emptyID: true, code: managererrors.ErrorConflict, patches: 1},
		{name: "already deleting", deleting: true},
		{name: "already absent", missing: true},
		{name: "RV race retries", staleRV: true, calls: 2},
		{name: "lagging marker retries", lagging: true, calls: 1, patches: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			v.Finalizers = []string{"keep"}
			v.Annotations = map[string]string{sandboxtemplate.CleanupAnnotation: "ours"}
			cleanup := infra.TemplateCleanup{Build: templateBuildFromVersion(v), ID: "ours"}
			if tt.emptyID {
				cleanup.ID = ""
			}
			if tt.replace {
				v.UID = "replacement"
			}
			if tt.markerChanged {
				v.Annotations[sandboxtemplate.CleanupAnnotation] = "theirs"
			}
			if tt.noMarker || tt.lagging {
				delete(v.Annotations, sandboxtemplate.CleanupAnnotation)
			}
			var stale *v1alpha1.SandboxTemplate
			if !tt.missing {
				require.NoError(t, c.Create(t.Context(), v))
				if tt.lagging {
					stale = v.DeepCopy()
					v.Annotations[sandboxtemplate.CleanupAnnotation] = "ours"
					require.NoError(t, c.Update(t.Context(), v))
				}
				if tt.deleting {
					require.NoError(t, c.Delete(t.Context(), v))
					require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
				}
			}
			calls, patches, reads := 0, 0, 0
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					if tt.lagging && reads == 1 {
						*obj.(*v1alpha1.SandboxTemplate) = *stale.DeepCopy()
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					data, err := patch.Data(obj)
					require.NoError(t, err)
					assert.Contains(t, string(data), "resourceVersion")
					assert.NotContains(t, string(data), "annotations")
					return c.Patch(ctx, obj, patch, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					calls++
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					require.NotNil(t, options.Preconditions)
					require.NotNil(t, options.Preconditions.UID)
					require.NotNil(t, options.Preconditions.ResourceVersion)
					assert.Equal(t, obj.GetUID(), *options.Preconditions.UID)
					assert.Equal(t, obj.GetResourceVersion(), *options.Preconditions.ResourceVersion)
					require.NotNil(t, options.PropagationPolicy)
					assert.Equal(t, metav1.DeletePropagationForeground, *options.PropagationPolicy)
					if tt.staleRV && calls == 1 {
						current := &v1alpha1.SandboxTemplate{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), current))
						current.Annotations["concurrent"] = "preserved"
						require.NoError(t, c.Update(ctx, current))
					}
					return c.Delete(ctx, obj, opts...)
				},
			})}
			err := i.DeleteTemplateBuild(t.Context(), cleanup)
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
				require.NoError(t, i.DeleteTemplateBuild(t.Context(), cleanup))
			}
			assert.Equal(t, tt.calls, calls)
			assert.Equal(t, tt.patches, patches)
			if !tt.missing {
				stored := &v1alpha1.SandboxTemplate{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), stored))
				assert.Equal(t, []string{"keep"}, stored.Finalizers)
				if tt.code != "" {
					assert.Nil(t, stored.DeletionTimestamp)
				} else {
					assert.NotNil(t, stored.DeletionTimestamp)
				}
				if tt.staleRV {
					assert.Equal(t, "preserved", stored.Annotations["concurrent"])
				}
			}
		})
	}
}

func TestCatalogBuildListStrictAndReferenceUIDs(t *testing.T) {
	i, c := NewTestInfra(t)
	v := readyBuildVersion()
	require.NoError(t, c.Create(t.Context(), v))
	require.NoError(t, c.Status().Update(t.Context(), v))
	unmanaged := v.DeepCopy()
	unmanaged.Name, unmanaged.UID, unmanaged.ResourceVersion = "unmanaged", "unmanaged-uid", ""
	unmanaged.Labels = nil
	require.NoError(t, c.Create(t.Context(), unmanaged))
	empty := unmanaged.DeepCopy()
	empty.Name, empty.UID, empty.ResourceVersion = "empty-group", "empty-uid", ""
	empty.Labels = map[string]string{v1alpha1.LabelTemplateName: ""}
	require.NoError(t, c.Create(t.Context(), empty))
	builds, err := i.ListTemplateBuilds(t.Context(), "default")
	require.NoError(t, err)
	require.Len(t, builds, 1)
	assert.Equal(t, v.Name, builds[0].BuildID)
	assert.Equal(t, v.CreationTimestamp.Time, builds[0].CreatedAt)
	other, err := i.ListTemplateBuilds(t.Context(), "other")
	require.NoError(t, err)
	assert.Empty(t, other)
	refs, err := i.TemplateBuildReferences(t.Context(), nil)
	require.NoError(t, err)
	assert.Empty(t, refs)
	cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "replacement-artifact", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}}, Status: v1alpha1.CheckpointStatus{CheckpointId: "replacement-id"}}
	cp.OwnerReferences[0].UID = "another-version"
	require.NoError(t, c.Create(t.Context(), cp))
	require.NoError(t, c.Status().Update(t.Context(), cp))
	box := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "unrelated", Annotations: map[string]string{v1alpha1.AnnotationRestoreFrom: "replacement-id"}}}
	require.NoError(t, c.Create(t.Context(), box))
	refs, err = i.TemplateBuildReferences(t.Context(), builds)
	require.NoError(t, err)
	assert.Empty(t, refs)
}

func TestCatalogBuildReferences(t *testing.T) {
	for _, tt := range []struct {
		name                                                     string
		poolRef, restore                                         string
		owned, otherOwner, otherNamespace, deleting, replacement bool
		want                                                     []string
	}{
		{name: "external Build pool", poolRef: "st-01234567890123456789", want: []string{"SandboxSet/default/consumer"}},
		{name: "external companion pool", poolRef: "artifact-name", want: []string{"SandboxSet/default/consumer"}},
		{name: "owned checkpoint name", poolRef: "late-artifact", want: []string{"SandboxSet/default/consumer"}},
		{name: "artifact value restore", restore: "cp-id", want: []string{"Sandbox/default/consumer"}},
		{name: "owned checkpoint status restore", restore: "late-id", want: []string{"Sandbox/default/consumer"}},
		{name: "deleting consumer", restore: "cp-id", deleting: true, want: []string{"Sandbox/default/consumer"}},
		{name: "internal pool ignored", poolRef: "artifact-name", owned: true},
		{name: "internal sandbox ignored", restore: "cp-id", owned: true},
		{name: "another Version consumer is external", restore: "cp-id", otherOwner: true, want: []string{"Sandbox/default/consumer"}},
		{name: "namespace local", poolRef: "artifact-name", restore: "cp-id", otherNamespace: true},
		{name: "replacement artifacts ignored", poolRef: "artifact-name", restore: "cp-id", replacement: true},
		{name: "deduplicated sorted", poolRef: "artifact-name", restore: "cp-id", want: []string{"Sandbox/default/consumer", "SandboxSet/default/consumer"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			selected := templateBuildFromVersion(v)
			if tt.replacement {
				v.UID = "replacement"
			}
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact-name", Value: "cp-id"}}
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
			cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "late-artifact", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}}, Status: v1alpha1.CheckpointStatus{CheckpointId: "late-id"}}
			require.NoError(t, c.Create(t.Context(), cp))
			require.NoError(t, c.Status().Update(t.Context(), cp))
			meta := metav1.ObjectMeta{Namespace: v.Namespace, Name: "consumer"}
			if tt.otherNamespace {
				meta.Namespace = "other"
			}
			if tt.owned || tt.otherOwner {
				meta.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}
				if tt.otherOwner {
					meta.OwnerReferences[0].UID = "other-version"
				}
			}
			if tt.poolRef != "" {
				require.NoError(t, c.Create(t.Context(), &v1alpha1.SandboxSet{ObjectMeta: *meta.DeepCopy(), Spec: v1alpha1.SandboxSetSpec{EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{TemplateRef: &v1alpha1.SandboxTemplateRef{Name: tt.poolRef}}}}))
			}
			if tt.restore != "" {
				box := &v1alpha1.Sandbox{ObjectMeta: *meta.DeepCopy()}
				box.Annotations = map[string]string{v1alpha1.AnnotationRestoreFrom: tt.restore}
				if tt.deleting {
					box.Finalizers = []string{"keep"}
				}
				require.NoError(t, c.Create(t.Context(), box))
				if tt.deleting {
					require.NoError(t, c.Delete(t.Context(), box))
				}
			}
			refs, err := i.TemplateBuildReferences(t.Context(), []infra.TemplateBuild{selected, selected})
			require.NoError(t, err)
			assert.Equal(t, append([]string{}, tt.want...), refs)
		})
	}
}

func TestCatalogCleanupHiddenFromBuildOperations(t *testing.T) {
	i, c := NewTestInfra(t)
	v := readyBuildVersion()
	v.Annotations = map[string]string{sandboxtemplate.CleanupAnnotation: "cleanup"}
	require.NoError(t, c.Create(t.Context(), v))
	require.NoError(t, c.Status().Update(t.Context(), v))
	builds, err := i.ListTemplateBuilds(t.Context(), v.Namespace)
	require.NoError(t, err)
	require.Len(t, builds, 1)
	assert.True(t, builds[0].Deleting)
	_, err = i.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	_, err = i.SubmitTemplateBuild(t.Context(), infra.SubmitTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name, Image: "busybox:1.37"})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	for _, opts := range []infra.ResolveTemplateBuildOptions{{Namespace: v.Namespace, Name: "app"}, {Namespace: v.Namespace, BuildID: v.Name}} {
		_, err = i.ResolveTemplateBuild(t.Context(), opts)
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	assert.Equal(t, "cleanup", v.Annotations[sandboxtemplate.CleanupAnnotation])
}

func TestCatalogInfrastructureErrors(t *testing.T) {
	for _, stage := range []string{"list", "reference get", "checkpoints", "pools", "sandboxes", "mark get", "mark patch", "cancel get", "cancel patch", "delete get", "delete patch", "delete", "cancel patch notfound", "delete patch notfound", "delete notfound"} {
		t.Run(stage, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			v.Annotations = map[string]string{sandboxtemplate.CleanupAnnotation: "ours"}
			if stage == "mark patch" || stage == "delete patch" || stage == "delete patch notfound" {
				delete(v.Annotations, sandboxtemplate.CleanupAnnotation)
			}
			require.NoError(t, c.Create(t.Context(), v))
			cleanup := infra.TemplateCleanup{Build: templateBuildFromVersion(v), ID: "ours"}
			cause := errors.New("transport unavailable")
			failure := cause
			if stage == "cancel patch notfound" || stage == "delete patch notfound" || stage == "delete notfound" {
				failure = apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name)
			}
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if stage == "reference get" || stage == "mark get" || stage == "cancel get" || stage == "delete get" {
						return failure
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					switch list.(type) {
					case *v1alpha1.SandboxTemplateList:
						if stage == "list" {
							return failure
						}
					case *v1alpha1.CheckpointList:
						if stage == "checkpoints" {
							return failure
						}
					case *v1alpha1.SandboxSetList:
						if stage == "pools" {
							return failure
						}
					case *v1alpha1.SandboxList:
						if stage == "sandboxes" {
							return failure
						}
					}
					return c.List(ctx, list, opts...)
				},
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return failure
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return failure },
			})}
			var err error
			switch stage {
			case "list":
				_, err = i.ListTemplateBuilds(t.Context(), v.Namespace)
			case "reference get", "checkpoints", "pools", "sandboxes":
				_, err = i.TemplateBuildReferences(t.Context(), []infra.TemplateBuild{cleanup.Build})
			case "mark get", "mark patch":
				_, err = i.MarkTemplateBuildCleanup(t.Context(), cleanup.Build, "ours")
			case "cancel get", "cancel patch", "cancel patch notfound":
				err = i.CancelTemplateBuildCleanup(t.Context(), cleanup)
			default:
				err = i.DeleteTemplateBuild(t.Context(), cleanup)
			}
			if apierrors.IsNotFound(failure) {
				require.NoError(t, err)
			} else {
				assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
				assert.ErrorIs(t, err, cause)
			}
		})
	}
}
