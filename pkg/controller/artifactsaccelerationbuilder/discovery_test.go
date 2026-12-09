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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	api "github.com/openkruise/agents/api/v1alpha1"
	agentsclient "github.com/openkruise/agents/client"
)

func TestArtifactsAccelerationBuilderRegistration(t *testing.T) {
	hook := SetupHook
	SetupHook = nil
	t.Cleanup(func() { SetupHook = hook })
	for _, tt := range []struct {
		name      string
		code      int
		installed bool
		enabled   bool
		failed    bool
	}{
		{name: "optional API group absent", code: 404},
		{name: "group without ArtifactsAccelerationBuilder", code: 200},
		{name: "discovery unavailable", code: 503, failed: true},
		{name: "installed", code: 200, installed: true, enabled: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var response interface{}
				switch request.URL.Path {
				case "/api":
					response = metav1.APIVersions{Versions: []string{"v1"}}
				case "/api/v1":
					response = metav1.APIResourceList{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "events", Kind: "Event", Namespaced: true, Verbs: metav1.Verbs{"create"}}}}
				case "/apis":
					version := metav1.GroupVersionForDiscovery{GroupVersion: api.GroupVersion.String(), Version: api.GroupVersion.Version}
					response = metav1.APIGroupList{Groups: []metav1.APIGroup{{Name: api.GroupVersion.Group, Versions: []metav1.GroupVersionForDiscovery{version}, PreferredVersion: version}}}
				case "/apis/" + api.GroupVersion.String():
					w.WriteHeader(tt.code)
					if tt.code != http.StatusOK {
						reason := metav1.StatusReasonNotFound
						if tt.code == http.StatusServiceUnavailable {
							reason = metav1.StatusReasonServiceUnavailable
						}
						response = metav1.Status{Status: metav1.StatusFailure, Reason: reason, Code: int32(tt.code)}
					} else {
						resources := []metav1.APIResource{}
						if tt.installed {
							resources = append(resources, metav1.APIResource{Name: "artifactsaccelerationbuilders", SingularName: "artifactsaccelerationbuilder", Kind: "ArtifactsAccelerationBuilder", Verbs: metav1.Verbs{"get", "list", "watch", "create"}})
						}
						response = metav1.APIResourceList{GroupVersion: api.GroupVersion.String(), APIResources: resources}
					}
				default:
					t.Errorf("unexpected Kubernetes request %s", request.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					response = metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: 404}
				}
				assert.NoError(t, json.NewEncoder(w).Encode(response))
			}))
			defer server.Close()
			require.NoError(t, agentsclient.NewRegistry(&rest.Config{Host: server.URL}))
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, api.AddToScheme(scheme))
			mgr, err := ctrl.NewManager(&rest.Config{Host: server.URL}, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0"})
			require.NoError(t, err)
			enabled, err := Add(mgr)
			require.Equal(t, tt.enabled, enabled)
			if tt.failed {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
