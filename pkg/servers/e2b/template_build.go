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
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils"
)

const maxTemplateRequestBytes = 1 << 20

func (sc *Controller) ReserveTemplate(r *http.Request) (web.ApiResponse[models.TemplateRequestResponseV3], *web.ApiError) {
	var response web.ApiResponse[models.TemplateRequestResponseV3]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	runtimes, _, apiErr := templateBuildHeaders(r)
	if apiErr != nil {
		return response, apiErr
	}
	var request models.TemplateBuildRequestV3
	if apiErr := decodeTemplateRequest(r, &request); apiErr != nil {
		return response, apiErr
	}
	name, tag, apiErr := templateRef(request.Name)
	if apiErr != nil {
		return response, apiErr
	}
	if tag != "" {
		return response, badRequest("reserve name must not carry a tag; use the tags field")
	}
	if request.Alias != "" || request.TeamID != "" || request.MinFreeDiskMB != nil {
		return response, badRequest("alias, teamID, and minFreeDiskMb are not supported")
	}
	tags, apiErr := templateRequestTags(request.Tags)
	if apiErr != nil {
		return response, apiErr
	}
	cpu, memory := 1, 1024
	if request.CPUCount != nil {
		cpu = *request.CPUCount
	}
	if request.MemoryMB != nil {
		memory = *request.MemoryMB
	}
	if cpu <= 0 || memory <= 0 {
		return response, badRequest("cpuCount and memoryMB must be positive integers")
	}
	build, err := sc.manager.CreateTemplateBuild(r.Context(), infra.CreateTemplateBuildOptions{
		Namespace: sc.templateNamespace(user), Name: name, CPUCount: int64(cpu), MemoryMB: int64(memory), Runtimes: runtimes, Tags: tags,
	})
	if err != nil {
		return response, templateAPIError(err)
	}
	return web.ApiResponse[models.TemplateRequestResponseV3]{Code: http.StatusAccepted, Body: models.TemplateRequestResponseV3{
		TemplateID: name, BuildID: build.BuildID, Public: false, Names: []string{name}, Tags: templateResponseTags(build.Tags), Aliases: []string{},
	}}, nil
}

func (sc *Controller) GetTemplateFileUpload(r *http.Request) (web.ApiResponse[models.TemplateBuildFileUpload], *web.ApiError) {
	var response web.ApiResponse[models.TemplateBuildFileUpload]
	user := GetUserFromContext(r.Context())
	if sc.keys == nil || user == nil || r.Header.Get(models.HeaderApiKey) == "" {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "Template upload requires API Key authentication"}
	}
	if _, _, apiErr := templateBuildHeaders(r); apiErr != nil {
		return response, apiErr
	}
	name, apiErr := templateName(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	hash := r.PathValue("hash")
	if !sandboxtemplate.ValidFilesHash(hash) || r.URL.RawQuery != "" {
		return response, badRequest("files hash must contain 64 lowercase hexadecimal characters and query parameters are not supported")
	}
	domain, apiErr := sc.resolveSandboxDomain(r)
	if apiErr != nil {
		return response, apiErr
	}
	scheme := "http"
	if r.TLS != nil || r.URL.Scheme == "https" {
		scheme = "https"
	}
	if values := r.Header.Values("X-Forwarded-Proto"); len(values) > 0 {
		if len(values) != 1 || values[0] != "http" && values[0] != "https" {
			return response, badRequest("X-Forwarded-Proto must contain one HTTP scheme")
		}
		scheme = values[0]
	}
	sandboxID, accessToken, err := sc.manager.PrepareTemplateUpload(r.Context(), sc.templateNamespace(user), name)
	if err != nil {
		return response, templateAPIError(err)
	}
	address := sc.adapter.ChooseAdapter(r.URL.Path).GetSandboxAddress(domain, sandboxID, utils.RuntimePort)
	endpoint, err := url.Parse(scheme + "://" + address + "/files")
	if err != nil {
		return response, &web.ApiError{Code: http.StatusInternalServerError, Message: "Cannot resolve upload address"}
	}
	endpoint.RawQuery = url.Values{"build-upload": {hash}}.Encode()
	return web.ApiResponse[models.TemplateBuildFileUpload]{
		Code: http.StatusCreated, Headers: map[string]string{"Cache-Control": "no-store"},
		Body: models.TemplateBuildFileUpload{Present: false, URL: endpoint.String(), Headers: map[string]string{"X-Access-Token": accessToken}},
	}, nil
}

func (sc *Controller) SubmitTemplate(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	var response web.ApiResponse[struct{}]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	runtimes, acceleration, apiErr := templateBuildHeaders(r)
	if apiErr != nil {
		return response, apiErr
	}
	name, apiErr := templateName(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	var request models.TemplateBuildStartV2
	if apiErr := decodeTemplateRequest(r, &request); apiErr != nil {
		return response, apiErr
	}
	if request.FromTemplate != nil || request.StartCmd != nil || request.ReadyCmd != nil {
		return response, badRequest("fromTemplate, startCmd, and readyCmd are not supported")
	}
	recipe, apiErr := convertBuildRecipe(request)
	if apiErr != nil {
		return response, apiErr
	}
	var artifactsAcceleration *v1alpha1.ArtifactsAccelerationStrategy
	if acceleration {
		artifactsAcceleration = &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}
	}
	buildID := r.PathValue("buildID")
	if _, err := sc.manager.SubmitTemplateBuild(r.Context(), infra.SubmitTemplateBuildOptions{
		Namespace: sc.templateNamespace(user), Name: name, BuildID: buildID,
		Image: recipe.Image, BuildOptions: &recipe.BuildOptions, ArtifactsAcceleration: artifactsAcceleration, Runtimes: runtimes,
	}); err != nil {
		return response, templateAPIError(err)
	}
	return web.ApiResponse[struct{}]{Code: http.StatusAccepted, EmptyBody: true}, nil
}

func (sc *Controller) GetTemplateBuildStatus(r *http.Request) (web.ApiResponse[models.TemplateBuildInfo], *web.ApiError) {
	var response web.ApiResponse[models.TemplateBuildInfo]
	user := GetUserFromContext(r.Context())
	if user == nil {
		return response, &web.ApiError{Code: http.StatusUnauthorized, Message: "User not found"}
	}
	if _, _, apiErr := templateBuildHeaders(r); apiErr != nil {
		return response, apiErr
	}
	if apiErr := templateStatusQuery(r.URL.RawQuery); apiErr != nil {
		return response, apiErr
	}
	name, apiErr := templateName(r.PathValue("templateID"))
	if apiErr != nil {
		return response, apiErr
	}
	buildID := r.PathValue("buildID")
	build, err := sc.manager.GetTemplateBuild(r.Context(), infra.GetTemplateBuildOptions{
		Namespace: sc.templateNamespace(user), Name: name, BuildID: buildID,
	})
	if err != nil {
		return response, templateAPIError(err)
	}
	body := models.TemplateBuildInfo{TemplateID: name, BuildID: build.BuildID, Status: "waiting", Logs: []string{}, LogEntries: []models.TemplateBuildLogEntry{}}
	if build.Submitted {
		body.Status = "building"
		switch build.Phase {
		case "", string(v1alpha1.SandboxTemplatePhasePending):
			body.Status = "waiting"
		case string(v1alpha1.SandboxTemplatePhaseReady):
			body.Status = "ready"
		case string(v1alpha1.SandboxTemplatePhaseFailed):
			body.Status = "error"
			body.Reason = &models.TemplateBuildFailReason{Message: build.Message, LogEntries: []models.TemplateBuildLogEntry{}}
		}
	} else if build.Phase == string(v1alpha1.SandboxTemplatePhaseFailed) {
		body.Status = "error"
		body.Reason = &models.TemplateBuildFailReason{Message: build.Message, LogEntries: []models.TemplateBuildLogEntry{}}
	}
	return web.ApiResponse[models.TemplateBuildInfo]{Code: http.StatusOK, Body: body}, nil
}

func (sc *Controller) templateNamespace(user *models.CreatedTeamAPIKey) string {
	if namespace := sc.getNamespaceOfUser(user); namespace != "" {
		return namespace
	}
	if sc.mgrOpts.SystemNamespace != "" {
		return sc.mgrOpts.SystemNamespace
	}
	return utils.DefaultSandboxDeployNamespace
}

// splitTemplateRef splits a template reference at its first colon: the name
// part cannot contain one because it stays within DNS-label rules, and the
// reserved tag "default" reads as no tag.
func splitTemplateRef(value string) (name, tag string) {
	name, tag, _ = strings.Cut(value, ":")
	if tag == "default" || tag == "" {
		return name, ""
	}
	return name, tag
}

// templateRef validates a template reference: a DNS-label name other than
// the reserved "tags" and "aliases", plus one optional free-form tag.
func templateRef(value string) (name, tag string, apiErr *web.ApiError) {
	name, tag, hasTag := strings.Cut(value, ":")
	if hasTag && tag == "" {
		return "", "", badRequest("template tag must not be empty")
	}
	if tag == "default" {
		tag = ""
	}
	if name == "tags" || name == "aliases" || len(validation.IsDNS1123Label(name)) > 0 {
		return "", "", badRequest("template name must be a DNS label other than tags and aliases")
	}
	return name, tag, nil
}

// templateName returns the validated name of a template reference, ignoring
// any tag it carries.
func templateName(value string) (string, *web.ApiError) {
	name, _, apiErr := templateRef(value)
	return name, apiErr
}

// templateRequestTags normalizes requested tags: "default" is reserved and
// normalized away, duplicates collapse, and an empty tag is rejected.
func templateRequestTags(requested []string) ([]string, *web.ApiError) {
	tags := make([]string, 0, len(requested))
	for _, tag := range requested {
		if tag == "" {
			return nil, badRequest("template tags must not be empty")
		}
		if tag == "default" {
			continue
		}
		if !slices.Contains(tags, tag) {
			tags = append(tags, tag)
		}
	}
	return tags, nil
}

// templateResponseTags lists a template's tags with "default" always first.
func templateResponseTags(tags map[string]time.Time) []string {
	response := []string{"default"}
	return append(response, slices.Sorted(maps.Keys(tags))...)
}

func templateBuildHeaders(r *http.Request) ([]string, bool, *web.ApiError) {
	var runtimes []string
	var acceleration bool
	for key, values := range r.Header {
		name := strings.ToLower(key)
		if !strings.HasPrefix(name, "x-e2b-kruise-") {
			continue
		}
		if len(values) != 1 {
			return nil, false, badRequest("header %s must occur once", name)
		}
		switch name {
		case "x-e2b-kruise-runtime":
			if len(validation.IsDNS1123Subdomain(values[0])) > 0 {
				return nil, false, badRequest("x-e2b-kruise-runtime must name a runtime")
			}
			runtimes = []string{values[0]}
		case "x-e2b-kruise-image-acceleration":
			if values[0] != "true" && values[0] != "false" {
				return nil, false, badRequest("x-e2b-kruise-image-acceleration must be true or false")
			}
			acceleration = values[0] == "true"
		default:
			return nil, false, badRequest("header %s is not supported", name)
		}
	}
	return runtimes, acceleration, nil
}

func decodeTemplateRequest(r *http.Request, target any) *web.ApiError {
	reader := &io.LimitedReader{R: r.Body, N: maxTemplateRequestBytes + 1}
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return badRequest("invalid template request: %v", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return badRequest("template request must contain exactly one JSON object")
	}
	if reader.N <= 0 {
		return badRequest("template request exceeds the size limit")
	}
	return nil
}

func templateStatusQuery(raw string) *web.ApiError {
	query, err := url.ParseQuery(raw)
	if err != nil {
		return badRequest("invalid build status query")
	}
	for name, values := range query {
		if len(values) != 1 {
			return badRequest("query %s must occur once", name)
		}
		if name == "level" {
			switch values[0] {
			case "debug", "info", "warn", "error":
				continue
			default:
				return badRequest("level must be debug, info, warn, or error")
			}
		}
		value, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil {
			return badRequest("query %s must be an integer", name)
		}
		switch name {
		case "logsOffset":
			if value < 0 {
				return badRequest("logsOffset must not be negative")
			}
		case "limit":
			if value < 0 || value > 100 {
				return badRequest("limit must be between 0 and 100")
			}
		default:
			return badRequest("query %s is not supported", name)
		}
	}
	return nil
}

func templateAPIError(err error) *web.ApiError {
	code := http.StatusInternalServerError
	switch managererrors.GetErrCode(err) {
	case managererrors.ErrorBadRequest:
		code = http.StatusBadRequest
	case managererrors.ErrorConflict:
		code = http.StatusConflict
	case managererrors.ErrorNotFound:
		code = http.StatusNotFound
	case managererrors.ErrorNotAllowed:
		code = http.StatusForbidden
	case managererrors.ErrorUnavailable:
		code = http.StatusServiceUnavailable
	}
	message := "template operation failed"
	if code == http.StatusBadRequest || code == http.StatusConflict || code == http.StatusNotFound {
		message = err.Error()
	}
	return &web.ApiError{Code: code, Message: message}
}
