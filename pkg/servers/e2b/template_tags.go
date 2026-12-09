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
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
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
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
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
		return response, templateAPIError(r.Context(), err)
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
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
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
		return response, templateAPIError(r.Context(), err)
	}
	return web.ApiResponse[struct{}]{Code: http.StatusNoContent, EmptyBody: true}, nil
}

// GetTemplateCollection serves the three-segment tags and builds listings.
// It exists only to route around the ServeMux specificity tie with
// the /templates/aliases/{alias} pattern; "aliases" is a reserved template
// name, so the shared path /templates/aliases/tags always answers the alias
// route.
func (sc *Controller) GetTemplateCollection(r *http.Request) (web.ApiResponse[any], *web.ApiError) {
	switch r.PathValue("qualifier") {
	case "tags":
		resp, err := sc.ListTemplateTags(r)
		return web.ApiResponse[any]{Code: resp.Code, Body: resp.Body, Headers: resp.Headers}, err
	case "builds":
		resp, err := sc.ListTemplateBuilds(r)
		return web.ApiResponse[any]{Code: resp.Code, Body: resp.Body, Headers: resp.Headers}, err
	default:
		return web.ApiResponse[any]{}, &web.ApiError{Code: http.StatusNotFound, Message: "template route not found"}
	}
}

func (sc *Controller) templateTagScope(r *http.Request) (string, string, *web.ApiError) {
	user := GetUserFromContext(r.Context())
	if user == nil {
		return "", "", &web.ApiError{Code: http.StatusUnauthorized, Message: msgUserNotFound}
	}
	name, _, apiErr := templateRef(r.PathValue("templateID"))
	return sc.templateNamespace(user), name, apiErr
}

// ListTemplateTags returns one entry per held tag per Build, whether or not
// that Build is Ready.
func (sc *Controller) ListTemplateTags(r *http.Request) (web.ApiResponse[[]models.TemplateTag], *web.ApiError) {
	var response web.ApiResponse[[]models.TemplateTag]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	entries, err := sc.manager.ListTemplateTags(r.Context(), namespace, name)
	if err != nil {
		return response, templateAPIError(r.Context(), err)
	}
	body := make([]models.TemplateTag, 0, len(entries))
	for _, entry := range entries {
		body = append(body, models.TemplateTag{Tag: entry.Tag, BuildID: entry.BuildID, CreatedAt: entry.AssignedAt})
	}
	return web.ApiResponse[[]models.TemplateTag]{Code: http.StatusOK, Body: body}, nil
}

// Both returned groups and pagination cursors contain at least one assignment.
func groupLatestAssignment(group infra.TemplateTagGroup) time.Time {
	return group.Assignments[0].AssignedAt
}

func compareTagGroupsByLatest(a, b infra.TemplateTagGroup, descending bool) int {
	order := groupLatestAssignment(a).Compare(groupLatestAssignment(b))
	if order == 0 {
		return cmp.Compare(a.Tag, b.Tag)
	}
	if descending {
		return -order
	}
	return order
}

var templateTagGroupSorts = map[string]func(a, b infra.TemplateTagGroup) int{
	"latest_desc": func(a, b infra.TemplateTagGroup) int { return compareTagGroupsByLatest(a, b, true) },
	"latest_asc":  func(a, b infra.TemplateTagGroup) int { return compareTagGroupsByLatest(a, b, false) },
	"name_asc":    func(a, b infra.TemplateTagGroup) int { return cmp.Compare(a.Tag, b.Tag) },
	"name_desc":   func(a, b infra.TemplateTagGroup) int { return cmp.Compare(b.Tag, a.Tag) },
}

// ListTemplateTagGroups lists the template's ready tags with their most
// recent ready assignments, keyset-paginated over tags.
func (sc *Controller) ListTemplateTagGroups(r *http.Request) (web.ApiResponse[models.TemplateTagGroupsResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagGroupsResponse]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	paging, apiErr := parseTemplateTagGroupsQuery(r.URL.RawQuery)
	if apiErr != nil {
		return response, apiErr
	}
	groups, err := sc.manager.ListTemplateTagGroups(r.Context(), namespace, name)
	if err != nil {
		return response, templateAPIError(r.Context(), err)
	}
	if paging.search != "" {
		groups = slices.DeleteFunc(groups, func(group infra.TemplateTagGroup) bool {
			return !strings.Contains(group.Tag, paging.search)
		})
	}
	compare := templateTagGroupSorts[paging.sort]
	slices.SortFunc(groups, compare)
	if paging.cursor != nil {
		cursor := infra.TemplateTagGroup{Tag: paging.cursor.tag, Assignments: []infra.TemplateTagAssignment{{AssignedAt: paging.cursor.assignedAt}}}
		start := sort.Search(len(groups), func(index int) bool { return compare(cursor, groups[index]) < 0 })
		groups = groups[start:]
	}
	more := len(groups) > paging.tagsLimit
	groups = groups[:min(len(groups), paging.tagsLimit)]
	body := models.TemplateTagGroupsResponse{Tags: make([]models.TemplateTagGroup, 0, len(groups))}
	for _, group := range groups {
		assignments := group.Assignments[:min(len(group.Assignments), paging.assignmentLimit)]
		hasMore := len(group.Assignments) > paging.assignmentLimit
		body.Tags = append(body.Tags, models.TemplateTagGroup{
			Tag: group.Tag, Assignments: convertTagAssignments(assignments), HasMore: hasMore,
		})
	}
	if more {
		last := groups[len(groups)-1]
		cursor := fmt.Sprintf("%s|%s|%s", paging.sort, groupLatestAssignment(last).Format(time.RFC3339Nano), last.Tag)
		body.NextCursor = &cursor
	}
	return web.ApiResponse[models.TemplateTagGroupsResponse]{Code: http.StatusOK, Body: body}, nil
}

// CountTemplateTags returns the number of distinct ready tags.
func (sc *Controller) CountTemplateTags(r *http.Request) (web.ApiResponse[models.TemplateTagsCountResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagsCountResponse]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	total, err := sc.manager.CountTemplateTags(r.Context(), namespace, name)
	if err != nil {
		return response, templateAPIError(r.Context(), err)
	}
	return web.ApiResponse[models.TemplateTagsCountResponse]{Code: http.StatusOK, Body: models.TemplateTagsCountResponse{Total: total}}, nil
}

// TemplateTagExists reports whether the tag has at least one ready
// assignment and echoes the normalized tag.
func (sc *Controller) TemplateTagExists(r *http.Request) (web.ApiResponse[models.TemplateTagExistsResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagExistsResponse]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	tag, apiErr := singleTagQuery(r.URL.RawQuery)
	if apiErr != nil {
		return response, apiErr
	}
	exists, err := sc.manager.TemplateTagExists(r.Context(), namespace, name, tag)
	if err != nil {
		return response, templateAPIError(r.Context(), err)
	}
	return web.ApiResponse[models.TemplateTagExistsResponse]{Code: http.StatusOK, Body: models.TemplateTagExistsResponse{Exists: exists, NormalizedTag: tag}}, nil
}

// ListTemplateTagAssignments lists one tag's ready assignments, latest
// first, with keyset cursor pagination.
func (sc *Controller) ListTemplateTagAssignments(r *http.Request) (web.ApiResponse[models.TemplateTagAssignmentsResponse], *web.ApiError) {
	var response web.ApiResponse[models.TemplateTagAssignmentsResponse]
	namespace, name, apiErr := sc.templateTagScope(r)
	if apiErr != nil {
		return response, apiErr
	}
	paging, apiErr := parseTemplateTagAssignmentsQuery(r.URL.RawQuery)
	if apiErr != nil {
		return response, apiErr
	}
	assignments, err := sc.manager.ListTemplateTagAssignments(r.Context(), namespace, name, r.PathValue("tag"))
	if err != nil {
		return response, templateAPIError(r.Context(), err)
	}
	if paging.cursor != nil {
		cursor := infra.TemplateTagAssignment{AssignmentID: paging.cursor.assignmentID, AssignedAt: paging.cursor.assignedAt}
		// The manager uses the same ordering as the cursor.
		start := sort.Search(len(assignments), func(index int) bool {
			return infra.CompareTemplateTagAssignments(cursor, assignments[index]) < 0
		})
		assignments = assignments[start:]
	}
	more := len(assignments) > paging.limit
	assignments = assignments[:min(len(assignments), paging.limit)]
	body := models.TemplateTagAssignmentsResponse{Data: convertTagAssignments(assignments)}
	if more {
		last := assignments[len(assignments)-1]
		cursor := fmt.Sprintf("%s|%s", last.AssignedAt.Format(time.RFC3339Nano), last.AssignmentID)
		body.NextCursor = &cursor
	}
	return web.ApiResponse[models.TemplateTagAssignmentsResponse]{Code: http.StatusOK, Body: body}, nil
}

func convertTagAssignments(assignments []infra.TemplateTagAssignment) []models.TemplateTagAssignment {
	converted := make([]models.TemplateTagAssignment, 0, len(assignments))
	for _, assignment := range assignments {
		converted = append(converted, models.TemplateTagAssignment(assignment))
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
	paging := templateTagGroupsPaging{sort: "latest_desc"}
	values, apiErr := parseTemplateQuery(raw, "tag groups", "assignmentLimit", "tagsLimit", "tagsCursor", "search", "sort")
	if apiErr != nil {
		return paging, apiErr
	}
	var err error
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
	var paging templateTagAssignmentsPaging
	values, apiErr := parseTemplateQuery(raw, "tag assignments", "cursor", limitQuery)
	if apiErr != nil {
		return paging, apiErr
	}
	var err error
	paging.limit, err = tagQueryLimit(values, limitQuery, tagAssignmentsLimitDefault, tagAssignmentsLimitMax)
	if err != nil {
		return paging, badRequest("limit %s is invalid", values.Get(limitQuery))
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
	values, apiErr := parseTemplateQuery(raw, "tag existence", "tag")
	if apiErr != nil {
		return "", apiErr
	}
	tag := values.Get("tag")
	if tag == "" {
		return "", badRequest("query tag must not be empty")
	}
	return tag, nil
}

func parseTemplateQuery(raw, kind string, allowed ...string) (url.Values, *web.ApiError) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return nil, badRequest("invalid %s query", kind)
	}
	for name, occurrences := range values {
		if !slices.Contains(allowed, name) {
			return nil, badRequest("query %s is not supported", name)
		}
		if len(occurrences) != 1 {
			return nil, badRequest("query %s must occur once", name)
		}
	}
	return values, nil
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
