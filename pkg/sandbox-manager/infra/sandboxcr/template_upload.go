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
	"encoding/json"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

func (i *Infra) InitializeTemplateSandbox(ctx context.Context, namespace, name, token string) (infra.Sandbox, error) {
	if namespace == "" || name == "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "template namespace and name are required")
	}
	var versions []api.SandboxTemplate
	err := wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
		var err error
		versions, err = i.listTemplateBuilds(ctx, namespace, name)
		return len(versions) > 0, err
	})
	if err != nil {
		if ctx.Err() == nil && wait.Interrupted(err) {
			return nil, managererrors.NewError(managererrors.ErrorNotFound, "template %s not found", name)
		}
		return nil, templateError(err, "find upload Draft for template %s", name)
	}

	var newest *api.SandboxTemplate
	ambiguous := false
	for index := range versions {
		version := &versions[index]
		if !unsubmittedTemplateBuild(version) {
			continue
		}
		if newest == nil || templateReservationAfter(version, newest) {
			newest, ambiguous = version, false
			continue
		}
		if version.CreationTimestamp.Equal(&newest.CreationTimestamp) && activeTemplateDraft(version) {
			if activeTemplateDraft(newest) {
				ambiguous = true
			} else {
				newest = version
			}
		}
	}
	// Do not fall back to an older Draft if submission would refuse it as superseded.
	if newest == nil || !activeTemplateDraft(newest) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "template %s has no active upload Draft", name)
	}
	if ambiguous {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "template %s has multiple active Drafts with the newest creation timestamp", name)
	}
	return i.initializeTemplateSandbox(ctx, templateBuildFromVersion(newest), token)
}

func (i *Infra) initializeTemplateSandbox(ctx context.Context, build infra.TemplateBuild, token string) (infra.Sandbox, error) {
	c := i.Cache.GetClient()
	key := client.ObjectKey{Namespace: build.Namespace, Name: build.BuildID}
	var sandboxUID, podUID types.UID
	read := func(ctx context.Context) (*api.Sandbox, error) {
		version, err := i.templateUploadVersion(ctx, build)
		if err != nil {
			return nil, err
		}
		identity, err := templateUploadIdentity(version)
		if err != nil {
			return nil, err
		}
		box := &api.Sandbox{}
		if err := c.Get(ctx, key, box); err != nil {
			return nil, err
		}
		owner := sandboxtemplate.VersionOwnerReference(box)
		if owner == nil || owner.Name != version.Name || owner.UID != version.UID || box.DeletionTimestamp != nil ||
			sandboxUID != "" && sandboxUID != box.UID || identity["sandboxUID"] != "" && identity["sandboxUID"] != string(box.UID) {
			return nil, managererrors.NewError(managererrors.ErrorConflict, "build sandbox identity changed")
		}
		sandboxUID = box.UID
		if podUID != "" && box.Status.PodInfo.PodUID != podUID ||
			identity["podUID"] != "" && identity["podUID"] != string(box.Status.PodInfo.PodUID) {
			return nil, managererrors.NewError(managererrors.ErrorConflict, "build Pod identity changed")
		}
		if podUID != "" {
			pod := &corev1.Pod{}
			if err := c.Get(ctx, key, pod); err != nil {
				return nil, err
			}
			if pod.UID != podUID || pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
				return nil, managererrors.NewError(managererrors.ErrorConflict, "build upload Pod was replaced or stopped")
			}
		}
		return box, nil
	}
	err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		current, err := read(ctx)
		if apierrors.IsNotFound(err) && sandboxUID == "" {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !utils.IsSandboxReady(current) || current.Status.PodInfo.PodUID == "" || current.Status.PodInfo.PodIP == "" {
			return false, nil
		}
		pod := &corev1.Pod{}
		if err := c.Get(ctx, key, pod); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		owner := metav1.GetControllerOfNoCopy(pod)
		if owner == nil || owner.Kind != "Sandbox" || owner.APIVersion != api.GroupVersion.String() || owner.UID != current.UID ||
			pod.UID != current.Status.PodInfo.PodUID || pod.DeletionTimestamp != nil {
			return false, managererrors.NewError(managererrors.ErrorConflict, "build Pod ownership changed")
		}
		podUID = pod.UID
		return true, nil
	})
	if err != nil {
		return nil, templateError(err, "wait for build sandbox %s", build.BuildID)
	}
	if err := i.bindTemplateUploadPod(ctx, build, sandboxUID, podUID); err != nil {
		return nil, templateError(err, "record upload Pod for build %s", build.BuildID)
	}
	box, token, err := i.prepareTemplateUploadRuntime(ctx, read, token)
	if err != nil {
		return nil, templateError(err, "prepare runtime for build %s", build.BuildID)
	}
	rtOpts, err := runtime.TransportOptionsFor(box, i.RuntimeTLSBundle)
	if err != nil {
		return nil, templateError(err, "resolve build runtime transport")
	}
	if _, err := runtime.InitRuntime(ctx, box, runtimeconfig.InitRuntimeOptions{AccessToken: token}, read, rtOpts...); err != nil {
		return nil, templateError(err, "initialize build sandbox %s", build.BuildID)
	}
	current, err := read(ctx)
	if err != nil {
		return nil, templateError(err, "revalidate build sandbox %s", build.BuildID)
	}
	if utils.GetAccessToken(current) != token {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "build runtime token has not converged")
	}
	version, err := i.templateUploadVersion(ctx, build)
	if err != nil {
		return nil, err
	}
	if err := c.Patch(ctx, version.DeepCopy(), client.MergeFromWithOptions(version, client.MergeFromWithOptimisticLock{})); err != nil {
		return nil, templateError(err, "fence build upload %s", build.BuildID)
	}
	return AsSandbox(current, i.Cache), nil
}

func (i *Infra) templateUploadVersion(ctx context.Context, build infra.TemplateBuild) (*api.SandboxTemplate, error) {
	version, err := i.templateVersion(ctx, build.Namespace, build.Name, build.BuildID)
	if err != nil {
		return nil, err
	}
	if string(version.UID) != build.UID || !activeTemplateDraft(version) {
		return nil, managererrors.NewError(managererrors.ErrorConflict, "build %s is no longer the reserved upload Draft", build.BuildID)
	}
	return version, nil
}

func (i *Infra) bindTemplateUploadPod(ctx context.Context, build infra.TemplateBuild, sandboxUID, podUID types.UID) error {
	c := i.Cache.GetClient()
	return wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		version, err := i.templateUploadVersion(ctx, build)
		if err != nil {
			return false, err
		}
		identity, err := templateUploadIdentity(version)
		if err != nil {
			return false, err
		}
		if identity["sandboxUID"] != "" && identity["sandboxUID"] != string(sandboxUID) ||
			identity["podUID"] != "" && identity["podUID"] != string(podUID) {
			return false, managererrors.NewError(managererrors.ErrorConflict, "build upload identity changed")
		}
		desired := version.DeepCopy()
		identity["sandboxUID"], identity["podUID"] = string(sandboxUID), string(podUID)
		data, err := json.Marshal(identity)
		if err != nil {
			return false, err
		}
		if desired.Annotations == nil {
			desired.Annotations = map[string]string{}
		}
		desired.Annotations[sandboxtemplate.ExecutionIdentityAnnotation] = string(data)
		if equality.Semantic.DeepEqual(desired.Annotations, version.Annotations) {
			return true, nil
		}
		if err := c.Patch(ctx, desired, client.MergeFromWithOptions(version, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	})
}

func (i *Infra) prepareTemplateUploadRuntime(ctx context.Context, read func(context.Context) (*api.Sandbox, error), token string) (*api.Sandbox, string, error) {
	c := i.Cache.GetClient()
	var box *api.Sandbox
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		current, err := read(ctx)
		if err != nil {
			return false, err
		}
		if existing := utils.GetAccessToken(current); existing != "" {
			token = existing
		}
		data, err := json.Marshal(runtimeconfig.InitRuntimeOptions{AccessToken: token})
		if err != nil {
			return false, err
		}
		desired := current.DeepCopy()
		if desired.Annotations == nil {
			desired.Annotations = map[string]string{}
		}
		desired.Annotations[api.AnnotationRuntimeAccessToken] = token
		desired.Annotations[api.AnnotationInitRuntimeRequest] = string(data)
		if !equality.Semantic.DeepEqual(desired.Annotations, current.Annotations) {
			if err := c.Patch(ctx, desired, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{})); err != nil {
				if apierrors.IsConflict(err) {
					return false, nil
				}
				return false, err
			}
		}
		box = desired
		return true, nil
	})
	return box, token, err
}

func templateUploadIdentity(version *api.SandboxTemplate) (map[string]string, error) {
	identity := map[string]string{}
	if data := version.Annotations[sandboxtemplate.ExecutionIdentityAnnotation]; data != "" {
		if err := json.Unmarshal([]byte(data), &identity); err != nil {
			return nil, managererrors.WrapError(managererrors.ErrorConflict, err, "build execution identity is invalid")
		}
		if identity == nil {
			return nil, managererrors.NewError(managererrors.ErrorConflict, "build execution identity must be an object")
		}
	}
	return identity, nil
}
