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
	"fmt"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

// templateCacheBackoff bridges informer lag for a Build queried right after its creation.
var templateCacheBackoff = wait.Backoff{Duration: 50 * time.Millisecond, Factor: 2, Steps: 5}

func (i *Infra) CreateTemplateBuild(ctx context.Context, opts infra.CreateTemplateBuildOptions) (infra.TemplateBuild, error) {
	scope, err := i.templateScopeLabels(opts.Namespace)
	if err != nil {
		return infra.TemplateBuild{}, err
	}
	resources := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(opts.CPUCount, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(opts.MemoryMB*1024*1024, resource.BinarySI),
	}
	envelope := corev1.ResourceRequirements{Requests: resources, Limits: resources.DeepCopy()}
	runtimes := make([]v1alpha1.RuntimeConfig, 0, len(opts.Runtimes))
	for _, name := range opts.Runtimes {
		runtimes = append(runtimes, v1alpha1.RuntimeConfig{Name: name})
	}
	versionLabels := maps.Clone(scope)
	versionLabels[v1alpha1.LabelTemplateName] = opts.Name
	version := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: opts.Namespace, Name: opts.BuildID, Labels: versionLabels},
		Spec: v1alpha1.SandboxTemplateSpec{
			Backend: v1alpha1.SandboxTemplateBackendKubernetes,
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: sandboxtemplate.BuildContainerName, Resources: *envelope.DeepCopy()}},
			}},
			Runtimes: slices.Clone(runtimes),
		},
	}
	if len(opts.Tags) > 0 {
		tags := make(map[string]time.Time, len(opts.Tags))
		assignedAt := time.Now()
		for _, tag := range opts.Tags {
			tags[tag] = assignedAt
		}
		encoded, err := sandboxtemplate.MarshalTemplateTags(tags)
		if err != nil {
			return infra.TemplateBuild{}, managererrors.WrapError(managererrors.ErrorBadRequest, err, "encode template build %s tags", opts.BuildID)
		}
		version.Annotations = map[string]string{sandboxtemplate.TemplateTagsAnnotation: encoded}
	}
	c := i.Cache.GetClient()
	if err := c.Create(ctx, version); err != nil {
		return infra.TemplateBuild{}, templateError(err, "create template build %s", opts.BuildID)
	}
	if err := i.createLimiter.Wait(ctx); err != nil {
		return infra.TemplateBuild{}, managererrors.WrapError(managererrors.ErrorUnavailable, err, "wait to create build sandbox %s", opts.BuildID)
	}
	box := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       opts.Namespace,
			Name:            opts.BuildID,
			Labels:          scope,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(version, v1alpha1.SandboxTemplateControllerKind)},
		},
		Spec: v1alpha1.SandboxSpec{
			Runtimes: runtimes,
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				AutomountServiceAccountToken: ptr.To(false),
				RestartPolicy:                corev1.RestartPolicyNever,
				Containers: []corev1.Container{{Name: sandboxtemplate.BuildContainerName, Image: opts.PlaceholderImage, Resources: envelope,
					VolumeMounts: []corev1.VolumeMount{{Name: "blobs", MountPath: "/blobs"}},
				}},
				Volumes: []corev1.Volume{{Name: "blobs", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			}}},
		},
	}
	if err := c.Patch(ctx, version.DeepCopy(), client.MergeFromWithOptions(version, client.MergeFromWithOptimisticLock{})); err != nil {
		return infra.TemplateBuild{}, templateError(err, "fence template build %s before sandbox creation", opts.BuildID)
	}
	// A failure leaves the Draft to expire; reservations are never resumed.
	if err := c.Create(ctx, box); err != nil {
		return infra.TemplateBuild{}, templateError(err, "create build sandbox %s", opts.BuildID)
	}
	return templateBuildFromVersion(version), nil
}

// SupersedeTemplateBuilds requests the deletion of strictly older active
// Drafts; the ownerReference garbage collection releases their build
// sandboxes. Submission declines a superseded Draft independently.
func (i *Infra) SupersedeTemplateBuilds(ctx context.Context, opts infra.SupersedeTemplateBuildsOptions) error {
	// Watch delivery is ordered, so once this request's own Build is visible
	// every earlier sibling is too; waiting for it bridges concurrent reservations.
	var versions []v1alpha1.SandboxTemplate
	var kept *v1alpha1.SandboxTemplate
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		var err error
		versions, err = i.listTemplateBuilds(ctx, opts.Namespace, opts.Name)
		if err != nil {
			return false, err
		}
		for index := range versions {
			if versions[index].Name == opts.KeepBuildID {
				kept = &versions[index]
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return templateError(err, "list builds of template %s", opts.Name)
	}
	var result error
	for index := range versions {
		sibling := &versions[index]
		if templateReservationAfter(kept, sibling) && activeTemplateDraft(sibling) {
			result = errors.Join(result, i.deleteSuperseded(ctx, sibling))
		}
	}
	return result
}

// deleteSuperseded requests the deletion of an unsubmitted Build superseded
// by a newer reservation. The ownerReference garbage collection releases its
// build sandbox, and the UID and resourceVersion preconditions fence
// replacement and a concurrent submission the same way the controller's
// expiry deletion does.
func (i *Infra) deleteSuperseded(ctx context.Context, version *v1alpha1.SandboxTemplate) error {
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		current := &v1alpha1.SandboxTemplate{}
		if err := i.Cache.GetClient().Get(ctx, client.ObjectKeyFromObject(version), current); err != nil {
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, templateError(err, "get superseded template build %s", version.Name)
		}
		if current.UID != version.UID || !activeTemplateDraft(current) {
			return true, nil
		}
		uid, rv := current.UID, current.ResourceVersion
		preconditions := client.Preconditions{UID: &uid}
		if rv != "" {
			preconditions.ResourceVersion = &rv
		}
		if err := i.Cache.GetClient().Delete(ctx, current, preconditions, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
			if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
				return false, nil
			}
			return false, templateError(err, "supersede template build %s", version.Name)
		}
		logf.FromContext(ctx).Info("superseded template build deletion requested", "version", client.ObjectKeyFromObject(version))
		return true, nil
	})
	if wait.Interrupted(err) {
		return templateError(err, "supersede template build %s", version.Name)
	}
	return err
}

// supersededByNewerReservation reports whether an unsubmitted Build has a
// strictly newer-created unsubmitted sibling under the same template name.
// Equal creation timestamps never supersede: they describe same-second
// reservations that no order can distinguish.
func (i *Infra) supersededByNewerReservation(ctx context.Context, version *v1alpha1.SandboxTemplate) (bool, error) {
	versions, err := i.listTemplateBuilds(ctx, version.Namespace, version.Labels[v1alpha1.LabelTemplateName])
	if err != nil {
		return false, err
	}
	for index := range versions {
		sibling := &versions[index]
		if sibling.Name != version.Name && unsubmittedTemplateBuild(sibling) && templateReservationAfter(sibling, version) {
			return true, nil
		}
	}
	return false, nil
}

func templateReservationAfter(newer, older *v1alpha1.SandboxTemplate) bool {
	return newer.CreationTimestamp.After(older.CreationTimestamp.Time)
}

func unsubmittedTemplateBuild(version *v1alpha1.SandboxTemplate) bool {
	return version.DeletionTimestamp == nil && !sandboxtemplate.IsSubmitted(version)
}

func activeTemplateDraft(version *v1alpha1.SandboxTemplate) bool {
	return unsubmittedTemplateBuild(version) && (version.Status.Phase == "" || version.Status.Phase == v1alpha1.SandboxTemplatePhasePending)
}

func (i *Infra) listTemplateBuilds(ctx context.Context, namespace, name string) ([]v1alpha1.SandboxTemplate, error) {
	if i.Cache == nil {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "template cache unavailable")
	}
	versions := &v1alpha1.SandboxTemplateList{}
	if err := i.Cache.GetClient().List(ctx, versions, client.InNamespace(namespace), client.MatchingLabels{v1alpha1.LabelTemplateName: name}); err != nil {
		return nil, templateError(err, "list builds of template %s", name)
	}
	return versions.Items, nil
}

func (i *Infra) GetTemplateBuild(ctx context.Context, opts infra.GetTemplateBuildOptions) (infra.TemplateBuild, error) {
	version, err := i.templateVersion(ctx, opts.Namespace, opts.Name, opts.BuildID)
	if err != nil {
		return infra.TemplateBuild{}, err
	}
	return templateBuildFromVersion(version), nil
}

func (i *Infra) SubmitTemplateBuild(ctx context.Context, opts infra.SubmitTemplateBuildOptions) (infra.TemplateBuild, error) {
	var submitted infra.TemplateBuild
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		version, err := i.templateVersion(ctx, opts.Namespace, opts.Name, opts.BuildID)
		if err != nil {
			return false, err
		}
		if !sandboxtemplate.IsSubmitted(version) {
			if version.Status.Phase == v1alpha1.SandboxTemplatePhaseFailed {
				return false, managererrors.NewError(managererrors.ErrorConflict, "template build %s already finished as %s", opts.BuildID, version.Status.Phase)
			}
			superseded, err := i.supersededByNewerReservation(ctx, version)
			if err != nil {
				return false, err
			}
			if superseded {
				return false, managererrors.NewError(managererrors.ErrorConflict, "template build %s was superseded by a newer reservation", opts.BuildID)
			}
		}
		if len(opts.Runtimes) > 0 {
			reserved := make([]string, 0, len(version.Spec.Runtimes))
			for _, runtime := range version.Spec.Runtimes {
				reserved = append(reserved, runtime.Name)
			}
			if !slices.Equal(reserved, opts.Runtimes) {
				return false, managererrors.NewError(managererrors.ErrorConflict, "reserved runtimes are immutable")
			}
		}
		desired := version.DeepCopy()
		var container *corev1.Container
		if desired.Spec.Template != nil {
			for index := range desired.Spec.Template.Spec.Containers {
				if desired.Spec.Template.Spec.Containers[index].Name == sandboxtemplate.BuildContainerName {
					container = &desired.Spec.Template.Spec.Containers[index]
				}
			}
		}
		if container == nil {
			return false, managererrors.NewError(managererrors.ErrorBadRequest, "template build %s has no %s container", opts.BuildID, sandboxtemplate.BuildContainerName)
		}
		container.Image = opts.Image
		desired.Spec.BuildOptions = opts.BuildOptions.DeepCopy()
		desired.Spec.Checkpoint = opts.Checkpoint.DeepCopy()
		desired.Spec.ArtifactsAcceleration = opts.ArtifactsAcceleration.DeepCopy()
		desired.Spec.PersistentContents = slices.Clone(opts.PersistentContents)
		if sandboxtemplate.IsSubmitted(version) {
			// A retried submission is idempotent only for the definition already accepted.
			if !equality.Semantic.DeepEqual(version.Spec, desired.Spec) {
				return false, managererrors.NewError(managererrors.ErrorConflict, "template build %s already accepted a different definition", opts.BuildID)
			}
			submitted = templateBuildFromVersion(version)
			return true, nil
		}
		if err := i.Cache.GetClient().Patch(ctx, desired, client.MergeFromWithOptions(version, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil
			}
			return false, templateError(err, "submit template build %s", opts.BuildID)
		}
		submitted = templateBuildFromVersion(desired)
		return true, nil
	})
	if wait.Interrupted(err) {
		return infra.TemplateBuild{}, managererrors.WrapError(managererrors.ErrorUnavailable, err, "template build %s changed during submission", opts.BuildID)
	}
	return submitted, err
}

func (i *Infra) ResolveTemplateBuild(ctx context.Context, opts infra.ResolveTemplateBuildOptions) (*infra.TemplateBuild, error) {
	if opts.BuildID != "" {
		version := &v1alpha1.SandboxTemplate{}
		if err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: opts.Namespace, Name: opts.BuildID}, version); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, templateError(err, "get template build %s", opts.BuildID)
		}
		if !sandboxtemplate.IsBuildVersion(version) {
			return nil, nil
		}
		if !consumableTemplateBuild(version) {
			return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s is not Ready", opts.BuildID)
		}
		build := templateBuildFromVersion(version)
		return &build, nil
	}
	versions, err := i.listTemplateBuildsForResolution(ctx, opts)
	if err != nil {
		return nil, err
	}
	if len(versions) == 0 {
		if opts.Tag != "" {
			return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s tag %s has no Ready build", opts.Name, opts.Tag)
		}
		return nil, nil
	}
	var selected *v1alpha1.SandboxTemplate
	for index := range versions {
		version := &versions[index]
		if !consumableTemplateBuild(version) {
			continue
		}
		// Newer Pending or Failed Builds never replace the latest-created Ready Build.
		if selected == nil || version.CreationTimestamp.After(selected.CreationTimestamp.Time) ||
			version.CreationTimestamp.Equal(&selected.CreationTimestamp) && version.Name > selected.Name {
			selected = version
		}
	}
	if selected == nil {
		if opts.Tag != "" {
			return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s tag %s has no Ready build", opts.Name, opts.Tag)
		}
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s has no Ready build", opts.Name)
	}
	build := templateBuildFromVersion(selected)
	return &build, nil
}

// listTemplateBuildsForResolution scopes the name's Builds to the tag's
// holders through the tag field index when a tag is requested.
func (i *Infra) listTemplateBuildsForResolution(ctx context.Context, opts infra.ResolveTemplateBuildOptions) ([]v1alpha1.SandboxTemplate, error) {
	if opts.Tag == "" {
		return i.listTemplateBuilds(ctx, opts.Namespace, opts.Name)
	}
	if i.Cache == nil {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "template cache unavailable")
	}
	versions := &v1alpha1.SandboxTemplateList{}
	if err := i.Cache.GetClient().List(ctx, versions, client.InNamespace(opts.Namespace),
		client.MatchingLabels{v1alpha1.LabelTemplateName: opts.Name},
		client.MatchingFields{infracache.IndexTemplateTags: opts.Tag}); err != nil {
		return nil, templateError(err, "list builds of template %s holding tag %s", opts.Name, opts.Tag)
	}
	return versions.Items, nil
}

// templateVersion reads a non-deleting Build Version, of the named template when name is set.
func (i *Infra) templateVersion(ctx context.Context, namespace, name, buildID string) (*v1alpha1.SandboxTemplate, error) {
	version := &v1alpha1.SandboxTemplate{}
	var getErr error
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		getErr = i.Cache.GetClient().Get(ctx, client.ObjectKey{Namespace: namespace, Name: buildID}, version)
		return getErr == nil, client.IgnoreNotFound(getErr)
	})
	if err != nil {
		if getErr != nil && ctx.Err() == nil {
			err = getErr
		}
		return nil, templateError(err, "get template build %s", buildID)
	}
	current := version.Labels[v1alpha1.LabelTemplateName]
	if current == "" || name != "" && current != name || version.DeletionTimestamp != nil || version.Annotations[sandboxtemplate.CleanupAnnotation] != "" {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template build %s not found", buildID)
	}
	return version, nil
}

// templateScopeLabels returns labels that keep Manager-created template resources inside its cache scope.
func (i *Infra) templateScopeLabels(namespace string) (map[string]string, error) {
	if i.sandboxNamespace != "" && i.sandboxNamespace != namespace {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "template namespace %s is outside the Sandbox cache scope", namespace)
	}
	selector, err := labels.Parse(i.sandboxLabelSelector)
	if err != nil {
		return nil, managererrors.WrapError(managererrors.ErrorUnavailable, err, "parse Sandbox label selector")
	}
	scope := map[string]string{}
	requirements, _ := selector.Requirements()
	for _, requirement := range requirements {
		switch requirement.Operator() {
		case selection.Equals, selection.DoubleEquals, selection.In:
			scope[requirement.Key()] = requirement.Values().List()[0]
		case selection.Exists:
			if _, ok := scope[requirement.Key()]; !ok {
				scope[requirement.Key()] = v1alpha1.True
			}
		}
	}
	if !selector.Matches(labels.Set(scope)) || scope[v1alpha1.LabelSandboxIsClaimed] == v1alpha1.True {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "Sandbox label selector cannot select template build resources")
	}
	return scope, nil
}

// consumableTemplateBuild reports a Ready Build whose published definition or artifact can be delivered.
func consumableTemplateBuild(version *v1alpha1.SandboxTemplate) bool {
	if version.DeletionTimestamp != nil || version.Annotations[sandboxtemplate.CleanupAnnotation] != "" || version.Status.Phase != v1alpha1.SandboxTemplatePhaseReady ||
		version.Status.ObservedGeneration != version.Generation || !sandboxtemplate.IsSubmitted(version) {
		return false
	}
	options := version.Spec.BuildOptions
	if len(version.Status.Artifacts) == 0 {
		// Captured definitions must not cold-start from their pre-provisioning image.
		return (version.Spec.Checkpoint == nil || !version.Spec.Checkpoint.Enable) && (options == nil || len(options.Steps) == 0)
	}
	return len(version.Status.Artifacts) == 1 && templateBuildFromVersion(version).CheckpointID != ""
}

func templateBuildFromVersion(version *v1alpha1.SandboxTemplate) infra.TemplateBuild {
	build := infra.TemplateBuild{
		Namespace: version.Namespace,
		Name:      version.Labels[v1alpha1.LabelTemplateName],
		BuildID:   version.Name,
		UID:       string(version.UID),
		Submitted: sandboxtemplate.IsSubmitted(version),
		Deleting:  version.DeletionTimestamp != nil || version.Annotations[sandboxtemplate.CleanupAnnotation] != "",
		Phase:     string(version.Status.Phase),
		CreatedAt: version.CreationTimestamp.Time,
		Tags:      sandboxtemplate.TemplateTags(version),
	}
	if version.Spec.Template != nil {
		containers := version.Spec.Template.Spec.Containers
		build.Resources = claim.CalculateResourceFromContainers(containers)
		if len(containers) == 1 {
			resources := containers[0].Resources
			cpu, cpuExact := resources.Requests.Cpu().AsInt64()
			memory, memoryExact := resources.Requests.Memory().AsInt64()
			build.ProjectionValid = equality.Semantic.DeepEqual(resources.Requests, resources.Limits) &&
				cpuExact && memoryExact && cpu > 0 && memory > 0 && memory%(1024*1024) == 0
		}
	}
	if version.Status.ObservedGeneration != version.Generation {
		build.Phase = ""
	} else if condition := meta.FindStatusCondition(version.Status.Conditions, v1alpha1.SandboxTemplateConditionBuildReady); condition != nil {
		build.Message = condition.Message
		if build.Phase == string(v1alpha1.SandboxTemplatePhaseReady) {
			finishedAt := condition.LastTransitionTime.Time
			build.FinishedAt = &finishedAt
		}
	}
	for _, artifact := range version.Status.Artifacts {
		if artifact.Type == v1alpha1.SandboxTemplateArtifactCheckpoint {
			build.CheckpointID = artifact.Value
		}
	}
	return build
}

// templateBuildVersion revalidates the Version selected for delivery and fences
// its cached view with a conditional no-op write before materialization.
func templateBuildVersion(ctx context.Context, c client.Client, build *infra.TemplateBuild) (*v1alpha1.SandboxTemplate, error) {
	version := &v1alpha1.SandboxTemplate{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: build.Namespace, Name: build.BuildID}, version); err != nil {
		return nil, templateError(err, "get template build %s", build.BuildID)
	}
	current := templateBuildFromVersion(version)
	if current.UID != build.UID || current.Name != build.Name || current.CheckpointID != build.CheckpointID || !consumableTemplateBuild(version) {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s is no longer Ready", build.Name, build.BuildID)
	}
	if err := c.Patch(ctx, version.DeepCopy(), client.MergeFromWithOptions(version, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsConflict(err) {
			return nil, claim.RetriableError{Message: fmt.Sprintf("template build %s changed before delivery: %s", build.BuildID, err)}
		}
		return nil, templateError(err, "fence template build %s", build.BuildID)
	}
	return version, nil
}

// newSandboxFromTemplateBuild prepares a cold-start instance from a static
// Ready Version. It backs the claim engine's TemplateBuild.Prepare hook, so
// it returns the neutral claim types.
func newSandboxFromTemplateBuild(ctx context.Context, opts claim.Options, cache infracache.Provider) (*claim.Sandbox, claim.LockType, error) {
	if opts.TemplateBuild.CheckpointID != "" {
		return nil, "", managererrors.NewError(managererrors.ErrorBadRequest, "captured template build %s must be restored from its checkpoint", opts.TemplateBuild.BuildID)
	}
	version, err := templateBuildVersion(ctx, cache.GetClient(), opts.TemplateBuild)
	if err != nil {
		return nil, "", err
	}
	sbx, err := newSandboxFromTemplate(infra.CloneSandboxOptions{ControlPlaneSource: opts.ControlPlaneSource, TemplateBuild: opts.TemplateBuild}, version, cache)
	if err != nil {
		return nil, "", err
	}
	delete(sbx.Annotations, v1alpha1.AnnotationRestoreFrom)
	return claim.NewSandbox(sbx.Sandbox, cache), claim.LockTypeCreate, nil
}

// withTemplateBuildHooks equips the build carried on the claim options with
// the Fence and Prepare hooks the claim engine delegates to; the engine
// itself stays template-agnostic.
func withTemplateBuildHooks(opts claim.Options) claim.Options {
	hooked := *opts.TemplateBuild
	opts.TemplateBuild = &hooked
	hooked.Fence = func(ctx context.Context, c client.Client) error {
		_, err := templateBuildVersion(ctx, c, &hooked)
		return err
	}
	hooked.Prepare = func(ctx context.Context, cache infracache.Provider) (*claim.Sandbox, claim.LockType, error) {
		return newSandboxFromTemplateBuild(ctx, opts, cache)
	}
	return opts
}

// templateBuildCheckpoint returns the captured Version that restores the given checkpoint.
func templateBuildCheckpoint(ctx context.Context, c client.Client, build *infra.TemplateBuild, checkpoint *v1alpha1.Checkpoint) (*v1alpha1.SandboxTemplate, error) {
	version, err := templateBuildVersion(ctx, c, build)
	if err != nil {
		return nil, err
	}
	owner := sandboxtemplate.VersionOwnerReference(checkpoint)
	artifactName := ""
	for _, artifact := range version.Status.Artifacts {
		if artifact.Type == v1alpha1.SandboxTemplateArtifactCheckpoint {
			artifactName = artifact.Name
		}
	}
	if build.CheckpointID == "" || checkpoint.Namespace != version.Namespace || checkpoint.Name != artifactName ||
		checkpoint.Status.CheckpointId != build.CheckpointID || owner == nil || owner.Name != version.Name || owner.UID != version.UID ||
		checkpoint.DeletionTimestamp != nil || checkpoint.Status.Phase != v1alpha1.CheckpointSucceeded ||
		checkpoint.Status.ObservedGeneration != checkpoint.Generation {
		return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s build %s artifact is no longer available", build.Name, build.BuildID)
	}
	return version, nil
}

// templateError classifies a Kubernetes failure of a template Build operation.
// An error that already carries a manager classification is returned as is.
func templateError(err error, format string, args ...any) error {
	var classified *managererrors.Error
	if errors.As(err, &classified) {
		return err
	}
	code := managererrors.ErrorUnavailable
	switch {
	case apierrors.IsNotFound(err):
		code = managererrors.ErrorNotFound
	case apierrors.IsAlreadyExists(err), apierrors.IsConflict(err):
		code = managererrors.ErrorConflict
	case apierrors.IsInvalid(err), apierrors.IsBadRequest(err):
		code = managererrors.ErrorBadRequest
	}
	return managererrors.WrapError(code, err, "%s: %v", fmt.Sprintf(format, args...), err)
}
