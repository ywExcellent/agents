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
	"errors"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

// AssignTemplateBuildTags merges the requested tags into the target Build's
// tag annotation. A tag the Build already holds keeps its assignment time;
// a new tag records the current one. The patch never touches the frozen
// Spec, so it cannot race a concurrent submission's definition check.
func (i *Infra) AssignTemplateBuildTags(ctx context.Context, opts infra.AssignTemplateBuildTagsOptions) (infra.TemplateBuild, error) {
	if len(opts.Tags) == 0 {
		return infra.TemplateBuild{}, managererrors.NewError(managererrors.ErrorBadRequest, "no tags to assign to template build %s", opts.BuildID)
	}
	c := i.Cache.GetClient()
	var assigned infra.TemplateBuild
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		version := &v1alpha1.SandboxTemplate{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: opts.BuildID}, version); err != nil {
			return false, templateError(err, "get template build %s for tag assignment", opts.BuildID)
		}
		current := version.Labels[v1alpha1.LabelTemplateName]
		if current == "" || current != opts.Name || version.DeletionTimestamp != nil || version.Annotations[sandboxtemplate.CleanupAnnotation] != "" {
			return false, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", opts.BuildID)
		}
		tags := sandboxtemplate.TemplateTags(version)
		if tags == nil {
			tags = map[string]time.Time{}
		}
		assignedAt := time.Now()
		changed := false
		for _, tag := range opts.Tags {
			if _, held := tags[tag]; !held {
				tags[tag] = assignedAt
				changed = true
			}
		}
		if !changed {
			assigned = templateBuildFromVersion(version)
			return true, nil
		}
		encoded, err := sandboxtemplate.MarshalTemplateTags(tags)
		if err != nil {
			return false, managererrors.WrapError(managererrors.ErrorBadRequest, err, "encode template build %s tags", opts.BuildID)
		}
		desired := version.DeepCopy()
		if desired.Annotations == nil {
			desired.Annotations = make(map[string]string)
		}
		desired.Annotations[sandboxtemplate.TemplateTagsAnnotation] = encoded
		if err := c.Patch(ctx, desired, client.MergeFromWithOptions(version, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil
			}
			return false, templateError(err, "assign template build %s tags", opts.BuildID)
		}
		assigned = templateBuildFromVersion(desired)
		return true, nil
	})
	if wait.Interrupted(err) {
		return infra.TemplateBuild{}, managererrors.WrapError(managererrors.ErrorUnavailable, err, "template build %s changed during tag assignment", opts.BuildID)
	}
	return assigned, err
}

// RemoveTemplateBuildTags deletes the named tags from every non-deleting
// Build of the template name. Builds without the tags are untouched, so the
// operation is idempotent.
func (i *Infra) RemoveTemplateBuildTags(ctx context.Context, opts infra.RemoveTemplateBuildTagsOptions) error {
	if len(opts.Tags) == 0 {
		return managererrors.NewError(managererrors.ErrorBadRequest, "no tags to remove from template %s", opts.Name)
	}
	versions, err := i.listTemplateBuilds(ctx, opts.Namespace, opts.Name)
	if err != nil {
		return err
	}
	var result error
	for index := range versions {
		version := &versions[index]
		if version.DeletionTimestamp != nil || version.Annotations[sandboxtemplate.CleanupAnnotation] != "" {
			continue
		}
		if err := i.removeTemplateBuildTags(ctx, version, opts.Tags); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (i *Infra) removeTemplateBuildTags(ctx context.Context, version *v1alpha1.SandboxTemplate, tags []string) error {
	c := i.Cache.GetClient()
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		current := &v1alpha1.SandboxTemplate{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(version), current); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, templateError(err, "get template build %s for tag removal", version.Name)
		}
		if current.UID != version.UID || current.DeletionTimestamp != nil {
			return true, nil
		}
		held := sandboxtemplate.TemplateTags(current)
		if held == nil || !slices.ContainsFunc(tags, func(tag string) bool {
			_, ok := held[tag]
			return ok
		}) {
			return true, nil
		}
		desired := current.DeepCopy()
		if remaining := removeTags(held, tags); len(remaining) > 0 {
			encoded, err := sandboxtemplate.MarshalTemplateTags(remaining)
			if err != nil {
				return false, managererrors.WrapError(managererrors.ErrorBadRequest, err, "encode template build %s tags", version.Name)
			}
			desired.Annotations[sandboxtemplate.TemplateTagsAnnotation] = encoded
		} else {
			delete(desired.Annotations, sandboxtemplate.TemplateTagsAnnotation)
		}
		if err := c.Patch(ctx, desired, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil
			}
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, templateError(err, "remove template build %s tags", version.Name)
		}
		return true, nil
	})
	if wait.Interrupted(err) {
		return templateError(err, "remove template build %s tags", version.Name)
	}
	return err
}

func removeTags(held map[string]time.Time, tags []string) map[string]time.Time {
	remaining := make(map[string]time.Time, len(held))
	for tag, assignedAt := range held {
		if !slices.Contains(tags, tag) {
			remaining[tag] = assignedAt
		}
	}
	return remaining
}
