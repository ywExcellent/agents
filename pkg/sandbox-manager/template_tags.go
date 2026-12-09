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
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

// ListTemplateTags returns one entry per held tag per Build of the template
// name, whether or not that Build is Ready. A name without non-deleting
// Builds reads as not found.
func (m *SandboxManager) ListTemplateTags(ctx context.Context, namespace, name string) ([]infra.TemplateTagEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := m.templateGroupBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	entries := make([]infra.TemplateTagEntry, 0, len(builds))
	for _, build := range builds {
		for tag, assignedAt := range build.Tags {
			entries = append(entries, infra.TemplateTagEntry{Tag: tag, BuildID: build.BuildID, AssignedAt: assignedAt})
		}
	}
	sort.Slice(entries, func(a, b int) bool {
		if entries[a].Tag != entries[b].Tag {
			return entries[a].Tag < entries[b].Tag
		}
		return entries[a].BuildID < entries[b].BuildID
	})
	return entries, nil
}

// ListTemplateTagGroups returns one group per ready tag, each carrying its
// ready assignments, latest first.
func (m *SandboxManager) ListTemplateTagGroups(ctx context.Context, namespace, name string) ([]infra.TemplateTagGroup, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := m.templateGroupBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	assignmentsByTag := make(map[string][]infra.TemplateTagAssignment)
	for _, build := range builds {
		if !build.Deliverable {
			continue
		}
		for tag, assignedAt := range build.Tags {
			assignmentsByTag[tag] = append(assignmentsByTag[tag], tagAssignment(build, tag, assignedAt))
		}
	}
	for _, assignments := range assignmentsByTag {
		slices.SortFunc(assignments, infra.CompareTemplateTagAssignments)
	}
	tags := slices.Sorted(maps.Keys(assignmentsByTag))
	groups := make([]infra.TemplateTagGroup, 0, len(tags))
	for _, tag := range tags {
		groups = append(groups, infra.TemplateTagGroup{Tag: tag, Assignments: assignmentsByTag[tag]})
	}
	return groups, nil
}

// CountTemplateTags returns the number of distinct ready tags.
func (m *SandboxManager) CountTemplateTags(ctx context.Context, namespace, name string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := m.templateGroupBuilds(ctx, namespace, name)
	if err != nil {
		return 0, err
	}
	tags := make(map[string]struct{})
	for _, build := range builds {
		if build.Deliverable {
			for tag := range build.Tags {
				tags[tag] = struct{}{}
			}
		}
	}
	return len(tags), nil
}

// TemplateTagExists reports whether the tag has at least one ready
// assignment and echoes the stored tag.
func (m *SandboxManager) TemplateTagExists(ctx context.Context, namespace, name, tag string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := m.templateGroupBuilds(ctx, namespace, name)
	if err != nil {
		return false, err
	}
	for _, build := range builds {
		if _, held := build.Tags[tag]; held && build.Deliverable {
			return true, nil
		}
	}
	return false, nil
}

// ListTemplateTagAssignments returns the tag's ready assignments, latest
// first. An empty result means the tag has no ready holder.
func (m *SandboxManager) ListTemplateTagAssignments(ctx context.Context, namespace, name, tag string) ([]infra.TemplateTagAssignment, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	builds, err := m.templateGroupBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	var assignments []infra.TemplateTagAssignment
	for _, build := range builds {
		if assignedAt, held := build.Tags[tag]; held && build.Deliverable {
			assignments = append(assignments, tagAssignment(build, tag, assignedAt))
		}
	}
	slices.SortFunc(assignments, infra.CompareTemplateTagAssignments)
	return assignments, nil
}

func tagAssignment(build infra.TemplateBuild, tag string, assignedAt time.Time) infra.TemplateTagAssignment {
	return infra.TemplateTagAssignment{
		AssignmentID: templateTagAssignmentID(build.UID, tag),
		BuildID:      build.BuildID, AssignedAt: assignedAt,
		BuildCreatedAt: build.CreatedAt, BuildFinishedAt: build.FinishedAt,
	}
}

// AssignTemplateTags resolves the target — a plain name selects its
// latest-created Ready Build, "name:tag" restricts the selection to the
// tag's holders — and merges the tags into that Build's annotation.
func (m *SandboxManager) AssignTemplateTags(ctx context.Context, namespace, name, tag string, tags []string) (infra.TemplateBuild, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if len(tags) == 0 {
		return infra.TemplateBuild{}, managererrors.NewError(managererrors.ErrorBadRequest, "no tags to assign")
	}
	build, err := m.infra.ResolveTemplateBuild(ctx, infra.ResolveTemplateBuildOptions{Namespace: namespace, Name: name, Tag: tag})
	if err != nil {
		return infra.TemplateBuild{}, err
	}
	if build == nil {
		return infra.TemplateBuild{}, managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build", name)
	}
	return m.infra.AssignTemplateBuildTags(ctx, infra.AssignTemplateBuildTagsOptions{
		Namespace: namespace, Name: name, BuildID: build.BuildID, Tags: tags,
	})
}

// RemoveTemplateTags deletes the named tags from every non-deleting Build
// of the template name.
func (m *SandboxManager) RemoveTemplateTags(ctx context.Context, namespace, name string, tags []string) error {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if len(tags) == 0 {
		return managererrors.NewError(managererrors.ErrorBadRequest, "no tags to remove")
	}
	return m.infra.RemoveTemplateBuildTags(ctx, infra.RemoveTemplateBuildTagsOptions{Namespace: namespace, Name: name, Tags: tags})
}

// templateGroupBuilds returns the name's non-deleting Builds; an empty group
// reads as not found, matching the tag routes' template existence policy.
func (m *SandboxManager) templateGroupBuilds(ctx context.Context, namespace, name string) ([]infra.TemplateBuild, error) {
	if name == "" {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template name is empty")
	}
	builds, err := m.infra.ListTemplateBuilds(ctx, namespace, name)
	if err != nil {
		return nil, err
	}
	group := slices.DeleteFunc(builds, func(build infra.TemplateBuild) bool { return build.Deleting })
	if len(group) == 0 {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s not found", name)
	}
	return group, nil
}

// templateTagAssignmentID derives a stable assignment ID from the Build UID
// and the tag, so repeated listings of the same assignment agree.
func templateTagAssignmentID(uid, tag string) string {
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(uid+"\x00"+tag)).String()
}
