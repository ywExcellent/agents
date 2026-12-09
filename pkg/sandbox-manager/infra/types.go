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

package infra

import (
	"cmp"
	"time"

	"golang.org/x/time/rate"

	"github.com/openkruise/agents/api/v1alpha1"
	claim "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

// The neutral claim request/metrics/admission types are defined once in
// pkg/lifecycle/claim so the claim engine and the independent Sandbox
// controller can share them without depending on sandbox-manager. These aliases
// keep the established infra.* names for sandbox-manager callers. Note that
// ClaimSandboxOptions.Modifier therefore takes a claim.Handle (the narrow
// mutation seam) rather than the full infra.Sandbox interface.
type (
	SandboxAdmission      = claim.SandboxAdmission
	ClaimSandboxOptions   = claim.Options
	ClaimMetrics          = claim.Metrics
	PickSandboxFailure    = claim.PickSandboxFailure
	LockType              = claim.LockType
	SandboxCreationResult = claim.SandboxCreationResult
)

const (
	SandboxAdmissionReleaseTimeout = claim.SandboxAdmissionReleaseTimeout
	LockTypeCreate                 = claim.LockTypeCreate
	LockTypeUpdate                 = claim.LockTypeUpdate
	LockTypeSpeculate              = claim.LockTypeSpeculate
)

// TemplateInfo is the neutral template view used by the management API. It
// carries business values only; backend objects stay inside the implementation.
type TemplateInfo struct {
	Namespace   string
	Name        string
	CPUMilli    int64
	MemoryMB    int64
	DiskSizeMB  int64
	CreatedAt   time.Time
	Terminating bool
}

type SaveTimeoutOptions struct {
	Timeout          timeout.Options
	ExtraAnnotations map[string]string
}

type CloneSandboxOptions struct {
	Namespace          string                       `json:"namespace,omitempty"`
	User               string                       `json:"user"`
	CheckPointID       string                       `json:"checkPointID"`
	LockString         string                       `json:"lockString"`
	Admission          *SandboxAdmission            `json:"-"`
	WaitReadyTimeout   time.Duration                `json:"waitReadyTimeout"`
	CloneTimeout       time.Duration                `json:"cloneTimeout"`
	CSIMount           *config.CSIMountOptions      `json:"CSIMount"`
	Modifier           func(sbx claim.Handle) error `json:"-"`
	CreateLimiter      *rate.Limiter                `json:"-"`
	SkipWaitCheckpoint bool                         `json:"skipWaitCheckpoint"`
	// MemoryPersistence overrides memory persistence for this Sandbox; nil inherits its current setting.
	MemoryPersistence *bool `json:"memoryPersistence,omitempty"`
	// See ReserveFailedSandboxFor on ClaimSandboxOptions.
	ReserveFailedSandboxFor *time.Duration `json:"reserveFailedSandboxFor"`
	// Name sets ObjectMeta.Name on the cloned sandbox (exact name).
	// Mutually exclusive with GenerateName.
	Name string `json:"name,omitempty"`
	// GenerateName sets ObjectMeta.GenerateName on the cloned sandbox (prefix).
	// Mutually exclusive with Name.
	GenerateName string `json:"generateName,omitempty"`
	// RuntimeTLSBundle is the client TLS bundle used to reach a TLS-capable
	// agent-runtime during clone post-processing (re-init handshake and CSI
	// mounts). Unconditionally overwritten by the Infrastructure implementation
	// like CreateLimiter, so a value set by an API caller is discarded; nil
	// means this process is not configured for runtime TLS.
	RuntimeTLSBundle *runtime.TLSBundle `json:"-"`
	// TrafficAccessTokenValidity is Manager-owned issuance policy. API callers
	// cannot override it because SandboxManager replaces it before delegation.
	TrafficAccessTokenValidity time.Duration `json:"-"`
	// ControlPlaneSource is the control plane that drives this clone. See the
	// field of the same name on ClaimSandboxOptions.
	ControlPlaneSource string `json:"controlPlaneSource,omitempty"`
	// TemplateBuild restores a captured template Build whose Version is the restore definition.
	TemplateBuild *TemplateBuild `json:"-"`
	// InitRuntime replaces the runtime initialization recorded by the checkpoint.
	InitRuntime *config.InitRuntimeOptions `json:"-"`
}

// TemplateBuild is a data-only snapshot of one independent template Build,
// shared with the claim request.
type TemplateBuild = claim.TemplateBuild

// TemplateEntry projects one template name in the catalog. Build is the
// default Ready Build (or the latest Build when none is Ready). LatestBuild
// independently tracks the newest Build, and CreatedAt is the oldest visible Build time.
type TemplateEntry struct {
	Build       TemplateBuild
	LatestBuild TemplateBuild
	CreatedAt   time.Time
	BuildCount  int
}

type CreateTemplateBuildOptions struct {
	Namespace string
	Name      string
	BuildID   string
	CPUCount  int64
	MemoryMB  int64
	Runtimes  []string
	// Tags are normalized free-form tags written at reservation; "default" is implicit.
	Tags []string
}

// SupersedeTemplateBuildsOptions identifies the template name's older unsubmitted Builds to delete.
type SupersedeTemplateBuildsOptions struct {
	Namespace string
	Name      string
	// KeepBuildID identifies the reservation; only Drafts strictly older than it are superseded.
	KeepBuildID string
}

type GetTemplateBuildOptions struct {
	Namespace string
	// Name, when set, must match the Build's template name.
	Name    string
	BuildID string
}

type SubmitTemplateBuildOptions struct {
	Namespace string
	// Name, when set, must match the Build's template name.
	Name     string
	BuildID  string
	Image    string
	Runtimes []string
	// BuildOptions is nil for a static image-only definition.
	BuildOptions          *v1alpha1.SandboxTemplateBuildOptions
	Checkpoint            *v1alpha1.CheckpointStrategy
	ArtifactsAcceleration *v1alpha1.ArtifactsAccelerationStrategy
	PersistentContents    []string
}

type ResolveTemplateBuildOptions struct {
	Namespace string
	// Name selects the latest-created Ready Build of a template name.
	Name string
	// Tag instead restricts the selection to that tag's holders, which must
	// include a Ready Build.
	Tag string
	// BuildID instead pins that Build, which must be Ready.
	BuildID string
}

// AssignTemplateBuildTagsOptions merges tags into one named Build's
// annotation: tags the Build already holds keep their assignment time, new
// tags get the current one.
type AssignTemplateBuildTagsOptions struct {
	Namespace string
	Name      string
	BuildID   string
	Tags      []string
}

// RemoveTemplateBuildTagsOptions deletes the named tags from every
// non-deleting Build of the template name.
type RemoveTemplateBuildTagsOptions struct {
	Namespace string
	Name      string
	Tags      []string
}

// TemplateTagEntry projects one held tag of one Build, ready or not, for the
// tag listing route.
type TemplateTagEntry struct {
	Tag        string
	BuildID    string
	AssignedAt time.Time
}

// TemplateTagAssignment projects one ready tag assignment. The
// AssignmentID is deterministic for its (Build UID, tag) pair.
type TemplateTagAssignment struct {
	AssignmentID    string
	BuildID         string
	AssignedAt      time.Time
	BuildCreatedAt  time.Time
	BuildFinishedAt *time.Time
}

// CompareTemplateTagAssignments orders assignments by newest time, then descending ID.
func CompareTemplateTagAssignments(a, b TemplateTagAssignment) int {
	if order := b.AssignedAt.Compare(a.AssignedAt); order != 0 {
		return order
	}
	return cmp.Compare(b.AssignmentID, a.AssignmentID)
}

// TemplateTagGroup projects one ready tag with its ready assignments,
// latest first.
type TemplateTagGroup struct {
	Tag         string
	Assignments []TemplateTagAssignment
}

type CreateCheckpointOptions struct {
	KeepRunning        *bool         `json:"keepRunning,omitempty"`
	TTL                *string       `json:"TTL,omitempty"`
	PersistentContents []string      `json:"persistentMemory"`
	WaitSuccessTimeout time.Duration `json:"waitSuccessTimeout"`
}

// CloneMetrics returns observed creation outcomes, including attempts that
// failed after creation, and the total request duration.
type CloneMetrics struct {
	CreationResults []SandboxCreationResult
	Total           time.Duration
}
