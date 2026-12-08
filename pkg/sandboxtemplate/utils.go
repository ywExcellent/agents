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

package sandboxtemplate

import (
	"encoding/json"
	"time"

	api "github.com/openkruise/agents/api/v1alpha1"
)

// BuildContainerName names the business container that a template Build
// provisions and captures. The E2B protocol carries no container name, so
// the manager stamps the generated pod template with this fixed name, and
// the controller and Checkpoint spec share it as their contract.
const BuildContainerName = "business"

// ExecutionIdentityAnnotation stores the execution identity of the build
// worker on the Version, in the E2B key domain.
const ExecutionIdentityAnnotation = api.E2BPrefix + "template-execution-identity"

// BuildIDPrefix starts every generated template Build ID.
const BuildIDPrefix = "st-"

// CleanupAnnotation stores the pending template-name deletion operation ID
// that gates a Version and scopes rollback.
const CleanupAnnotation = "agents.kruise.io/template-cleanup"

// TemplateTagsAnnotation stores the tags a Build holds, as a JSON object
// mapping each free-form tag to its assignment time. Tags live outside the
// frozen Spec: moving a tag only patches this annotation.
const TemplateTagsAnnotation = api.E2BPrefix + "template-tags"

// TemplateTags parses the tag annotation of a Build Version. A missing or
// malformed annotation reads as no tags; only Manager-side paths write it.
func TemplateTags(v *api.SandboxTemplate) map[string]time.Time {
	if v == nil || v.Annotations[TemplateTagsAnnotation] == "" {
		return nil
	}
	var tags map[string]time.Time
	if err := json.Unmarshal([]byte(v.Annotations[TemplateTagsAnnotation]), &tags); err != nil {
		return nil
	}
	return tags
}

// MarshalTemplateTags serializes tag assignment times for the tag annotation.
// An empty set serializes to the empty string, which TemplateTags reads as no
// tags.
func MarshalTemplateTags(tags map[string]time.Time) (string, error) {
	if len(tags) == 0 {
		return "", nil
	}
	encoded, err := json.Marshal(tags)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func IsBuildVersion(v *api.SandboxTemplate) bool {
	return v != nil && v.Labels[api.LabelTemplateName] != ""
}

// IsSubmitted reports whether any regular container has an image.
// Submission writes exactly that image, so it is the marker between a
// reserved Draft and a submitted definition. Init containers are injected
// by the runtime and infra layers and may exist on an unsubmitted Draft,
// so checking them would misclassify Drafts as submitted.
func IsSubmitted(v *api.SandboxTemplate) bool {
	if v.Spec.Template != nil {
		for _, container := range v.Spec.Template.Spec.Containers {
			if container.Image != "" {
				return true
			}
		}
	}
	return false
}

func IsStaticReady(v *api.SandboxTemplate) bool {
	return v.Status.Phase == api.SandboxTemplatePhaseReady && v.Status.ObservedGeneration == v.Generation && len(v.Status.Artifacts) == 0
}
