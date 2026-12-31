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
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	api "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/templatebuild"
)

// BuildContainerName names the business container that a template Build
// provisions and captures. The E2B protocol carries no container name, so
// the manager stamps the generated pod template with this fixed name, and
// the controller and Checkpoint spec share it as their contract.
const BuildContainerName = "business"

// BusinessContainer returns the named build container in the pod template, if present.
func BusinessContainer(template *corev1.PodTemplateSpec) *corev1.Container {
	if template != nil {
		for i := range template.Spec.Containers {
			if template.Spec.Containers[i].Name == BuildContainerName {
				return &template.Spec.Containers[i]
			}
		}
	}
	return nil
}

// ExecutionIdentityAnnotation stores the execution identity of the build
// worker on the Version, in the E2B key domain.
const ExecutionIdentityAnnotation = api.E2BPrefix + "template-execution-identity"

// TemplateTagsAnnotation stores the tags a Build holds, as a JSON object
// mapping each tag to its assignment time. Tags live outside the
// frozen Spec: moving a tag only patches this annotation.
const TemplateTagsAnnotation = api.E2BPrefix + "template-tags"

func IsBuildVersion(v *api.SandboxTemplate) bool {
	return v != nil && v.Labels[api.LabelTemplateName] != ""
}

// LatestReservationTime compares all Versions in one template group. A newer Build
// still supersedes older Drafts after submission and while deletion is pending.
func LatestReservationTime(versions []api.SandboxTemplate) time.Time {
	var latest time.Time
	for i := range versions {
		if created := versions[i].CreationTimestamp.Time; created.After(latest) {
			latest = created
		}
	}
	return latest
}

// IsActiveDraftPhase identifies phases in which an unsubmitted Version can accept work.
func IsActiveDraftPhase(phase api.SandboxTemplateBuildPhase) bool {
	return phase == "" || phase == api.SandboxTemplatePhasePending || phase == api.SandboxTemplatePhaseInitializing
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

// LatestReadyBuild selects from one template group. Select before checking
// for a static Build so a newer Checkpoint cannot silently serve an old image.
func LatestReadyBuild(ctx context.Context, versions []api.SandboxTemplate, tag string) *api.SandboxTemplate {
	var selected *api.SandboxTemplate
	var latest time.Time
	for index := range versions {
		version := &versions[index]
		if _, ready := BuildReadiness(version); !ready {
			continue
		}
		at := version.CreationTimestamp.Time
		if tag != "" {
			assigned, held := Tags(ctx, version)[tag]
			if !held {
				continue
			}
			at = assigned
		}
		if selected == nil || templatebuild.IsNewer(at, version.Name, latest, selected.Name) {
			selected, latest = version, at
		}
	}
	return selected
}

// BuildReadiness reports both progress and whether the published result is deliverable.
func BuildReadiness(version *api.SandboxTemplate) (templatebuild.State, bool) {
	status := &version.Status
	switch {
	case status.ObservedGeneration != version.Generation:
		return templatebuild.Pending, false
	case status.Phase == api.SandboxTemplatePhaseFailed:
		return templatebuild.Failed, false
	case status.Phase == "" || status.Phase == api.SandboxTemplatePhasePending || !IsSubmitted(version):
		return templatebuild.Pending, false
	case status.Phase != api.SandboxTemplatePhaseReady:
		return templatebuild.Running, false
	case version.DeletionTimestamp != nil:
		return templatebuild.Ready, false
	case len(status.Artifacts) == 0:
		// Captured definitions must not cold-start from their pre-provisioning image.
		cp, opts := version.Spec.Checkpoint, version.Spec.BuildOptions
		return templatebuild.Ready, (cp == nil || !cp.Enable) && (opts == nil || len(opts.Steps) == 0)
	}
	return templatebuild.Ready, len(status.Artifacts) == 1 &&
		status.Artifacts[0].Type == api.SandboxTemplateArtifactCheckpoint && status.Artifacts[0].Value != ""
}

// Tags parses the tag annotation of a Build Version. A missing or
// malformed annotation reads as no tags; only Manager-side paths write it.
func Tags(ctx context.Context, v *api.SandboxTemplate) map[string]time.Time {
	raw := v.Annotations[TemplateTagsAnnotation]
	if raw == "" {
		return nil
	}
	var tags map[string]time.Time
	if err := json.Unmarshal([]byte(raw), &tags); err != nil {
		// A parse error can include the annotation value.
		logr.FromContextOrDiscard(ctx).V(4).Info("ignoring malformed template tag annotation",
			"namespace", v.Namespace, "template", v.Labels[api.LabelTemplateName], "version", v.Name, "errorType", fmt.Sprintf("%T", err))
		return nil
	}
	return tags
}

const (
	FollowTemplateAnnotation = api.InternalPrefix + "follow-template"
	ManagedByLabel           = api.InternalPrefix + "managed-by"
	TemplateBuildManager     = "template-build"
)

// FollowReference folds an explicit default into the bare template name.
func FollowReference(value string) (name, tag string, err error) {
	name, tag, err = templatebuild.ParseReference(value)
	if tag == "default" {
		return name, "", err
	}
	if err == nil && templatebuild.ValidID(tag) {
		return "", "", fmt.Errorf("use spec.templateRef for a fixed Build ID")
	}
	return name, tag, err
}

// FollowKey compares admitted pool references with delivery requests.
// An exact Build ID can use fixed pools only.
func FollowKey(value string) string {
	name, tag, err := FollowReference(value)
	if err != nil {
		return ""
	}
	return FormatPoolRef(name, tag)
}

// FormatPoolRef joins a normalized template name and optional pool tag.
func FormatPoolRef(name, tag string) string {
	if tag == "" {
		return name
	}
	return name + ":" + tag
}

// FollowName is the name part of an admitted reference, without its tag.
func FollowName(set *api.SandboxSet) string {
	name, _, _ := strings.Cut(set.Annotations[FollowTemplateAnnotation], ":")
	return templatebuild.Normalize(name)
}

// WaitingForBuild also covers a pool whose tag now points at a Checkpoint.
func WaitingForBuild(set *api.SandboxSet) bool {
	return set.Spec.TemplateRef == nil && set.Annotations[FollowTemplateAnnotation] != ""
}

// ScopeLabels omits the Version's grouping label and the temporary worker ID.
func ScopeLabels(labels map[string]string) map[string]string {
	scope := maps.Clone(labels)
	delete(scope, api.LabelTemplateName)
	delete(scope, sandboxid.LabelKey)
	return scope
}

// ManagedPoolName fits arbitrary tag lengths and characters into a stable DNS label.
func ManagedPoolName(reference string) string {
	sum := sha256.Sum256([]byte(reference))
	return fmt.Sprintf("warm-%x", sum[:12])
}

// ManagedPoolRef returns the canonical reference only for a pool owned by Template Build.
func ManagedPoolRef(set *api.SandboxSet) string {
	if set.Labels[ManagedByLabel] != TemplateBuildManager {
		return ""
	}
	if ref := FollowKey(set.Annotations[FollowTemplateAnnotation]); set.Name == ManagedPoolName(ref) {
		return ref
	}
	return ""
}
