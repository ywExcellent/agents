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
	"context"
	"errors"
	"sort"

	"github.com/google/uuid"
	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// ListTemplateCatalog includes groups that have not yet produced a Ready Build.
func (m *SandboxManager) ListTemplateCatalog(ctx context.Context, namespace string) ([]infra.TemplateEntry, error) {
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace)
	if err != nil {
		return nil, err
	}
	groups := make(map[[2]string]infra.TemplateEntry)
	for _, build := range builds {
		if build.Deleting || build.Name == "" {
			continue
		}
		key := [2]string{build.Namespace, build.Name}
		entry := groups[key]
		if entry.BuildCount == 0 || catalogBuildPreferred(build, entry.Build) {
			entry.Build = build
		}
		entry.BuildCount++
		groups[key] = entry
	}
	entries := make([]infra.TemplateEntry, 0, len(groups))
	for _, entry := range groups {
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].Build.Name != entries[b].Build.Name {
			return entries[a].Build.Name < entries[b].Build.Name
		}
		return entries[a].Build.Namespace < entries[b].Build.Namespace
	})
	return entries, nil
}

func catalogBuildPreferred(candidate, current infra.TemplateBuild) bool {
	candidateReady := candidate.Submitted && candidate.Phase == string(v1alpha1.SandboxTemplatePhaseReady)
	currentReady := current.Submitted && current.Phase == string(v1alpha1.SandboxTemplatePhaseReady)
	if candidateReady != currentReady {
		return candidateReady
	}
	return candidate.CreatedAt.After(current.CreatedAt) || candidate.CreatedAt.Equal(current.CreatedAt) && candidate.BuildID > current.BuildID
}

// GetCatalogTemplate uses the same Ready selection and ambiguity policy as
// delivery; a non-empty tag restricts the selection to that tag's holders.
func (m *SandboxManager) GetCatalogTemplate(ctx context.Context, poolNamespace, namespace, name, tag string) (*infra.TemplateEntry, error) {
	build, err := m.ResolveTemplateBuild(ctx, poolNamespace, infra.ResolveTemplateBuildOptions{Namespace: namespace, Name: name, Tag: tag})
	if err != nil || build == nil {
		return nil, err
	}
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace)
	if err != nil {
		return nil, err
	}
	entry := &infra.TemplateEntry{Build: *build}
	for _, version := range builds {
		if !version.Deleting && version.Namespace == build.Namespace && version.Name == build.Name {
			entry.BuildCount++
		}
	}
	return entry, nil
}

// catalogBuildSelection pins an exact Build before interpreting a Build-shaped group name.
func catalogBuildSelection(builds []infra.TemplateBuild, id string, includeDeleting bool) []infra.TemplateBuild {
	if id == "" {
		return nil
	}
	if templateBuildIDPattern.MatchString(id) {
		for _, build := range builds {
			if build.BuildID == id {
				if build.Deleting && !includeDeleting {
					return nil
				}
				return []infra.TemplateBuild{build}
			}
		}
	}
	var selected []infra.TemplateBuild
	for _, build := range builds {
		if build.Name == id && (includeDeleting || !build.Deleting) {
			selected = append(selected, build)
		}
	}
	sort.Slice(selected, func(a, b int) bool { return selected[a].BuildID < selected[b].BuildID })
	return selected
}

func (m *SandboxManager) TemplateExists(ctx context.Context, namespace, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace)
	if err != nil {
		return false, err
	}
	return len(catalogBuildSelection(builds, id, false)) > 0, nil
}

// DeleteCatalogTemplate fences a fixed request-time UID set before checking references.
// Accepted deletions and their markers are retained if a later deletion fails.
func (m *SandboxManager) DeleteCatalogTemplate(ctx context.Context, poolNamespace, namespace, id string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace)
	if err != nil {
		return false, err
	}
	selected := catalogBuildSelection(builds, id, true)
	if len(selected) == 0 {
		return false, nil
	}
	hasTemplate, templateErr := m.infra.HasTemplate(ctx, infra.HasTemplateOptions{Namespace: poolNamespace, Name: id})
	if templateErr != nil {
		return false, templateErr
	}
	hasCheckpoint, checkpointErr := m.infra.HasCheckpoint(ctx, infra.HasCheckpointOptions{Namespace: poolNamespace, CheckpointID: id})
	if checkpointErr != nil {
		return false, checkpointErr
	}
	if hasTemplate || hasCheckpoint {
		return true, managererrors.NewError(managererrors.ErrorConflict, "template name %q is ambiguous", id)
	}
	operationID := uuid.NewString()
	cleanups := make([]infra.TemplateCleanup, 0, len(selected))
	rollback := func(cause error) error {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.WithoutCancel(ctx), templateRequestTimeout)
		defer rollbackCancel()
		var rollbackErrors []error
		for _, cleanup := range cleanups {
			if !cleanup.Existing {
				if err := m.infra.CancelTemplateBuildCleanup(rollbackCtx, cleanup); err != nil {
					rollbackErrors = append(rollbackErrors, err)
				}
			}
		}
		if len(rollbackErrors) > 0 {
			return managererrors.WrapError(managererrors.ErrorUnavailable, errors.Join(append([]error{cause}, rollbackErrors...)...), "template cleanup rollback failed")
		}
		return cause
	}
	for _, build := range selected {
		cleanup, err := m.infra.MarkTemplateBuildCleanup(ctx, build, operationID)
		if err != nil {
			return true, rollback(err)
		}
		cleanups = append(cleanups, cleanup)
	}
	references, err := m.infra.TemplateBuildReferences(ctx, selected)
	if err != nil {
		return true, rollback(err)
	}
	if len(references) > 0 {
		return true, rollback(managererrors.NewError(managererrors.ErrorConflict, "template %q is referenced by %v", id, references))
	}
	for _, cleanup := range cleanups {
		if err := m.infra.DeleteTemplateBuild(ctx, cleanup); err != nil {
			return true, err
		}
	}
	return true, nil
}
