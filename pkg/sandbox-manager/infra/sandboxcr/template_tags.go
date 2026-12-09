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
	"time"

	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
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
	err := retryBuildMutation(ctx, retry.DefaultBackoff, "assign tags to", opts.BuildID, func(ctx context.Context) error {
		version := &v1alpha1.SandboxTemplate{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: opts.BuildID}, version); err != nil {
			return err
		}
		current := version.Labels[v1alpha1.LabelTemplateName]
		if current == "" || current != opts.Name || version.DeletionTimestamp != nil {
			return managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", opts.BuildID)
		}
		tags := sandboxtemplate.TemplateTags(version)
		if tags == nil {
			tags = make(map[string]time.Time)
		}
		assignedAt, before := time.Now(), len(tags)
		for _, tag := range opts.Tags {
			if _, held := tags[tag]; !held {
				tags[tag] = assignedAt
			}
		}
		desired, err := patchBuildTags(ctx, c, version, tags, before)
		if err != nil {
			return err
		}
		assigned = templateBuildFromVersion(desired)
		if len(tags) != before {
			klog.FromContext(ctx).Info("template tags assigned", "namespace", opts.Namespace, "template", opts.Name, "buildID", opts.BuildID, "tagCount", len(tags)-before)
		}
		return nil
	})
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
	found := false
	for index := range versions {
		version := &versions[index]
		if version.DeletionTimestamp != nil || !sandboxtemplate.IsBuildVersion(version) {
			continue
		}
		found = true
		if err := i.removeTemplateBuildTags(ctx, version, opts.Tags); err != nil {
			result = errors.Join(result, err)
		}
	}
	if !found {
		return managererrors.NewError(managererrors.ErrorNotFound, "template %s not found", opts.Name)
	}
	return result
}

func (i *Infra) removeTemplateBuildTags(ctx context.Context, version *v1alpha1.SandboxTemplate, tags []string) error {
	c := i.Cache.GetClient()
	return retryBuildMutation(ctx, retry.DefaultBackoff, "remove tags from", version.Name, func(ctx context.Context) error {
		current := &v1alpha1.SandboxTemplate{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(version), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != version.UID || current.DeletionTimestamp != nil {
			return nil
		}
		held := sandboxtemplate.TemplateTags(current)
		before := len(held)
		for _, tag := range tags {
			delete(held, tag)
		}
		if _, err := patchBuildTags(ctx, c, current, held, before); err != nil {
			return client.IgnoreNotFound(err)
		}
		if len(held) != before {
			klog.FromContext(ctx).Info("template tags removed", "namespace", version.Namespace, "buildID", version.Name, "tagCount", before-len(held))
		}
		return nil
	})
}

// Assignment and removal only change membership, so a size change determines
// whether the annotation needs rewriting. Even a no-op must check the RV.
func patchBuildTags(ctx context.Context, c client.Client, version *v1alpha1.SandboxTemplate, tags map[string]time.Time, before int) (*v1alpha1.SandboxTemplate, error) {
	desired := version.DeepCopy()
	if len(tags) != before {
		encoded, err := sandboxtemplate.MarshalTemplateTags(tags)
		if err != nil {
			return nil, managererrors.WrapError(managererrors.ErrorBadRequest, err, "encode template build %s tags", version.Name)
		}
		if encoded == "" {
			delete(desired.Annotations, sandboxtemplate.TemplateTagsAnnotation)
		} else {
			if desired.Annotations == nil {
				desired.Annotations = make(map[string]string)
			}
			desired.Annotations[sandboxtemplate.TemplateTagsAnnotation] = encoded
		}
	}
	return desired, patchBuild(ctx, c, version, desired)
}
