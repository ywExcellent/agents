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

package artifactsaccelerationbuilder

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/recorder"

	api "github.com/openkruise/agents/api/v1alpha1"
	agentsclient "github.com/openkruise/agents/client"
)

const pollInterval = 30 * time.Second

type Options struct {
	// Provision returns Failed only for terminal provider errors.
	Provision func(context.Context, *api.ArtifactsAccelerationBuilder) (api.ArtifactsAccelerationBuilderPhase, error)
}

// SetupHook is nil in community builds; internal registrations supply a provider.
var SetupHook func(manager.Manager, *Options) error

type Reconciler struct {
	client.Client
	Options  Options
	Recorder recorder.EventRecorder
}

// +kubebuilder:rbac:groups=agents.kruise.io,resources=artifactsaccelerationbuilders,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=agents.kruise.io,resources=artifactsaccelerationbuilders/status,verbs=get;patch

func Add(m manager.Manager) (bool, error) {
	genericClient := agentsclient.GetGenericClient()
	if genericClient == nil {
		return false, nil
	}
	resources, err := genericClient.DiscoveryClient.ServerResourcesForGroupVersion(api.GroupVersion.String())
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("discover artifacts acceleration builder: %w", err)
	}
	if !slices.ContainsFunc(resources.APIResources, func(resource metav1.APIResource) bool {
		return resource.Kind == api.ArtifactsAccelerationBuilderControllerKind.Kind
	}) {
		return false, nil
	}
	if err := m.GetFieldIndexer().IndexField(context.Background(), &api.ArtifactsAccelerationBuilder{}, IndexImage, func(obj client.Object) []string {
		return []string{obj.(*api.ArtifactsAccelerationBuilder).Spec.Image}
	}); err != nil {
		return false, err
	}
	var options Options
	if SetupHook != nil {
		if err := SetupHook(m, &options); err != nil {
			return false, err
		}
	}
	r := &Reconciler{Client: m.GetClient(), Options: options, Recorder: m.GetEventRecorder("artifacts-acceleration-builder")}
	if err := ctrl.NewControllerManagedBy(m).Named("artifacts-acceleration-builder").For(&api.ArtifactsAccelerationBuilder{}).Complete(r); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if err := ctx.Err(); err != nil {
		return ctrl.Result{}, err
	}
	builder := &api.ArtifactsAccelerationBuilder{}
	if err := r.Get(ctx, req.NamespacedName, builder); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if builder.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	if builder.Status.ObservedGeneration == builder.Generation && (builder.Status.Phase == api.ArtifactsAccelerationBuilderReady || builder.Status.Phase == api.ArtifactsAccelerationBuilderFailed) {
		return ctrl.Result{}, nil
	}
	if r.Options.Provision == nil {
		return ctrl.Result{}, r.setStatus(ctx, builder, api.ArtifactsAccelerationBuilderPending, "ProviderNotConfigured", "No artifacts acceleration provider is configured.")
	}
	if err := r.setStatus(ctx, builder, api.ArtifactsAccelerationBuilderCreating, "Creating", "Artifacts acceleration is in progress."); err != nil {
		return ctrl.Result{}, err
	}
	phase, err := r.Options.Provision(ctx, builder)
	if err != nil && phase != api.ArtifactsAccelerationBuilderFailed {
		return ctrl.Result{}, fmt.Errorf("provision artifacts acceleration for %q: %w", builder.Spec.Image, err)
	}
	switch phase {
	case api.ArtifactsAccelerationBuilderReady:
		return ctrl.Result{}, r.setStatus(ctx, builder, phase, "AccelerationReady", "Artifacts acceleration is ready.")
	case api.ArtifactsAccelerationBuilderFailed:
		if err != nil {
			klog.FromContext(ctx).Error(err, "artifacts acceleration provisioning failed", "builder", builder.Name, "image", builder.Spec.Image)
		}
		return ctrl.Result{}, r.setStatus(ctx, builder, phase, "ProvisioningFailed", "The provider could not prepare artifacts acceleration.")
	default:
		return ctrl.Result{RequeueAfter: pollInterval}, nil
	}
}

func (r *Reconciler) setStatus(ctx context.Context, builder *api.ArtifactsAccelerationBuilder, phase api.ArtifactsAccelerationBuilderPhase, reason, message string) error {
	before := builder.DeepCopy()
	builder.Status.Phase = phase
	builder.Status.ObservedGeneration = builder.Generation
	status := metav1.ConditionFalse
	if phase == api.ArtifactsAccelerationBuilderReady {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&builder.Status.Conditions, metav1.Condition{Type: "Ready", Status: status, Reason: reason, Message: message, ObservedGeneration: builder.Generation})
	if equality.Semantic.DeepEqual(before.Status, builder.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, builder, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	if phase == api.ArtifactsAccelerationBuilderFailed && r.Recorder != nil {
		r.Recorder.Eventf(builder, nil, corev1.EventTypeWarning, reason, "ProvisionArtifactsAcceleration", "%s", message)
	}
	return nil
}
