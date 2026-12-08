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
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
)

const (
	tagGroupsAssignmentLimitDefault = 6
	tagGroupsAssignmentLimitMax     = 25
	tagGroupsLimitDefault           = 25
	tagGroupsLimitMax               = 100
	tagAssignmentsLimitDefault      = 50
	tagAssignmentsLimitMax          = 100
)

// AssignTemplateTags resolves the request target — a plain name selects its
// latest-created Ready Build, "name:tag" restricts the selection to the
// tag's holders — and assigns the requested tags to that Build.
func (sc *Controller) AssignTemplateTags(r *http.Request) (web.ApiResponse[models.AssignedTemplateTags], *web.ApiError) {
	var response web.ApiResponse[models.AssignedTemplateTags]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	var request models.AssignTemplateTagsRequest
	if apiErr := decodeTemplateRequest(r, &request); apiErr != nil {
		return response, apiErr
	}
	name, tag, apiErr := templateRef(request.Target)
	if apiErr != nil {
		return response, apiErr
	}
	tags, apiErr := templateRequestTags(request.Tags)
	if apiErr != nil {
		return response, apiErr
	}
	if len(tags) == 0 {
		return response, badRequest("no tags to assign")
	}
	build, err := sc.manager.AssignTemplateTags(r.Context(), sc.templateNamespace(user), name, tag, tags)
	if err != nil {
		return response, templateAPIError(err)
	}
	return web.ApiResponse[models.AssignedTemplateTags]{Code: http.StatusCreated, Body: models.AssignedTemplateTags{
		Tags: slices.Sorted(maps.Keys(build.Tags)), BuildID: build.BuildID,
	}}, nil
}

// RemoveTemplateTags removes the named tags from every Build of the
// template name.
func (sc *Controller) RemoveTemplateTags(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	var response web.ApiResponse[struct{}]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	var request models.DeleteTemplateTagsRequest
	if apiErr := decodeTemplateRequest(r, &request); apiErr != nil {
		return response, apiErr
	}
	name, tag, apiErr := templateRef(request.Name)
	if apiErr != nil {
		return response, apiErr
	}
	if tag != "" {
		return response, badRequest("remove request name must not carry a tag")
	}
	tags, apiErr := templateRequestTags(request.Tags)
	if apiErr != nil {
		return response, apiErr
	}
	if len(tags) == 0 {
		return response, badRequest("no tags to remove")
	}
	if err := sc.manager.RemoveTemplateTags(r.Context(), sc.templateNamespace(user), name, tags); err != nil {
		return response, templateAPIError(err)
	}
	return web.ApiResponse[struct{}]{Code: http.StatusNoContent, EmptyBody: true}, nil
}

// GetTemplateTagList serves the three-segment /templates/{templateID}/tags
// listing. It exists only to route around the ServeMux specificity tie with
// the /templates/aliases/{alias} pattern; "aliases" is a reserved template
// name, so the shared path /templates/aliases/tags always answers the alias
// route.
func (sc *Controller) GetTemplateTagList(r *http.Request) (web.ApiResponse[[]models.TemplateTag], *web.ApiError) {
	if r.PathValue("qualifier") != "tags" {
		return web.ApiResponse[[]models.TemplateTag]{}, &web.ApiError{Code: http.StatusNotFound, Message: "template route not found"}
	}
	return sc.ListTemplateTags(r)
}

// ListTemplateTags returns one entry per held tag per Build, whether or not
// that Build is Ready.
func (sc *Controller) ListTemplateTags(r *http.Request) (web.ApiResponse[[]models.TemplateTag], *web.ApiError) {
	var response web.ApiResponse[[]models.TemplateTag]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	name, _, apiErr := templateRef(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	entries, err := sc.manager.ListTemplateTags(r.Context(), sc.templateNamespace(user), name)
	if err != nil {
		return response, templateAPIError(err)
	}
	body := make([]models.TemplateTag, 0, len(entries))
	for _, entry := range entries {
		body = append(body, models.TemplateTag{Tag: entry.Tag, BuildID: entry.BuildID, CreatedAt: entry.AssignedAt})
	}
	return web.ApiResponse[[]models.TemplateTag]{Code: http.StatusOK, Body: body}, nil
}

// tagGroupSort orders tag groups in the display order one sort selects.
type tagGroupSort struct {
	name string
	// before reports whether group a displays before group b.
	before func(a, b infra.TemplateTagGroup) bool
}

func groupLatestAssignment(group infra.TemplateTagGroup) time.Time {
	if len(group.Assignments) == 0 {
		return time.Time{}
	}
	return group.Assignments[0].AssignedAt
}

// templateTagGroupSorts holds the supported sorts. The cursor position is a
// synthetic group, so "displays strictly after the cursor" is one call to
// before regardless of direction.
var templateTagGroupSorts = map[string]tagGroupSort{
	"latest_desc": {before: func(a, b infra.TemplateTagGroup) bool {
		latestA, latestB := groupLatestAssignment(a), groupLatestAssignment(b)
		if !latestA.Equal(latestB) {
			return latestA.After(latestB)
		}
		return a.Tag < b.Tag
	}},
	"latest_asc": {before: func(a, b infra.TemplateTagGroup) bool {
		latestA, latestB := groupLatestAssignment(a), groupLatestAssignment(b)
		if !latestA.Equal(latestB) {
			return latestA.Before(latestB)
		}
		return a.Tag < b.Tag
	}},
	"name_asc":  {before: func(a, b infra.TemplateTagGroup) bool { return a.Tag < b.Tag }},
	"name_desc": {before: func(a, b infra.TemplateTagGroup) bool { return a.Tag > b.Tag }},
}

// ListTemplateTagGroups lists the template's ready tags with their most
// recent ready assignments, keyset-paginated over tags.
func (sc *Controller) ListTemplateTagGroups(r *http.Request) (web.ApiResponse[models.TemplateTagGroupsResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagGroupsResponse]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	name, _, apiErr := templateRef(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	paging, apiErr := parseTemplateTagGroupsQuery(r.URL.RawQuery)
	if apiErr != nil {
		return response, apiErr
	}
	groups, err := sc.manager.ListTemplateTagGroups(r.Context(), sc.templateNamespace(user), name)
	if err != nil {
		return response, templateAPIError(err)
	}
	if paging.search != "" {
		groups = slices.DeleteFunc(groups, func(group infra.TemplateTagGroup) bool {
			return !strings.Contains(group.Tag, paging.search)
		})
	}
	order := templateTagGroupSorts[paging.sort]
	slices.SortStableFunc(groups, func(a, b infra.TemplateTagGroup) int {
		if order.before(a, b) {
			return -1
		}
		if order.before(b, a) {
			return 1
		}
		return 0
	})
	if paging.cursor != nil {
		cursor := infra.TemplateTagGroup{Tag: paging.cursor.tag, Assignments: []infra.TemplateTagAssignment{{AssignedAt: paging.cursor.assignedAt}}}
		groups = slices.DeleteFunc(groups, func(group infra.TemplateTagGroup) bool {
			return !order.before(cursor, group)
		})
	}
	more := len(groups) > paging.tagsLimit
	if more {
		groups = groups[:paging.tagsLimit]
	}
	body := models.TemplateTagGroupsResponse{Tags: make([]models.TemplateTagGroup, 0, len(groups))}
	for _, group := range groups {
		assignments := group.Assignments
		hasMore := len(assignments) > paging.assignmentLimit
		if hasMore {
			assignments = assignments[:paging.assignmentLimit]
		}
		body.Tags = append(body.Tags, models.TemplateTagGroup{
			Tag: group.Tag, Assignments: convertTagAssignments(assignments), HasMore: hasMore,
		})
	}
	if more && len(body.Tags) > 0 {
		last := groups[len(groups)-1]
		cursor := fmt.Sprintf("%s|%s|%s", paging.sort, groupLatestAssignment(last).Format(time.RFC3339Nano), last.Tag)
		body.NextCursor = &cursor
	}
	return web.ApiResponse[models.TemplateTagGroupsResponse]{Code: http.StatusOK, Body: body}, nil
}

// CountTemplateTags returns the number of distinct ready tags.
func (sc *Controller) CountTemplateTags(r *http.Request) (web.ApiResponse[models.TemplateTagsCountResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagsCountResponse]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	name, _, apiErr := templateRef(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	total, err := sc.manager.CountTemplateTags(r.Context(), sc.templateNamespace(user), name)
	if err != nil {
		return response, templateAPIError(err)
	}
	return web.ApiResponse[models.TemplateTagsCountResponse]{Code: http.StatusOK, Body: models.TemplateTagsCountResponse{Total: total}}, nil
}

// TemplateTagExists reports whether the tag has at least one ready
// assignment and echoes the normalized tag.
func (sc *Controller) TemplateTagExists(r *http.Request) (web.ApiResponse[models.TemplateTagExistsResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagExistsResponse]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	name, _, apiErr := templateRef(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	tag, apiErr := singleTagQuery(r.URL.RawQuery)
	if apiErr != nil {
		return response, apiErr
	}
	exists, err := sc.manager.TemplateTagExists(r.Context(), sc.templateNamespace(user), name, tag)
	if err != nil {
		return response, templateAPIError(err)
	}
	return web.ApiResponse[models.TemplateTagExistsResponse]{Code: http.StatusOK, Body: models.TemplateTagExistsResponse{Exists: exists, NormalizedTag: tag}}, nil
}

// ListTemplateTagAssignments lists one tag's ready assignments, latest
// first, with keyset cursor pagination.
func (sc *Controller) ListTemplateTagAssignments(r *http.Request) (web.ApiResponse[models.TemplateTagAssignmentsResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagAssignmentsResponse]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	name, _, apiErr := templateRef(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	paging, apiErr := parseTemplateTagAssignmentsQuery(r.URL.RawQuery)
	if apiErr != nil {
		return response, apiErr
	}
	assignments, err := sc.manager.ListTemplateTagAssignments(r.Context(), sc.templateNamespace(user), name, r.PathValue("tag"))
	if err != nil {
		return response, templateAPIError(err)
	}
	if paging.cursor != nil {
		cursor := infra.TemplateTagAssignment{AssignmentID: paging.cursor.assignmentID, AssignedAt: paging.cursor.assignedAt}
		// The manager returns assignments latest first, so a displayed item
		// sorts strictly after the cursor when the cursor displays before it.
		assignments = slices.DeleteFunc(assignments, func(assignment infra.TemplateTagAssignment) bool {
			return !tagAssignmentBefore(cursor, assignment)
		})
	}
	more := len(assignments) > paging.limit
	if more {
		assignments = assignments[:paging.limit]
	}
	body := models.TemplateTagAssignmentsResponse{Data: convertTagAssignments(assignments)}
	if more && len(body.Data) > 0 {
		last := assignments[len(assignments)-1]
		cursor := fmt.Sprintf("%s|%s", last.AssignedAt.Format(time.RFC3339Nano), last.AssignmentID)
		body.NextCursor = &cursor
	}
	return web.ApiResponse[models.TemplateTagAssignmentsResponse]{Code: http.StatusOK, Body: body}, nil
}

// tagAssignmentBefore orders assignments latest first; equal assignment
// times break the tie by descending assignment ID.
func tagAssignmentBefore(a, b infra.TemplateTagAssignment) bool {
	if !a.AssignedAt.Equal(b.AssignedAt) {
		return a.AssignedAt.After(b.AssignedAt)
	}
	return a.AssignmentID > b.AssignmentID
}

func convertTagAssignments(assignments []infra.TemplateTagAssignment) []models.TemplateTagAssignment {
	converted := make([]models.TemplateTagAssignment, 0, len(assignments))
	for _, assignment := range assignments {
		converted = append(converted, models.TemplateTagAssignment{
			AssignmentID: assignment.AssignmentID, BuildID: assignment.BuildID,
			AssignedAt: assignment.AssignedAt, BuildCreatedAt: assignment.BuildCreatedAt,
			BuildFinishedAt: assignment.BuildFinishedAt,
		})
	}
	return converted
}

type templateTagGroupsPaging struct {
	assignmentLimit int
	tagsLimit       int
	search          string
	sort            string
	cursor          *templateTagGroupsCursor
}

type templateTagGroupsCursor struct {
	assignedAt time.Time
	tag        string
}

func parseTemplateTagGroupsQuery(raw string) (templateTagGroupsPaging, *web.ApiError) {
	paging := templateTagGroupsPaging{assignmentLimit: tagGroupsAssignmentLimitDefault, tagsLimit: tagGroupsLimitDefault, sort: "latest_desc"}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return paging, badRequest("invalid tag groups query")
	}
	allowed := map[string]struct{}{"assignmentLimit": {}, "tagsLimit": {}, "tagsCursor": {}, "search": {}, "sort": {}}
	for name, occurrences := range values {
		if _, ok := allowed[name]; !ok {
			return paging, badRequest("query %s is not supported", name)
		}
		if len(occurrences) != 1 {
			return paging, badRequest("query %s must occur once", name)
		}
	}
	paging.assignmentLimit, err = tagQueryLimit(values, "assignmentLimit", tagGroupsAssignmentLimitDefault, tagGroupsAssignmentLimitMax)
	if err != nil {
		return paging, badRequest("assignmentLimit %s is invalid", values.Get("assignmentLimit"))
	}
	paging.tagsLimit, err = tagQueryLimit(values, "tagsLimit", tagGroupsLimitDefault, tagGroupsLimitMax)
	if err != nil {
		return paging, badRequest("tagsLimit %s is invalid", values.Get("tagsLimit"))
	}
	if search := values.Get("search"); search != "" {
		if len(search) > 64 || strings.ContainsFunc(search, func(char rune) bool {
			return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyz0123456789._-", char)
		}) {
			return paging, badRequest("search must be a substring filter of lowercase letters, digits, dots, underscores, and hyphens")
		}
		paging.search = search
	}
	if sort := values.Get("sort"); sort != "" {
		if _, ok := templateTagGroupSorts[sort]; !ok {
			return paging, badRequest("sort must be latest_desc, latest_asc, name_asc, or name_desc")
		}
		paging.sort = sort
	}
	if rawCursor := values.Get("tagsCursor"); rawCursor != "" {
		cursor, apiErr := parseTemplateTagGroupsCursor(rawCursor, paging.sort)
		if apiErr != nil {
			return paging, apiErr
		}
		paging.cursor = &cursor
	}
	return paging, nil
}

func parseTemplateTagGroupsCursor(raw, sort string) (templateTagGroupsCursor, *web.ApiError) {
	parts := strings.SplitN(raw, "|", 3)
	if len(parts) != 3 || parts[0] != sort {
		return templateTagGroupsCursor{}, badRequest("tagsCursor must carry the request's sort, an RFC3339 timestamp, and a tag")
	}
	assignedAt, err := time.Parse(time.RFC3339Nano, parts[1])
	if err != nil {
		return templateTagGroupsCursor{}, badRequest("tagsCursor must carry an RFC3339 timestamp")
	}
	if parts[2] == "" {
		return templateTagGroupsCursor{}, badRequest("tagsCursor must carry a tag")
	}
	return templateTagGroupsCursor{assignedAt: assignedAt, tag: parts[2]}, nil
}

type templateTagAssignmentsPaging struct {
	limit  int
	cursor *templateTagAssignmentsCursor
}

type templateTagAssignmentsCursor struct {
	assignedAt   time.Time
	assignmentID string
}

func parseTemplateTagAssignmentsQuery(raw string) (templateTagAssignmentsPaging, *web.ApiError) {
	paging := templateTagAssignmentsPaging{limit: tagAssignmentsLimitDefault}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return paging, badRequest("invalid tag assignments query")
	}
	for name, occurrences := range values {
		if name != "cursor" && name != "limit" {
			return paging, badRequest("query %s is not supported", name)
		}
		if len(occurrences) != 1 {
			return paging, badRequest("query %s must occur once", name)
		}
	}
	paging.limit, err = tagQueryLimit(values, "limit", tagAssignmentsLimitDefault, tagAssignmentsLimitMax)
	if err != nil {
		return paging, badRequest("limit %s is invalid", values.Get("limit"))
	}
	if rawCursor := values.Get("cursor"); rawCursor != "" {
		parts := strings.SplitN(rawCursor, "|", 2)
		if len(parts) != 2 {
			return paging, badRequest("cursor must carry an RFC3339 timestamp and an assignment ID")
		}
		assignedAt, err := time.Parse(time.RFC3339Nano, parts[0])
		if err != nil {
			return paging, badRequest("cursor must carry an RFC3339 timestamp")
		}
		if parts[1] == "" {
			return paging, badRequest("cursor must carry an assignment ID")
		}
		paging.cursor = &templateTagAssignmentsCursor{assignedAt: assignedAt, assignmentID: parts[1]}
	}
	return paging, nil
}

// singleTagQuery returns the required, single-valued tag query parameter.
func singleTagQuery(raw string) (string, *web.ApiError) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return "", badRequest("invalid tag existence query")
	}
	for name, occurrences := range values {
		if name != "tag" {
			return "", badRequest("query %s is not supported", name)
		}
		if len(occurrences) != 1 {
			return "", badRequest("query tag must occur once")
		}
	}
	tag := values.Get("tag")
	if tag == "" {
		return "", badRequest("query tag must not be empty")
	}
	return tag, nil
}

func tagQueryLimit(values url.Values, name string, fallback, maximum int) (int, error) {
	raw := values.Get(name)
	if raw == "" {
		return fallback, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > maximum {
		return 0, fmt.Errorf("limit %q out of range", raw)
	}
	return limit, nil
}
