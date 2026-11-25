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
	"math"
	"regexp"
	"slices"
	"time"

	"github.com/distribution/reference"
	"k8s.io/klog/v2"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

const (
	templateRequestTimeout = 30 * time.Second
	templateBuildIDLength  = 20
)

var templateBuildIDPattern = regexp.MustCompile("^" + sandboxtemplate.BuildIDPrefix + "[a-z0-9]{20}$")

func (m *SandboxManager) CreateTemplateBuild(ctx context.Context, opts infra.CreateTemplateBuildOptions) (infra.TemplateBuild, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	// The placeholder keeps the caller's tag or digest; it is never resolved against a registry.
	if _, err := reference.ParseNormalizedNamed(m.templateBuildPlaceholderImage); err != nil {
		return infra.TemplateBuild{}, managererrors.WrapError(managererrors.ErrorUnavailable, err, "template build placeholder image is not configured")
	}
	if opts.CPUCount <= 0 || opts.MemoryMB <= 0 || opts.MemoryMB > math.MaxInt64/(1024*1024) {
		return infra.TemplateBuild{}, managererrors.NewError(managererrors.ErrorBadRequest, "template build CPU and memory must be positive")
	}
	opts.BuildID = sandboxtemplate.BuildIDPrefix + utils.RandStringN(templateBuildIDLength)
	opts.Runtimes = templateRuntimes(opts.Runtimes)
	opts.PlaceholderImage = m.templateBuildPlaceholderImage
	build, err := m.infra.CreateTemplateBuild(ctx, opts)
	if err != nil {
		return infra.TemplateBuild{}, err
	}
	// Best-effort: submission independently rejects superseded Drafts, so a
	// failed marking only delays the holder's visible failure.
	if err := m.infra.SupersedeTemplateBuilds(ctx, infra.SupersedeTemplateBuildsOptions{Namespace: opts.Namespace, Name: opts.Name, KeepBuildID: build.BuildID}); err != nil {
		klog.FromContext(ctx).Error(err, "supersede unsubmitted template builds", "template", opts.Name, "namespace", opts.Namespace)
	}
	return build, nil
}

// SubmitTemplateBuild accepts the definition of a reserved Build once.
func (m *SandboxManager) SubmitTemplateBuild(ctx context.Context, opts infra.SubmitTemplateBuildOptions) (infra.TemplateBuild, error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	if _, err := reference.ParseNormalizedNamed(opts.Image); err != nil {
		return infra.TemplateBuild{}, managererrors.WrapError(managererrors.ErrorBadRequest, err, "template build image %q is invalid", opts.Image)
	}
	options := opts.BuildOptions
	if options != nil && (options.StartCommand != nil || options.ReadyCommand != nil) {
		return infra.TemplateBuild{}, managererrors.NewError(managererrors.ErrorBadRequest, "startCmd and readyCmd are not supported")
	}
	opts.BuildOptions, opts.Checkpoint, opts.PersistentContents = nil, nil, nil
	if options != nil && len(options.Steps) > 0 {
		// Provisioning effects are published only through a filesystem capture.
		opts.BuildOptions = &v1alpha1.SandboxTemplateBuildOptions{Steps: options.Steps}
		opts.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
		opts.PersistentContents = []string{v1alpha1.PersistentContentFilesystem}
	}
	if len(opts.Runtimes) > 0 {
		opts.Runtimes = templateRuntimes(opts.Runtimes)
	}
	return m.infra.SubmitTemplateBuild(ctx, opts)
}

func templateRuntimes(names []string) []string {
	runtimes := []string{v1alpha1.RuntimeConfigForInjectAgentRuntime}
	for _, name := range names {
		if !slices.Contains(runtimes, name) {
			runtimes = append(runtimes, name)
		}
	}
	return runtimes
}

// PrepareTemplateUpload initializes the active Draft and returns its published
// Sandbox ID and existing runtime access token.
func (m *SandboxManager) PrepareTemplateUpload(ctx context.Context, namespace, name string) (sandboxID, accessToken string, err error) {
	ctx, cancel := context.WithTimeout(ctx, templateRequestTimeout)
	defer cancel()
	sandbox, err := m.infra.InitializeTemplateSandbox(ctx, namespace, name, runtimeconfig.NewDefaultAccessToken())
	if err != nil {
		return "", "", err
	}
	if err := m.syncRoute(ctx, sandbox, false); err != nil {
		return "", "", managererrors.WrapError(managererrors.ErrorUnavailable, err, "publish build upload route")
	}
	return sandbox.GetSandboxID(), utils.GetAccessToken(sandbox), nil
}

func (m *SandboxManager) GetTemplateBuild(ctx context.Context, opts infra.GetTemplateBuildOptions) (infra.TemplateBuild, error) {
	return m.infra.GetTemplateBuild(ctx, opts)
}

// ResolveTemplateBuild pins a Build ID or selects the latest-created Ready Build of a template name.
func (m *SandboxManager) ResolveTemplateBuild(ctx context.Context, poolNamespace string, opts infra.ResolveTemplateBuildOptions) (*infra.TemplateBuild, error) {
	var build *infra.TemplateBuild
	var err error
	if templateBuildIDPattern.MatchString(opts.Name) {
		build, err = m.infra.ResolveTemplateBuild(ctx, infra.ResolveTemplateBuildOptions{Namespace: opts.Namespace, BuildID: opts.Name})
	}
	if build == nil && err == nil {
		build, err = m.infra.ResolveTemplateBuild(ctx, opts)
	}
	if err != nil && managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
		return nil, err
	}
	if build != nil || err != nil {
		hasTemplate, templateErr := m.infra.HasTemplate(ctx, infra.HasTemplateOptions{Namespace: poolNamespace, Name: opts.Name})
		if templateErr != nil {
			return nil, templateErr
		}
		hasCheckpoint, checkpointErr := m.infra.HasCheckpoint(ctx, infra.HasCheckpointOptions{Namespace: poolNamespace, CheckpointID: opts.Name})
		if checkpointErr != nil {
			return nil, checkpointErr
		}
		if hasTemplate || hasCheckpoint {
			return nil, managererrors.NewError(managererrors.ErrorConflict, "template name %q is ambiguous", opts.Name)
		}
	}
	return build, err
}
