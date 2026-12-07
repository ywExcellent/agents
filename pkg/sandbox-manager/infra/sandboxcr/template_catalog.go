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
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

func (i *Infra) ListTemplateBuilds(ctx context.Context, namespace string) ([]infra.TemplateBuild, error) {
	if i.Cache == nil {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "template cache unavailable")
	}
	selector, err := labels.Parse(v1alpha1.LabelTemplateName)
	if err != nil {
		return nil, templateError(err, "select template builds")
	}
	versions := &v1alpha1.SandboxTemplateList{}
	if err := i.Cache.GetClient().List(ctx, versions, client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, templateError(err, "list template builds")
	}
	builds := make([]infra.TemplateBuild, 0, len(versions.Items))
	for index := range versions.Items {
		version := &versions.Items[index]
		if sandboxtemplate.IsBuildVersion(version) {
			builds = append(builds, templateBuildFromVersion(version))
		}
	}
	return builds, nil
}

func (i *Infra) MarkTemplateBuildCleanup(ctx context.Context, build infra.TemplateBuild, cleanupID string) (infra.TemplateCleanup, error) {
	cleanup := infra.TemplateCleanup{Build: build, ID: cleanupID}
	if cleanupID == "" {
		return cleanup, managererrors.NewError(managererrors.ErrorBadRequest, "template cleanup operation ID is empty")
	}
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		version := &v1alpha1.SandboxTemplate{}
		if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: build.Namespace, Name: build.BuildID}, version); err != nil {
			if apierrors.IsNotFound(err) {
				cleanup.Existing, cleanup.Build.Deleting = true, true
				return true, nil
			}
			return false, templateError(err, "get template build %s for cleanup", build.BuildID)
		}
		if string(version.UID) != build.UID {
			return false, managererrors.NewError(managererrors.ErrorConflict, "template build %s was replaced", build.BuildID)
		}
		cleanup.Build = templateBuildFromVersion(version)
		if marker := version.Annotations[sandboxtemplate.CleanupAnnotation]; marker != "" {
			cleanup.ID, cleanup.Existing = marker, true
			return true, nil
		}
		if version.DeletionTimestamp != nil {
			cleanup.Existing = true
			return true, nil
		}
		desired := version.DeepCopy()
		if desired.Annotations == nil {
			desired.Annotations = make(map[string]string)
		}
		desired.Annotations[sandboxtemplate.CleanupAnnotation] = cleanupID
		if err := i.Cache.GetClient().Patch(ctx, desired, client.MergeFromWithOptions(version, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil
			}
			return false, templateError(err, "mark template build %s for cleanup", build.BuildID)
		}
		cleanup.Build = templateBuildFromVersion(desired)
		return true, nil
	})
	if wait.Interrupted(err) {
		err = templateError(err, "mark template build %s for cleanup", build.BuildID)
	}
	return cleanup, err
}

func (i *Infra) CancelTemplateBuildCleanup(ctx context.Context, cleanup infra.TemplateCleanup) error {
	c := i.Cache.GetClient()
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		version := &v1alpha1.SandboxTemplate{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: cleanup.Build.Namespace, Name: cleanup.Build.BuildID}, version); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, templateError(err, "get template build %s to cancel cleanup", cleanup.Build.BuildID)
		}
		if string(version.UID) != cleanup.Build.UID || version.DeletionTimestamp != nil || cleanup.ID == "" {
			return true, nil
		}
		desired := version.DeepCopy()
		if version.Annotations[sandboxtemplate.CleanupAnnotation] == cleanup.ID {
			delete(desired.Annotations, sandboxtemplate.CleanupAnnotation)
		}
		// Without our marker the patch is a conditional no-op that proves the
		// cached view is current, so a lagging cache cannot strand our marker.
		if err := c.Patch(ctx, desired, client.MergeFromWithOptions(version, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil
			}
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, templateError(err, "cancel template build %s cleanup", cleanup.Build.BuildID)
		}
		return true, nil
	})
	if wait.Interrupted(err) {
		return templateError(err, "cancel template build %s cleanup", cleanup.Build.BuildID)
	}
	return err
}

// TemplateBuildReferences scans namespace-local external consumers, including
// deleting consumers, using only artifacts belonging to the selected UID set.
func (i *Infra) TemplateBuildReferences(ctx context.Context, builds []infra.TemplateBuild) ([]string, error) {
	if len(builds) == 0 {
		return nil, nil
	}
	byNamespace := make(map[string][]infra.TemplateBuild)
	for _, build := range builds {
		byNamespace[build.Namespace] = append(byNamespace[build.Namespace], build)
	}
	refSet := make(map[string]struct{})
	c := i.Cache.GetClient()
	for namespace, selected := range byNamespace {
		uids := make(map[string]struct{})
		templates := make(map[string]struct{})
		artifacts := make(map[string]struct{})
		for _, build := range selected {
			uids[build.UID] = struct{}{}
			templates[build.BuildID] = struct{}{}
			if build.CheckpointID != "" {
				artifacts[build.CheckpointID] = struct{}{}
			}
			version := &v1alpha1.SandboxTemplate{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: build.BuildID}, version); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, templateError(err, "read template build %s references", build.BuildID)
			}
			if string(version.UID) != build.UID {
				continue
			}
			for _, artifact := range version.Status.Artifacts {
				if artifact.Name != "" {
					templates[artifact.Name] = struct{}{}
				}
				if artifact.Value != "" {
					artifacts[artifact.Value] = struct{}{}
				}
			}
		}
		checkpoints := &v1alpha1.CheckpointList{}
		if err := c.List(ctx, checkpoints, client.InNamespace(namespace)); err != nil {
			return nil, templateError(err, "list template build checkpoints")
		}
		for index := range checkpoints.Items {
			checkpoint := &checkpoints.Items[index]
			owner := sandboxtemplate.VersionOwnerReference(checkpoint)
			if owner == nil {
				continue
			}
			if _, selected := uids[string(owner.UID)]; !selected {
				continue
			}
			templates[checkpoint.Name] = struct{}{}
			if checkpoint.Status.CheckpointId != "" {
				artifacts[checkpoint.Status.CheckpointId] = struct{}{}
			}
		}
		pools := &v1alpha1.SandboxSetList{}
		if err := c.List(ctx, pools, client.InNamespace(namespace)); err != nil {
			return nil, templateError(err, "list template build pool references")
		}
		for index := range pools.Items {
			pool := &pools.Items[index]
			if owner := sandboxtemplate.VersionOwnerReference(pool); owner != nil {
				if _, internal := uids[string(owner.UID)]; internal {
					continue
				}
			}
			if pool.Spec.TemplateRef != nil {
				if _, referenced := templates[pool.Spec.TemplateRef.Name]; referenced {
					refSet["SandboxSet/"+namespace+"/"+pool.Name] = struct{}{}
				}
			}
		}
		boxes := &v1alpha1.SandboxList{}
		if err := c.List(ctx, boxes, client.InNamespace(namespace)); err != nil {
			return nil, templateError(err, "list restored Sandbox references")
		}
		for index := range boxes.Items {
			box := &boxes.Items[index]
			if sandboxtemplate.VersionOwnerReference(box) != nil {
				owner := sandboxtemplate.VersionOwnerReference(box)
				if _, internal := uids[string(owner.UID)]; internal {
					continue
				}
			}
			if _, referenced := artifacts[box.Annotations[v1alpha1.AnnotationRestoreFrom]]; referenced {
				refSet["Sandbox/"+namespace+"/"+box.Name] = struct{}{}
			}
		}
	}
	references := make([]string, 0, len(refSet))
	for reference := range refSet {
		references = append(references, reference)
	}
	sort.Strings(references)
	return references, nil
}

func (i *Infra) DeleteTemplateBuild(ctx context.Context, cleanup infra.TemplateCleanup) error {
	c := i.Cache.GetClient()
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		version := &v1alpha1.SandboxTemplate{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: cleanup.Build.Namespace, Name: cleanup.Build.BuildID}, version); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, templateError(err, "get template build %s for deletion", cleanup.Build.BuildID)
		}
		if string(version.UID) != cleanup.Build.UID {
			return false, managererrors.NewError(managererrors.ErrorConflict, "template build %s was replaced", cleanup.Build.BuildID)
		}
		if version.DeletionTimestamp != nil {
			return true, nil
		}
		if cleanup.ID == "" || version.Annotations[sandboxtemplate.CleanupAnnotation] != cleanup.ID {
			// A marker missing from a lagging cache is not proof that cleanup changed.
			if err := c.Patch(ctx, version.DeepCopy(), client.MergeFromWithOptions(version, client.MergeFromWithOptimisticLock{})); err != nil {
				if apierrors.IsConflict(err) {
					return false, nil
				}
				if apierrors.IsNotFound(err) {
					return true, nil
				}
				return false, templateError(err, "confirm template build %s cleanup", cleanup.Build.BuildID)
			}
			return false, managererrors.NewError(managererrors.ErrorConflict, "template build %s cleanup changed", cleanup.Build.BuildID)
		}
		uid, rv := types.UID(cleanup.Build.UID), version.ResourceVersion
		if err := c.Delete(ctx, version, client.Preconditions{UID: &uid, ResourceVersion: &rv}, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			if apierrors.IsConflict(err) {
				return false, nil
			}
			return false, templateError(err, "delete template build %s", cleanup.Build.BuildID)
		}
		return true, nil
	})
	if wait.Interrupted(err) {
		return templateError(err, "delete template build %s", cleanup.Build.BuildID)
	}
	return err
}
