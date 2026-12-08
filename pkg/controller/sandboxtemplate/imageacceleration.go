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
	"errors"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	api "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/imageaccelerationbuilder"
)

func setupImageAcceleration(m manager.Manager, options *Options) error {
	enabled, err := imageaccelerationbuilder.Add(m)
	if err != nil || !enabled {
		return err
	}
	options.ImageAcceleration = func(ctx context.Context, version *api.SandboxTemplate) error {
		return requestImageAcceleration(ctx, m.GetCache(), m.GetClient(), version, options.PrepareImageAcceleration)
	}
	return nil
}

func requestImageAcceleration(ctx context.Context, reader client.Reader, writer client.Writer, version *api.SandboxTemplate, prepare func(context.Context, *api.SandboxTemplate, *api.ImageAccelerationBuilder) error) error {
	if version.Spec.Template == nil {
		return nil
	}
	var enrich func(context.Context, *api.ImageAccelerationBuilder) error
	if prepare != nil {
		enrich = func(ctx context.Context, builder *api.ImageAccelerationBuilder) error {
			return prepare(ctx, version, builder)
		}
	}
	var errs []error
	for _, container := range version.Spec.Template.Spec.Containers {
		if container.Image != "" {
			errs = append(errs, imageaccelerationbuilder.Ensure(ctx, reader, writer, container.Image, enrich))
		}
	}
	return errors.Join(errs...)
}
