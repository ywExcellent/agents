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

package filter

import (
	"bytes"
	"crypto/subtle"
	"encoding/base64"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"

	"github.com/envoyproxy/envoy/contrib/golang/common/go/api"

	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
)

type buildUpload struct {
	prefix   []byte
	suffix   []byte
	started  bool
	finished bool
}

const buildUploadAPIKeyHeader = "x-api-key"

func (f *sandboxFilter) startBuildUpload(header api.RequestHeaderMap, route sandboxroute.Route, port int, requestPath string, endStream bool) api.StatusType {
	endpoint, err := url.ParseRequestURI(requestPath)
	if err != nil || endpoint.IsAbs() || endpoint.Host != "" || endpoint.EscapedPath() != "/files" || port != utils.RuntimePort || header.Method() != http.MethodPut {
		return f.rejectBuildUpload(http.StatusForbidden)
	}
	query, err := url.ParseQuery(endpoint.RawQuery)
	if err != nil || len(query) != 1 || len(query["build-upload"]) != 1 || !sandboxtemplate.ValidFilesHash(query.Get("build-upload")) {
		return f.rejectBuildUpload(http.StatusForbidden)
	}
	// Build uploads always require the route's token, even when ordinary
	// Sandbox access-token authentication is disabled.
	tokens := header.Values(accessTokenHeader)
	if len(tokens) != 1 || route.AccessToken == "" || subtle.ConstantTimeCompare([]byte(tokens[0]), []byte(route.AccessToken)) != 1 {
		return f.rejectBuildUpload(http.StatusUnauthorized)
	}
	encoding := header.Values("content-encoding")
	if len(encoding) > 1 || len(encoding) == 1 && encoding[0] != "identity" {
		return f.rejectBuildUpload(http.StatusUnsupportedMediaType)
	}
	if !route.CanRouteTraffic() {
		return f.rejectSandboxNotRunning(route.ID)
	}
	hash := query.Get("build-upload")

	var framing bytes.Buffer
	writer := multipart.NewWriter(&framing)
	if _, err := writer.CreateFormFile("file", path.Base(sandboxtemplate.BlobPath(hash))); err != nil {
		return f.rejectBuildUpload(http.StatusInternalServerError)
	}
	prefixLength := framing.Len()
	if err := writer.Close(); err != nil {
		return f.rejectBuildUpload(http.StatusInternalServerError)
	}
	// Only retain multipart framing; payload chunks stay in Envoy's streaming buffer.
	f.upload = &buildUpload{
		prefix: append([]byte(nil), framing.Bytes()[:prefixLength]...),
		suffix: append([]byte(nil), framing.Bytes()[prefixLength:]...),
	}
	header.Set(":method", http.MethodPost)
	header.Set(":path", "/files?"+url.Values{"path": {sandboxtemplate.BlobPath(hash)}, "username": {"root"}}.Encode())
	header.Set("content-type", writer.FormDataContentType())
	header.Del("content-encoding")
	header.Del(buildUploadAPIKeyHeader)
	header.Del(DefaultTrafficAccessTokenHeader)
	header.Del(f.config.GetTrafficAccessTokenHeader())
	header.Set("authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("root:")))
	header.Del("content-length")
	header.Del("transfer-encoding")
	f.callbacks.ClearRouteCache()
	f.applyUpstreamOverrides(route, port)
	if endStream {
		f.finishBuildUpload()
	}
	return api.Continue
}

const buildUploadErrorBody = "build upload is not authorized or cannot be processed"

func (f *sandboxFilter) rejectBuildUpload(code int) api.StatusType {
	f.callbacks.DecoderFilterCallbacks().SendLocalReply(code, buildUploadErrorBody, nil, -1, "build_upload_rejected")
	return api.LocalReply
}

func (f *sandboxFilter) DecodeData(buffer api.BufferInstance, endStream bool) api.StatusType {
	if f.upload == nil || f.upload.finished {
		return api.Continue
	}
	if !f.upload.started {
		if err := buffer.Prepend(f.upload.prefix); err != nil {
			return f.rejectBuildUpload(http.StatusInternalServerError)
		}
		f.upload.started = true
	}
	if endStream {
		if err := buffer.Append(f.upload.suffix); err != nil {
			return f.rejectBuildUpload(http.StatusInternalServerError)
		}
		f.upload.finished = true
	}
	return api.Continue
}

func (f *sandboxFilter) DecodeTrailers(trailers api.RequestTrailerMap) api.StatusType {
	if f.upload != nil {
		if trailers != nil {
			trailers.Del(buildUploadAPIKeyHeader)
		}
		f.finishBuildUpload()
	}
	return api.Continue
}

func (f *sandboxFilter) finishBuildUpload() {
	if f.upload.finished {
		return
	}
	var data []byte
	if !f.upload.started {
		data = append(data, f.upload.prefix...)
		f.upload.started = true
	}
	data = append(data, f.upload.suffix...)
	f.callbacks.DecoderFilterCallbacks().AddData(data, true)
	f.upload.finished = true
}
