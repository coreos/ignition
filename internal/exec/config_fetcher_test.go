// Copyright 2026 CoreOS, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package exec

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/coreos/ignition/v2/config/v3_7_experimental/types"
	"github.com/coreos/ignition/v2/internal/log"
	"github.com/coreos/ignition/v2/internal/resource"
	"github.com/coreos/ignition/v2/internal/state"
)

// A config.merge sibling can itself be fetched from an OCI registry. Rendering
// an earlier sibling may replace the fetcher's registry settings with that
// sibling's own (or clear them, if it omits the field), so RenderConfig has to
// restore the accumulated settings before fetching the next sibling. Without
// that, the second sibling below is fetched over HTTPS against a plaintext
// registry and the merge fails.
func TestRenderConfigRestoresParentOCIPolicyAfterNestedRender(t *testing.T) {
	// The nested replace also clears ignition.timeouts, so the replaced config
	// carries its own bound; without one a wrong policy would retry forever
	// instead of failing the test.
	const minimalConfig = `{"ignition":{"version":"3.7.0-experimental","timeouts":{"httpTotal":2}}}`
	blob := []byte(minimalConfig)
	sum := sha256.Sum256(blob)
	blobDigest := "sha256:" + hex.EncodeToString(sum[:])

	var manifestGets atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/first.ign":
			// Replaced by a config that omits ignition.oci.
			_, _ = fmt.Fprintf(w, `{"ignition":{"version":"3.7.0-experimental","config":{"replace":{"source":%q}}}}`, srv.URL+"/replaced.ign")
		case "/replaced.ign":
			_, _ = w.Write(blob)
		case "/v2/org/config/manifests/v1":
			manifestGets.Add(1)
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = fmt.Fprintf(w, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
				`"config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},`+
				`"layers":[{"mediaType":"application/octet-stream","digest":%q,"size":%d}]}`,
				blobDigest, len(blob))
		case "/v2/org/config/blobs/" + blobDigest:
			_, _ = w.Write(blob)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	firstURL := srv.URL + "/first.ign"
	secondURL := fmt.Sprintf("oci://%s/org/config:v1", host)

	insecure := true
	httpTotal := 2

	cfg := types.Config{
		Ignition: types.Ignition{
			Version: "3.7.0-experimental",
			// Bound the retries so a wrong policy fails fast instead of
			// retrying a request that can never succeed.
			Timeouts: types.Timeouts{HTTPTotal: &httpTotal},
			Oci: types.Oci{
				Registries: []types.OciRegistry{
					{Host: host, Insecure: &insecure},
				},
			},
			Config: types.IgnitionConfig{
				Merge: []types.Resource{
					{Source: &firstURL},
					{Source: &secondURL},
				},
			},
		},
	}

	l := log.New(false)
	fetcher := resource.Fetcher{Logger: &l}
	st := state.State{}
	cfgFetcher := ConfigFetcher{
		Logger:  &l,
		Fetcher: &fetcher,
		State:   &st,
	}

	_, err := cfgFetcher.RenderConfig(cfg)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, int32(1), manifestGets.Load(), "the sibling should have been fetched from the registry")
}

// Rendering a merged child that omits ignition.timeouts must not reset the
// parent's total timeout for the next sibling fetch. The second sibling below
// sleeps longer than the parent's deadline, so it must fail with ErrTimeout;
// without the restore it has no deadline at all and succeeds.
func TestRenderConfigRestoresParentTimeoutsAfterNestedRender(t *testing.T) {
	const minimalConfig = `{"ignition":{"version":"3.7.0-experimental"}}`

	var slowGets atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/first.ign":
			// Replaced by a config that omits ignition.timeouts.
			_, _ = fmt.Fprintf(w, `{"ignition":{"version":"3.7.0-experimental","config":{"replace":{"source":%q}}}}`, srv.URL+"/replaced.ign")
		case "/replaced.ign":
			_, _ = w.Write([]byte(minimalConfig))
		case "/slow.ign":
			slowGets.Add(1)
			time.Sleep(3 * time.Second)
			_, _ = w.Write([]byte(minimalConfig))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	firstURL := srv.URL + "/first.ign"
	slowURL := srv.URL + "/slow.ign"
	httpTotal := 1

	cfg := types.Config{
		Ignition: types.Ignition{
			Version:  "3.7.0-experimental",
			Timeouts: types.Timeouts{HTTPTotal: &httpTotal},
			Config: types.IgnitionConfig{
				Merge: []types.Resource{
					{Source: &firstURL},
					{Source: &slowURL},
				},
			},
		},
	}

	l := log.New(false)
	fetcher := resource.Fetcher{Logger: &l}
	if !assert.NoError(t, fetcher.UpdateHttpTimeoutsAndCAs(cfg.Ignition.Timeouts, nil, types.Proxy{})) {
		t.FailNow()
	}
	st := state.State{}
	cfgFetcher := ConfigFetcher{
		Logger:  &l,
		Fetcher: &fetcher,
		State:   &st,
	}

	_, err := cfgFetcher.RenderConfig(cfg)
	assert.ErrorIs(t, err, resource.ErrTimeout, "the sibling should inherit the parent's deadline")
	assert.Equal(t, int32(1), slowGets.Load(), "the slow sibling should have been requested once")
}

// A merge child with its own config.merge list must keep inheriting the
// parent's registry policy for its nested merges. The child and grandchild
// below omit ignition.oci, so without propagating the parent's effective
// settings into the nested render, the second nested sibling is fetched over
// HTTPS against a plaintext registry.
func TestRenderConfigInheritsParentOCIPolicyInNestedMerge(t *testing.T) {
	const minimalConfig = `{"ignition":{"version":"3.7.0-experimental"}}`
	blob := []byte(minimalConfig)
	sum := sha256.Sum256(blob)
	blobDigest := "sha256:" + hex.EncodeToString(sum[:])

	var manifestGets atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/child.ign":
			host := strings.TrimPrefix(srv.URL, "http://")
			_, _ = fmt.Fprintf(w, `{"ignition":{"version":"3.7.0-experimental",`+
				`"timeouts":{"httpTotal":2},"config":{"merge":[`+
				`{"source":%q},{"source":%q}]}}}`,
				srv.URL+"/grandchild.ign",
				fmt.Sprintf("oci://%s/org/config:v1", host))
		case "/grandchild.ign":
			_, _ = w.Write(blob)
		case "/v2/org/config/manifests/v1":
			manifestGets.Add(1)
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			_, _ = fmt.Fprintf(w, `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
				`"config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},`+
				`"layers":[{"mediaType":"application/octet-stream","digest":%q,"size":%d}]}`,
				blobDigest, len(blob))
		case "/v2/org/config/blobs/" + blobDigest:
			_, _ = w.Write(blob)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	childURL := srv.URL + "/child.ign"
	insecure := true

	cfg := types.Config{
		Ignition: types.Ignition{
			Version: "3.7.0-experimental",
			Oci: types.Oci{
				Registries: []types.OciRegistry{
					{Host: host, Insecure: &insecure},
				},
			},
			Config: types.IgnitionConfig{
				Merge: []types.Resource{
					{Source: &childURL},
				},
			},
		},
	}

	l := log.New(false)
	fetcher := resource.Fetcher{Logger: &l}
	st := state.State{}
	cfgFetcher := ConfigFetcher{
		Logger:  &l,
		Fetcher: &fetcher,
		State:   &st,
	}

	_, err := cfgFetcher.RenderConfig(cfg)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, int32(1), manifestGets.Load(), "the nested sibling should inherit the parent's registry policy")
}

// A merge child with its own config.merge list must keep inheriting the
// parent's total timeout for its nested sibling fetches. The nested slow
// sibling sleeps longer than the parent's deadline, so it must fail with
// ErrTimeout.
func TestRenderConfigInheritsParentTimeoutsInNestedMerge(t *testing.T) {
	const minimalConfig = `{"ignition":{"version":"3.7.0-experimental"}}`

	var slowGets atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/child.ign":
			_, _ = fmt.Fprintf(w, `{"ignition":{"version":"3.7.0-experimental","config":{"merge":[`+
				`{"source":%q},{"source":%q}]}}}`, srv.URL+"/grandchild.ign", srv.URL+"/slow.ign")
		case "/grandchild.ign":
			_, _ = w.Write([]byte(minimalConfig))
		case "/slow.ign":
			slowGets.Add(1)
			time.Sleep(3 * time.Second)
			_, _ = w.Write([]byte(minimalConfig))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	childURL := srv.URL + "/child.ign"
	httpTotal := 1

	cfg := types.Config{
		Ignition: types.Ignition{
			Version:  "3.7.0-experimental",
			Timeouts: types.Timeouts{HTTPTotal: &httpTotal},
			Config: types.IgnitionConfig{
				Merge: []types.Resource{
					{Source: &childURL},
				},
			},
		},
	}

	l := log.New(false)
	fetcher := resource.Fetcher{Logger: &l}
	if !assert.NoError(t, fetcher.UpdateHttpTimeoutsAndCAs(cfg.Ignition.Timeouts, nil, types.Proxy{})) {
		t.FailNow()
	}
	st := state.State{}
	cfgFetcher := ConfigFetcher{
		Logger:  &l,
		Fetcher: &fetcher,
		State:   &st,
	}

	_, err := cfgFetcher.RenderConfig(cfg)
	assert.ErrorIs(t, err, resource.ErrTimeout, "the nested sibling should inherit the parent's deadline")
	assert.Equal(t, int32(1), slowGets.Load(), "the slow nested sibling should have been requested once")
}
