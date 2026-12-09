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
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/openkruise/agents/api/v1alpha1"
)

const IndexImage = "spec.image"

func builderName(image string) string {
	sum := sha256.Sum256([]byte(image))
	return "aab-" + hex.EncodeToString(sum[:20])
}

// EnsureBuilder creates a shared builder only when the image has no existing builder.
func EnsureBuilder(ctx context.Context, reader client.Reader, writer client.Writer, image string, prepare func(context.Context, *api.ArtifactsAccelerationBuilder) error) error {
	builders := &api.ArtifactsAccelerationBuilderList{}
	if err := reader.List(ctx, builders, client.MatchingFields{IndexImage: image}); err != nil {
		return fmt.Errorf("read artifacts acceleration builders from informer: %w", err)
	}
	if len(builders.Items) > 0 {
		return nil
	}
	builder := &api.ArtifactsAccelerationBuilder{ObjectMeta: metav1.ObjectMeta{Name: builderName(image)}, Spec: api.ArtifactsAccelerationBuilderSpec{Image: image}}
	if prepare != nil {
		if err := prepare(ctx, builder); err != nil {
			return fmt.Errorf("prepare artifacts acceleration builder: %w", err)
		}
	}
	if err := writer.Create(ctx, builder); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create artifacts acceleration builder: %w", err)
	}
	return nil
}
