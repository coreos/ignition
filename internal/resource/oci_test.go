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

package resource

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/vincent-petithory/dataurl"

	"github.com/coreos/ignition/v2/config/shared/errors"
	"github.com/coreos/ignition/v2/config/v3_7_experimental/types"
	"github.com/coreos/ignition/v2/internal/log"
	"github.com/coreos/ignition/v2/internal/util"
)

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func sha512Digest(b []byte) string {
	sum := sha512.Sum512(b)
	return "sha512:" + hex.EncodeToString(sum[:])
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	_, err := gw.Write(data)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	if !assert.NoError(t, gw.Close()) {
		t.FailNow()
	}
	return buf.Bytes()
}

func newTestFetcherWithTLSServer(t *testing.T, servers ...*httptest.Server) *Fetcher {
	t.Helper()
	l := log.New(false)
	f := &Fetcher{Logger: &l}
	var cas []types.Resource
	for _, srv := range servers {
		if srv.TLS == nil || len(srv.TLS.Certificates) == 0 {
			continue
		}
		pemBytes := pem.EncodeToMemory(&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: srv.TLS.Certificates[0].Certificate[0],
		})
		src := dataurl.EncodeBytes(pemBytes)
		cas = append(cas, types.Resource{Source: &src})
	}
	timeout := 5
	if !assert.NoError(t, f.UpdateHttpTimeoutsAndCAs(types.Timeouts{HTTPTotal: &timeout}, cas, types.Proxy{})) {
		t.FailNow()
	}
	return f
}

func makeSingleLayerManifest(t *testing.T, mediaType string, blob []byte, digest string) []byte {
	t.Helper()
	size := int64(len(blob))
	m := ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaType,
		ArtifactType:  "application/vnd.coreos.ignition+json",
		Layers: []ociDescriptor{
			{
				MediaType: "application/octet-stream",
				Digest:    digest,
				Size:      &size,
			},
		},
	}
	raw, err := json.Marshal(m)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	return raw
}

func TestFetchFromOCI_HTTPSAndRefs(t *testing.T) {
	payload := []byte(`{"ignition":{"version":"3.7.0-experimental"}}`)
	blobDigest := sha256Digest(payload)
	manifestBytes := makeSingleLayerManifest(t, mediaTypeOCIManifest, payload, blobDigest)
	manifestDigest := sha256Digest(manifestBytes)

	var seenManifestRef string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/org/config/manifests/"):
			seenManifestRef = strings.TrimPrefix(r.URL.Path, "/v2/org/config/manifests/")
			assert.Contains(t, r.Header.Get("Accept"), mediaTypeOCIManifest)
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestBytes)
		case r.URL.Path == "/v2/org/config/blobs/"+blobDigest:
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")

	tests := []struct {
		name        string
		ociURL      string
		expectedRef string
	}{
		{
			name:        "default latest tag",
			ociURL:      fmt.Sprintf("oci://%s/org/config", host),
			expectedRef: "latest",
		},
		{
			name:        "explicit tag",
			ociURL:      fmt.Sprintf("oci://%s/org/config:v1.2.3", host),
			expectedRef: "v1.2.3",
		},
		{
			name:        "explicit digest",
			ociURL:      fmt.Sprintf("oci://%s/org/config@%s", host, manifestDigest),
			expectedRef: manifestDigest,
		},
		{
			name:        "tag and digest prefers digest",
			ociURL:      fmt.Sprintf("oci://%s/org/config:v1.2.3@%s", host, manifestDigest),
			expectedRef: manifestDigest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seenManifestRef = ""
			u, err := url.Parse(tc.ociURL)
			if !assert.NoError(t, err) {
				t.FailNow()
			}

			// A fresh Fetcher per case: manifests are cached per process.
			fetcher := newTestFetcherWithTLSServer(t, srv)
			got, err := fetcher.FetchToBuffer(*u, FetchOptions{})
			if !assert.NoError(t, err) {
				t.FailNow()
			}
			assert.Equal(t, payload, got)
			assert.Equal(t, tc.expectedRef, seenManifestRef)
		})
	}

	// Also verify Fetch() writing directly to an *os.File.
	t.Run("Fetch to file", func(t *testing.T) {
		tmp, err := os.CreateTemp(t.TempDir(), "oci-*")
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		defer func() { _ = tmp.Close() }()

		u, err := url.Parse(fmt.Sprintf("oci://%s/org/config:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		fetcher := newTestFetcherWithTLSServer(t, srv)
		if !assert.NoError(t, fetcher.Fetch(*u, tmp, FetchOptions{})) {
			t.FailNow()
		}

		written, err := os.ReadFile(tmp.Name())
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, payload, written)
	})
}

func TestFetchFromOCI_PinsAcceptEncoding(t *testing.T) {
	payload := []byte("content-addressed bytes")
	blobDigest := sha256Digest(payload)
	manifestBytes := makeSingleLayerManifest(t, mediaTypeOCIManifest, payload, blobDigest)

	var mu sync.Mutex
	seen := map[string][]string{}
	record := func(kind string, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		seen[kind] = r.Header.Values("Accept-Encoding")
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/org/enc/manifests/"):
			record("manifest", r)
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestBytes)
		case r.URL.Path == "/v2/org/enc/blobs/"+blobDigest:
			record("blob", r)
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)
	u, err := url.Parse(fmt.Sprintf("oci://%s/org/enc:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	_, err = f.FetchToBuffer(*u, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	// Go's transport transparently decompresses when the caller does not pin
	// Accept-Encoding, which would make the OCI digest of a content-addressed
	// blob unverifiable. Both requests must ask for the bytes as stored.
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"identity"}, seen["manifest"])
	assert.Equal(t, []string{"identity"}, seen["blob"])
}

func TestFetchFromOCI_MultiLayerSelectors(t *testing.T) {
	type artifact struct {
		title     string
		mediaType string
		payload   []byte
	}
	artifacts := []artifact{
		{"zoxide.raw", "application/octet-stream", []byte("zoxide-bytes")},
		{"htop.raw", "application/octet-stream", []byte("htop-bytes")},
		{"btop.raw", "application/vnd.fedora.sysext", []byte("btop-bytes")},
	}

	layers := make([]ociDescriptor, 0, len(artifacts))
	blobs := map[string][]byte{}
	for _, a := range artifacts {
		digest := sha256Digest(a.payload)
		size := int64(len(a.payload))
		blobs[digest] = a.payload
		layers = append(layers, ociDescriptor{
			MediaType:   a.mediaType,
			Digest:      digest,
			Size:        &size,
			Annotations: map[string]string{ociAnnotationTitle: a.title},
		})
	}

	manifestBytes, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		Layers:        layers,
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	manifestDigest := sha256Digest(manifestBytes)

	// A second artifact whose layers share a title, to exercise ambiguity.
	dupPayloadA, dupPayloadB := []byte("dup-a"), []byte("dup-b")
	dupManifestBytes, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: sha256Digest(dupPayloadA),
				Annotations: map[string]string{ociAnnotationTitle: "same.raw"}},
			{MediaType: "application/octet-stream", Digest: sha256Digest(dupPayloadB),
				Annotations: map[string]string{ociAnnotationTitle: "same.raw"}},
		},
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	blobs[sha256Digest(dupPayloadA)] = dupPayloadA
	blobs[sha256Digest(dupPayloadB)] = dupPayloadB

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/org/multi/manifests/dup"):
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(dupManifestBytes)
		case strings.HasPrefix(r.URL.Path, "/v2/org/multi/manifests/"):
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestBytes)
		case strings.HasPrefix(r.URL.Path, "/v2/org/multi/blobs/"):
			payload, ok := blobs[strings.TrimPrefix(r.URL.Path, "/v2/org/multi/blobs/")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	tests := []struct {
		name    string
		url     string
		payload []byte
		errMsg  string
	}{
		{
			name:    "select by title",
			url:     fmt.Sprintf("oci://%s/org/multi:v1?title=htop.raw", host),
			payload: artifacts[1].payload,
		},
		{
			name:    "select by mediaType",
			url:     fmt.Sprintf("oci://%s/org/multi:v1?mediaType=application/vnd.fedora.sysext", host),
			payload: artifacts[2].payload,
		},
		{
			name:    "select by digest",
			url:     fmt.Sprintf("oci://%s/org/multi:v1?digest=%s", host, sha256Digest(artifacts[0].payload)),
			payload: artifacts[0].payload,
		},
		{
			name:    "select by index",
			url:     fmt.Sprintf("oci://%s/org/multi:v1?index=1", host),
			payload: artifacts[1].payload,
		},
		{
			name:    "select first layer by index",
			url:     fmt.Sprintf("oci://%s/org/multi:v1?index=0", host),
			payload: artifacts[0].payload,
		},
		{
			name:    "select by title with pinned manifest digest",
			url:     fmt.Sprintf("oci://%s/org/multi@%s?title=btop.raw", host, manifestDigest),
			payload: artifacts[2].payload,
		},
		{
			name:   "index out of range",
			url:    fmt.Sprintf("oci://%s/org/multi:v1?index=9", host),
			errMsg: "out of range for a manifest with 3 layers",
		},
		{
			name:   "no layer matches",
			url:    fmt.Sprintf("oci://%s/org/multi:v1?title=nope.raw", host),
			errMsg: `title "nope.raw" matches 0 layers; candidates: 0:zoxide.raw`,
		},
		{
			name:   "no mediaType matches",
			url:    fmt.Sprintf("oci://%s/org/multi:v1?mediaType=application/nope", host),
			errMsg: `mediaType "application/nope" matches 0 layers`,
		},
		{
			name:   "no digest matches",
			url:    fmt.Sprintf("oci://%s/org/multi:v1?digest=%s", host, sha256Digest([]byte("absent"))),
			errMsg: "matches 0 layers",
		},
		{
			name:    "digest selector with pinned manifest digest",
			url:     fmt.Sprintf("oci://%s/org/multi@%s?digest=%s", host, manifestDigest, sha256Digest(artifacts[1].payload)),
			payload: artifacts[1].payload,
		},
		{
			name:   "ambiguous title",
			url:    fmt.Sprintf("oci://%s/org/multi:dup?title=same.raw", host),
			errMsg: `title "same.raw" matches 2 layers`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.url)
			if !assert.NoError(t, err) {
				t.FailNow()
			}
			got, err := f.FetchToBuffer(*u, FetchOptions{})
			if tc.errMsg != "" {
				if !assert.Error(t, err) {
					t.FailNow()
				}
				assert.Contains(t, err.Error(), tc.errMsg)
				return
			}
			if !assert.NoError(t, err) {
				t.FailNow()
			}
			assert.Equal(t, tc.payload, got)
		})
	}
}

func TestFetchFromOCI_ImageIndexWithLayerSelector(t *testing.T) {
	first, second := []byte("indexed-first"), []byte("indexed-second")
	firstDigest, secondDigest := sha256Digest(first), sha256Digest(second)
	firstSize, secondSize := int64(len(first)), int64(len(second))

	childManifest, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: firstDigest, Size: &firstSize,
				Annotations: map[string]string{ociAnnotationTitle: "first.raw"}},
			{MediaType: "application/octet-stream", Digest: secondDigest, Size: &secondSize,
				Annotations: map[string]string{ociAnnotationTitle: "second.raw"}},
		},
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	childDigest := sha256Digest(childManifest)
	childSize := int64(len(childManifest))

	index, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIIndex,
		Manifests: []ociDescriptor{
			{
				MediaType: mediaTypeOCIManifest,
				Digest:    childDigest,
				Size:      &childSize,
				Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
			},
		},
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/idx/manifests/v1":
			w.Header().Set("Content-Type", mediaTypeOCIIndex)
			_, _ = w.Write(index)
		case "/v2/org/idx/manifests/" + childDigest:
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(childManifest)
		case "/v2/org/idx/blobs/" + firstDigest:
			_, _ = w.Write(first)
		case "/v2/org/idx/blobs/" + secondDigest:
			_, _ = w.Write(second)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	// The selector must apply to the layers of the resolved child manifest,
	// not to the index entries.
	u, err := url.Parse(fmt.Sprintf("oci://%s/org/idx:v1?title=second.raw", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	got, err := f.FetchToBuffer(*u, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, second, got)
}

func TestFetchFromOCI_UntitledLayerCandidates(t *testing.T) {
	manifest, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: sha256Digest([]byte("x"))},
			{MediaType: "application/octet-stream", Digest: sha256Digest([]byte("y"))},
		},
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", mediaTypeOCIManifest)
		_, _ = w.Write(manifest)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	// Layers without a title annotation must not panic and must render as
	// <untitled> in the candidate list.
	u, err := url.Parse(fmt.Sprintf("oci://%s/org/untitled:v1?title=x.raw", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	_, err = f.FetchToBuffer(*u, FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "0:<untitled>")
	assert.Contains(t, err.Error(), "1:<untitled>")
}

func TestFetchFromOCI_ManyLayerCandidates(t *testing.T) {
	const layerCount = 10
	layers := make([]ociDescriptor, 0, layerCount)
	for i := 0; i < layerCount; i++ {
		layers = append(layers, ociDescriptor{
			MediaType:   "application/octet-stream",
			Digest:      sha256Digest([]byte(fmt.Sprintf("layer-%d", i))),
			Annotations: map[string]string{ociAnnotationTitle: fmt.Sprintf("file-%d.raw", i)},
		})
	}
	manifest, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		Layers:        layers,
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", mediaTypeOCIManifest)
		_, _ = w.Write(manifest)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	// The candidate list is bounded so a large artifact cannot produce an
	// unbounded error message.
	u, err := url.Parse(fmt.Sprintf("oci://%s/org/many:v1?title=nope.raw", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	_, err = f.FetchToBuffer(*u, FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "file-7.raw")
	assert.NotContains(t, err.Error(), "file-8.raw")
	assert.Contains(t, err.Error(), "and 2 more")
}

func TestFetchFromOCI_CachesManifestAndToken(t *testing.T) {
	first, second := []byte("cached-first"), []byte("cached-second")
	firstDigest, secondDigest := sha256Digest(first), sha256Digest(second)
	firstSize, secondSize := int64(len(first)), int64(len(second))

	manifest, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: firstDigest, Size: &firstSize,
				Annotations: map[string]string{ociAnnotationTitle: "first.raw"}},
			{MediaType: "application/octet-stream", Digest: secondDigest, Size: &secondSize,
				Annotations: map[string]string{ociAnnotationTitle: "second.raw"}},
		},
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	const token = "cache-token"
	var manifestGets, tokenRequests, blobGets atomic.Int32

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"` + token + `"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/org/cache/manifests/v45":
			manifestGets.Add(1)
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifest)
		case "/v2/org/cache/blobs/" + firstDigest:
			blobGets.Add(1)
			_, _ = w.Write(first)
		case "/v2/org/cache/blobs/" + secondDigest:
			blobGets.Add(1)
			_, _ = w.Write(second)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	for _, tc := range []struct {
		title   string
		payload []byte
	}{
		{"first.raw", first},
		{"second.raw", second},
	} {
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/cache:v45?title=%s", host, tc.title))
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		got, err := f.FetchToBuffer(*u, FetchOptions{})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, tc.payload, got)
	}

	// Selecting two layers of one artifact must resolve the manifest and the
	// bearer token once, and fetch each layer once.
	assert.Equal(t, int32(1), manifestGets.Load(), "manifest should be fetched once")
	assert.Equal(t, int32(1), tokenRequests.Load(), "token should be exchanged once")
	assert.Equal(t, int32(2), blobGets.Load(), "each layer should be fetched once")
}

// Stages receive a copy of the Fetcher, so the cache must be seeded before
// those copies are made or it would be discarded between file fetches.
func TestFetchFromOCI_CacheSharedByFetcherCopies(t *testing.T) {
	payload := []byte("copy-shared")
	blobDigest := sha256Digest(payload)
	manifest := makeSingleLayerManifest(t, mediaTypeOCIManifest, payload, blobDigest)

	var manifestGets atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/org/copied/manifests/"):
			manifestGets.Add(1)
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifest)
		case r.URL.Path == "/v2/org/copied/blobs/"+blobDigest:
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)
	f.UpdateOCIConfig(types.Oci{})

	// Model the stage: every fetch happens on a fresh copy of the Fetcher.
	fetch := func() {
		stageFetcher := *f
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/copied:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		got, err := stageFetcher.FetchToBuffer(*u, FetchOptions{})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, payload, got)
	}
	fetch()
	fetch()

	assert.Equal(t, int32(1), manifestGets.Load(), "manifest should be fetched once across Fetcher copies")
}

// The cache must not leak entries between artifacts.
func TestFetchFromOCI_CacheIsolatesArtifacts(t *testing.T) {
	first, second := []byte("repo-one"), []byte("repo-two")
	digests := map[string][]byte{
		"/v2/org/one/blobs/" + sha256Digest(first):  first,
		"/v2/org/two/blobs/" + sha256Digest(second): second,
	}
	var manifestGets atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/org/one/manifests/"):
			manifestGets.Add(1)
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(makeSingleLayerManifest(t, mediaTypeOCIManifest, first, sha256Digest(first)))
		case strings.HasPrefix(r.URL.Path, "/v2/org/two/manifests/"):
			manifestGets.Add(1)
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(makeSingleLayerManifest(t, mediaTypeOCIManifest, second, sha256Digest(second)))
		default:
			if payload, ok := digests[r.URL.Path]; ok {
				_, _ = w.Write(payload)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	for repo, want := range map[string][]byte{"one": first, "two": second} {
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/%s:v1", host, repo))
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		got, err := f.FetchToBuffer(*u, FetchOptions{})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, want, got)
	}
	assert.Equal(t, int32(2), manifestGets.Load(), "each artifact needs its own manifest")
}

// A token refreshed while fetching a blob must replace the cached one.
func TestFetchFromOCI_RefreshesCachedToken(t *testing.T) {
	first, second := []byte("stale-first"), []byte("stale-second")
	firstDigest, secondDigest := sha256Digest(first), sha256Digest(second)
	firstSize, secondSize := int64(len(first)), int64(len(second))

	manifest, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: firstDigest, Size: &firstSize,
				Annotations: map[string]string{ociAnnotationTitle: "first.raw"}},
			{MediaType: "application/octet-stream", Digest: secondDigest, Size: &secondSize,
				Annotations: map[string]string{ociAnnotationTitle: "second.raw"}},
		},
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	var (
		mu          sync.Mutex
		issued      []string
		tokenGets   atomic.Int32
		blobServed  atomic.Int32
		latestToken string
	)
	issue := func() string {
		mu.Lock()
		defer mu.Unlock()
		token := fmt.Sprintf("tok%d", len(issued))
		issued = append(issued, token)
		latestToken = token
		return token
	}
	valid := func(candidate string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, t := range issued {
			if t == candidate {
				return true
			}
		}
		return false
	}
	isLatest := func(candidate string) bool {
		mu.Lock()
		defer mu.Unlock()
		return candidate != "" && candidate == latestToken
	}

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenGets.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"` + issue() + `"}`))
			return
		}
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !valid(bearer) {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/org/stale/manifests/v45":
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifest)
		case "/v2/org/stale/blobs/" + firstDigest, "/v2/org/stale/blobs/" + secondDigest:
			// Blobs only accept the newest token, so the cached one goes
			// stale once the test rotates it.
			if !isLatest(bearer) {
				w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg"`, srv.URL))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			blobServed.Add(1)
			if r.URL.Path == "/v2/org/stale/blobs/"+firstDigest {
				_, _ = w.Write(first)
			} else {
				_, _ = w.Write(second)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	for i, tc := range []struct {
		title   string
		payload []byte
	}{
		{"first.raw", first},
		{"second.raw", second},
	} {
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/stale:v45?title=%s", host, tc.title))
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		got, err := f.FetchToBuffer(*u, FetchOptions{})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, tc.payload, got)
		if i == 0 {
			// Rotate the token so the cached one is stale for the next blob.
			// The manifest is cached, so only the blob request is affected.
			issue()
		}
	}
	assert.Equal(t, int32(2), blobServed.Load())
	// One exchange to read the manifest, one after the rotation.
	assert.Equal(t, int32(2), tokenGets.Load(), "the stale blob token should trigger exactly one refresh")

	// The refreshed token must be cached: another fetch must not exchange
	// again. Removing the blob-token cache update makes this fail.
	u, err := url.Parse(fmt.Sprintf("oci://%s/org/stale:v45?title=first.raw", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	got, err := f.FetchToBuffer(*u, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, first, got)
	assert.Equal(t, int32(2), tokenGets.Load(), "the refreshed token should be reused without another exchange")
}

func TestEffectiveOCIMediaType(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
		want        string
	}{
		{"body wins over header", mediaTypeOCIManifest, mediaTypeOCIIndex, mediaTypeOCIIndex},
		{"content-type with params", mediaTypeOCIManifest + "; charset=utf-8", "", mediaTypeOCIManifest},
		{"content-type only", mediaTypeDockerManifest, "", mediaTypeDockerManifest},
		{"malformed content-type", "not a media type;", "", "not a media type"},
		{"both empty", "", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, effectiveOCIMediaType(tc.contentType, tc.body))
		})
	}
}

func TestSelectOCIIndexManifestVariants(t *testing.T) {
	descriptor := func(variant, digest string) ociDescriptor {
		return ociDescriptor{
			MediaType: mediaTypeOCIManifest,
			Digest:    digest,
			Platform:  &ocispec.Platform{OS: "linux", Architecture: "arm64", Variant: variant},
		}
	}
	preferred := descriptor("", sha256Digest([]byte("default")))
	odd := descriptor("v9", sha256Digest([]byte("odd")))

	// The default arm64 variant must win over a non-default one, whatever the
	// order in the index.
	got, err := selectOCIIndexManifest([]ociDescriptor{odd, preferred}, "linux", "arm64")
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, preferred.Digest, got.Digest)

	// Without a default variant, fall back to the one that is present.
	got, err = selectOCIIndexManifest([]ociDescriptor{odd}, "linux", "arm64")
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, odd.Digest, got.Digest)

	// Descriptors without a platform are skipped.
	_, err = selectOCIIndexManifest([]ociDescriptor{{Digest: odd.Digest}}, "linux", "arm64")
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "no manifest matching platform")
}

// Manifests served without a mediaType in the body (Docker registries have
// done this) must be classified from the Content-Type header.
func TestFetchFromOCI_MediaTypeFromContentType(t *testing.T) {
	payload := []byte("no-body-media-type")
	blobDigest := sha256Digest(payload)
	size := int64(len(payload))

	// Marshal without the MediaType field.
	manifest, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		Layers:        []ociDescriptor{{MediaType: "application/octet-stream", Digest: blobDigest, Size: &size}},
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	// The document must carry no top-level mediaType (layers still do).
	var probe map[string]json.RawMessage
	if !assert.NoError(t, json.Unmarshal(manifest, &probe)) {
		t.FailNow()
	}
	_, hasMediaType := probe["mediaType"]
	assert.False(t, hasMediaType, "test manifest should not set a top-level mediaType")

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/notype/manifests/v1":
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifest)
		case "/v2/org/notype/blobs/" + blobDigest:
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)
	u, err := url.Parse(fmt.Sprintf("oci://%s/org/notype:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	got, err := f.FetchToBuffer(*u, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)
}

// An ambiguous selector must report positions in the manifest, because that is
// what ?index= takes.
func TestFetchFromOCI_AmbiguousSelectorReportsManifestIndices(t *testing.T) {
	payloads := [][]byte{[]byte("layer-zero"), []byte("layer-one"), []byte("layer-two")}
	titles := []string{"zero.raw", "dup.raw", "dup.raw"}
	layers := make([]ociDescriptor, 0, len(payloads))
	blobs := map[string][]byte{}
	for i, payload := range payloads {
		digest := sha256Digest(payload)
		size := int64(len(payload))
		blobs[digest] = payload
		layers = append(layers, ociDescriptor{
			MediaType:   "application/octet-stream",
			Digest:      digest,
			Size:        &size,
			Annotations: map[string]string{ociAnnotationTitle: titles[i]},
		})
	}
	manifest, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		Layers:        layers,
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v2/org/amb/manifests/") {
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifest)
			return
		}
		if payload, ok := blobs[strings.TrimPrefix(r.URL.Path, "/v2/org/amb/blobs/")]; ok {
			_, _ = w.Write(payload)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	u, err := url.Parse(fmt.Sprintf("oci://%s/org/amb:v1?title=dup.raw", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	_, err = f.FetchToBuffer(*u, FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	// Positions 1 and 2 of the manifest, not 0 and 1 of the match set.
	assert.Contains(t, err.Error(), "1:dup.raw")
	assert.Contains(t, err.Error(), "2:dup.raw")

	// The suggested ?index= must select the layer at that manifest position.
	u, err = url.Parse(fmt.Sprintf("oci://%s/org/amb:v1?index=2", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	got, err := f.FetchToBuffer(*u, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payloads[2], got)
}

func TestFetchFromOCI_SizeLimits(t *testing.T) {
	t.Run("manifest too large", func(t *testing.T) {
		big := bytes.Repeat([]byte("a"), maxOCIManifestSize+1)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(big)))
			_, _ = w.Write(big)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/big:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		_, err = f.FetchToBuffer(*u, FetchOptions{})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "exceeds maximum size")
	})

	t.Run("token too large", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"token":"` + strings.Repeat("a", 256*1024) + `"}`))
				return
			}
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/tok:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		_, err = f.FetchToBuffer(*u, FetchOptions{})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.ErrorIs(t, err, ErrFailed)
	})
}

func TestFetchFromOCI_ImageIndexResolution(t *testing.T) {
	payload := []byte("sysext raw image payload")
	blobDigest := sha256Digest(payload)
	archManifest := makeSingleLayerManifest(t, mediaTypeOCIManifest, payload, blobDigest)
	archManifestDigest := sha256Digest(archManifest)
	archSize := int64(len(archManifest))

	otherArch := "s390x"
	if runtime.GOARCH == "s390x" {
		otherArch = "amd64"
	}

	index := ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIIndex,
		Manifests: []ociDescriptor{
			{
				MediaType: mediaTypeOCIManifest,
				Digest:    sha256Digest([]byte("attestation")),
				Platform:  &ocispec.Platform{OS: "unknown", Architecture: "unknown"},
			},
			{
				MediaType: mediaTypeOCIManifest,
				Digest:    sha256Digest([]byte("other-arch")),
				Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: otherArch},
			},
			{
				MediaType: mediaTypeOCIManifest,
				Digest:    archManifestDigest,
				Size:      &archSize,
				Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
			},
		},
	}
	indexBytes, err := json.Marshal(index)
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/sysext/manifests/v1":
			w.Header().Set("Content-Type", mediaTypeOCIIndex)
			_, _ = w.Write(indexBytes)
		case "/v2/org/sysext/manifests/" + archManifestDigest:
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(archManifest)
		case "/v2/org/sysext/blobs/" + blobDigest:
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	u, err := url.Parse(fmt.Sprintf("oci://%s/org/sysext:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	got, err := f.FetchToBuffer(*u, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)
}

func TestFetchFromOCI_ImageIndexNoMatchingPlatform(t *testing.T) {
	index := ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeDockerManifestList,
		Manifests: []ociDescriptor{
			{
				MediaType: mediaTypeDockerManifest,
				Digest:    sha256Digest([]byte("windows")),
				Platform:  &ocispec.Platform{OS: "windows", Architecture: "amd64"},
			},
		},
	}
	indexBytes, err := json.Marshal(index)
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", mediaTypeDockerManifestList)
		_, _ = w.Write(indexBytes)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	u, err := url.Parse(fmt.Sprintf("oci://%s/org/app:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	_, err = f.FetchToBuffer(*u, FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.ErrorIs(t, err, ErrFailed)
	assert.Contains(t, err.Error(), "no manifest matching platform")
}

func TestFetchFromOCI_BearerAuthAndCDNRedirect(t *testing.T) {
	payload := []byte("authenticated oci payload")
	blobDigest := sha256Digest(payload)
	manifestBytes := makeSingleLayerManifest(t, mediaTypeDockerManifest, payload, blobDigest)

	const expectedToken = "anon-bearer-token-123"
	var tokenRequests atomic.Int32

	// Separate TLS server acting as an external CDN/S3 blob host that rejects
	// requests carrying an Authorization header (mimicking presigned URLs).
	cdnSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer cdnSrv.Close()

	var regSrv *httptest.Server
	regSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenRequests.Add(1)
			assert.Equal(t, "identity", r.Header.Get("Accept-Encoding"))
			assert.Equal(t, "registry.test", r.URL.Query().Get("service"))
			assert.Equal(t, "repository:org/app:pull", r.URL.Query().Get("scope"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"` + expectedToken + `"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+expectedToken {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registry.test",scope="repository:org/app:pull"`, regSrv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/org/app/manifests/v1":
			w.Header().Set("Content-Type", mediaTypeDockerManifest)
			_, _ = w.Write(manifestBytes)
		case "/v2/org/app/blobs/" + blobDigest:
			http.Redirect(w, r, cdnSrv.URL+"/blob-data", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer regSrv.Close()

	host := strings.TrimPrefix(regSrv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, regSrv, cdnSrv)

	u, err := url.Parse(fmt.Sprintf("oci://%s/org/app:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	got, err := f.FetchToBuffer(*u, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)
	// Token should have been fetched once and reused for the blob request.
	assert.Equal(t, int32(1), tokenRequests.Load())
}

func TestFetchFromOCI_RejectsHTTPBearerRealmForHTTPSRegistry(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Www-Authenticate", `Bearer realm="http://evil.example.com/token",service="reg"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	u, err := url.Parse(fmt.Sprintf("oci://%s/org/app:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	_, err = f.FetchToBuffer(*u, FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "uses http")
}

func TestFetchFromOCI_InsecureHTTPRegistry(t *testing.T) {
	payload := []byte("dev registry artifact")
	blobDigest := sha512Digest(payload)
	manifestBytes := makeSingleLayerManifest(t, mediaTypeOCIManifest, payload, blobDigest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/dev/artifact/manifests/latest":
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestBytes)
		case "/v2/dev/artifact/blobs/" + blobDigest:
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	u, err := url.Parse(fmt.Sprintf("oci://%s/dev/artifact", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	l := log.New(false)
	f := &Fetcher{Logger: &l}
	timeout := 1
	if !assert.NoError(t, f.UpdateHttpTimeoutsAndCAs(types.Timeouts{HTTPTotal: &timeout}, nil, types.Proxy{})) {
		t.FailNow()
	}

	// Default (HTTPS) against plaintext HTTP server should fail.
	_, err = f.FetchToBuffer(*u, FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}

	// Enable insecure HTTP for this registry host (with uppercase to verify case-insensitivity).
	insecure := true
	f.UpdateOCIConfig(types.Oci{
		Registries: []types.OciRegistry{
			{Host: strings.ToUpper(host), Insecure: &insecure},
		},
	})
	timeout = 5
	if !assert.NoError(t, f.UpdateHttpTimeoutsAndCAs(types.Timeouts{HTTPTotal: &timeout}, nil, types.Proxy{})) {
		t.FailNow()
	}

	got, err := f.FetchToBuffer(*u, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)
}

func TestFetchFromOCI_GzipAndVerification(t *testing.T) {
	plain := []byte("hello compressed oci world\n")
	compressed := gzipBytes(t, plain)
	blobDigest := sha256Digest(compressed)
	manifestBytes := makeSingleLayerManifest(t, mediaTypeOCIManifest, compressed, blobDigest)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/gz/manifests/v1":
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestBytes)
		case "/v2/org/gz/blobs/" + blobDigest:
			_, _ = w.Write(compressed)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)
	u, err := url.Parse(fmt.Sprintf("oci://%s/org/gz:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	plainSum := sha512.Sum512(plain)
	got, err := f.FetchToBuffer(*u, FetchOptions{
		Compression: "gzip",
		Hash:        sha512.New(),
		ExpectedSum: plainSum[:],
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, plain, got)
}

func TestFetchFromOCI_ErrorsAndRetries(t *testing.T) {
	t.Run("manifest digest mismatch", func(t *testing.T) {
		payload := []byte("data")
		manifestBytes := makeSingleLayerManifest(t, mediaTypeOCIManifest, payload, sha256Digest(payload))
		wrongDigest := sha256Digest([]byte("different"))

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestBytes)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/app@%s", host, wrongDigest))
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		_, err = f.FetchToBuffer(*u, FetchOptions{})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.ErrorIs(t, err, ErrFailed)
		assert.Contains(t, err.Error(), "digest mismatch")
	})

	t.Run("blob digest mismatch with gzip", func(t *testing.T) {
		plain := []byte("hello")
		compressed := gzipBytes(t, plain)
		// Append a harmless trailing byte after gzip trailer so gzip finishes
		// without noticing, verifying that OCI digest check still catches tampering.
		tampered := append(append([]byte{}, compressed...), 0x00)
		expectedDigest := sha256Digest(compressed)
		size := int64(len(tampered))
		m := ociManifestOrIndex{
			SchemaVersion: 2,
			MediaType:     mediaTypeOCIManifest,
			Layers: []ociDescriptor{
				{MediaType: "application/gzip", Digest: expectedDigest, Size: &size},
			},
		}
		manifestBytes, err := json.Marshal(m)
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/org/app/manifests/v1":
				w.Header().Set("Content-Type", mediaTypeOCIManifest)
				_, _ = w.Write(manifestBytes)
			case "/v2/org/app/blobs/" + expectedDigest:
				_, _ = w.Write(tampered)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/app:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		_, err = f.FetchToBuffer(*u, FetchOptions{Compression: "gzip"})
		var hashErr util.ErrHashMismatch
		assert.ErrorAs(t, err, &hashErr)
	})

	t.Run("multi-layer manifest rejected", func(t *testing.T) {
		m := ociManifestOrIndex{
			SchemaVersion: 2,
			MediaType:     mediaTypeOCIManifest,
			Layers: []ociDescriptor{
				{MediaType: "application/octet-stream", Digest: sha256Digest([]byte("a"))},
				{MediaType: "application/octet-stream", Digest: sha256Digest([]byte("b"))},
			},
		}
		manifestBytes, err := json.Marshal(m)
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestBytes)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/app:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		_, err = f.FetchToBuffer(*u, FetchOptions{})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "add a title, mediaType, digest, or index selector")
	})

	t.Run("zero-layer manifest rejected", func(t *testing.T) {
		m := ociManifestOrIndex{
			SchemaVersion: 2,
			MediaType:     mediaTypeOCIManifest,
		}
		manifestBytes, err := json.Marshal(m)
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestBytes)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/app:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		_, err = f.FetchToBuffer(*u, FetchOptions{})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "contains no layers")
	})

	t.Run("404 returns ErrNotFound", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/missing:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		_, err = f.FetchToBuffer(*u, FetchOptions{})
		assert.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("5xx retries and succeeds", func(t *testing.T) {
		payload := []byte("after retry")
		blobDigest := sha256Digest(payload)
		manifestBytes := makeSingleLayerManifest(t, mediaTypeOCIManifest, payload, blobDigest)
		var attempts atomic.Int32

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/org/retry/manifests/v1" {
				if attempts.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", mediaTypeOCIManifest)
				_, _ = w.Write(manifestBytes)
				return
			}
			if r.URL.Path == "/v2/org/retry/blobs/"+blobDigest {
				_, _ = w.Write(payload)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/retry:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		got, err := f.FetchToBuffer(*u, FetchOptions{})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, payload, got)
		assert.Equal(t, int32(2), attempts.Load())
	})

	t.Run("offline mode returns ErrNeedNet", func(t *testing.T) {
		l := log.New(false)
		f := &Fetcher{Logger: &l, Offline: true}
		u, err := url.Parse("oci://ghcr.io/org/config:v1")
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		_, err = f.FetchToBuffer(*u, FetchOptions{})
		assert.ErrorIs(t, err, ErrNeedNet)
	})
}

func TestParseOCIURL_DirectValidation(t *testing.T) {
	invalidURLs := []string{
		"oci://ghcr.io/org/../secret:v1",
		"oci://ghcr.io/../../etc/passwd",
		"oci://ghcr.io/Org/Config:v1",
		"oci://ghcr.io/org/config:.badtag",
		"oci://ghcr.io:/org/config:v1",
		"oci://user:pass@ghcr.io/org/config:v1",
		"oci://ghcr.io/org/config:v1#frag",
		"oci:///org/config:v1",
		"oci://ghcr.io/",
	}

	for _, raw := range invalidURLs {
		t.Run(raw, func(t *testing.T) {
			u, err := url.Parse(raw)
			if !assert.NoError(t, err) {
				t.FailNow()
			}
			_, err = parseOCIURL(*u)
			assert.ErrorIs(t, err, errors.ErrInvalidOCIReference)
		})
	}

	invalidSelectors := []string{
		"oci://ghcr.io/org/config:v1?foo=bar",
		"oci://ghcr.io/org/config:v1?title=",
		"oci://ghcr.io/org/config:v1?title=a&index=1",
		"oci://ghcr.io/org/config:v1?title=a&title=b",
		"oci://ghcr.io/org/config:v1?index=-1",
		"oci://ghcr.io/org/config:v1?digest=sha256:short",
	}
	for _, raw := range invalidSelectors {
		t.Run(raw, func(t *testing.T) {
			u, err := url.Parse(raw)
			if !assert.NoError(t, err) {
				t.FailNow()
			}
			_, err = parseOCIURL(*u)
			assert.ErrorIs(t, err, errors.ErrInvalidOCILayerSelector)
		})
	}
}

func TestOCIRedirectPolicy(t *testing.T) {
	mkReq := func(raw string, withAuth bool) *http.Request {
		r, err := http.NewRequest(http.MethodGet, raw, nil)
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		if withAuth {
			r.Header.Set("Authorization", "Bearer secret")
			r.Header.Set("Cookie", "sid=1")
		}
		return r
	}

	t.Run("rejects https to http downgrade when secure", func(t *testing.T) {
		policy := ociRedirectPolicy(false)
		orig := mkReq("https://registry.example.com/v2/org/app/blobs/sha256:abc", true)
		next := mkReq("http://cdn.example.com/blob", true)
		err := policy(next, []*http.Request{orig})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "refusing insecure redirect")
	})

	t.Run("strips auth on multi-hop A -> B -> A redirect", func(t *testing.T) {
		policy := ociRedirectPolicy(false)
		hop0 := mkReq("https://registry.example.com/v2/org/app/blobs/sha256:abc", true)
		hop1 := mkReq("https://cdn.example.com/bounce", false)
		hop2 := mkReq("https://registry.example.com/final", true)
		err := policy(hop2, []*http.Request{hop0, hop1})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Empty(t, hop2.Header.Get("Authorization"))
		assert.Empty(t, hop2.Header.Get("Cookie"))
	})

	t.Run("preserves auth on same-origin https redirect", func(t *testing.T) {
		policy := ociRedirectPolicy(false)
		hop0 := mkReq("https://registry.example.com/v2/a", true)
		hop1 := mkReq("https://registry.example.com/v2/b", true)
		err := policy(hop1, []*http.Request{hop0})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, "Bearer secret", hop1.Header.Get("Authorization"))
	})
}

func TestFetchFromOCI_BlobSizeMismatchAndIndexDepthLimit(t *testing.T) {
	t.Run("blob size mismatch rejected", func(t *testing.T) {
		payload := []byte("short")
		blobDigest := sha256Digest(payload)
		wrongSize := int64(len(payload) + 10)
		m := ociManifestOrIndex{
			SchemaVersion: 2,
			MediaType:     mediaTypeOCIManifest,
			Layers: []ociDescriptor{
				{MediaType: "application/octet-stream", Digest: blobDigest, Size: &wrongSize},
			},
		}
		manifestBytes, err := json.Marshal(m)
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/org/app/manifests/v1":
				w.Header().Set("Content-Type", mediaTypeOCIManifest)
				_, _ = w.Write(manifestBytes)
			case "/v2/org/app/blobs/" + blobDigest:
				_, _ = w.Write(payload)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/app:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		_, err = f.FetchToBuffer(*u, FetchOptions{})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "mismatch Content-Length")
	})

	t.Run("nested index exceeding max depth rejected", func(t *testing.T) {
		// Build a 3-deep index chain (exceeds maxOCIIndexDepth = 2).
		leaf := ociManifestOrIndex{
			SchemaVersion: 2,
			MediaType:     mediaTypeOCIIndex,
			Manifests: []ociDescriptor{
				{
					MediaType: mediaTypeOCIManifest,
					Digest:    sha256Digest([]byte("leaf")),
					Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
				},
			},
		}
		leafBytes, err := json.Marshal(leaf)
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		leafDigest := sha256Digest(leafBytes)

		mid := ociManifestOrIndex{
			SchemaVersion: 2,
			MediaType:     mediaTypeOCIIndex,
			Manifests: []ociDescriptor{
				{
					MediaType: mediaTypeOCIIndex,
					Digest:    leafDigest,
					Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
				},
			},
		}
		midBytes, err := json.Marshal(mid)
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		midDigest := sha256Digest(midBytes)

		root := ociManifestOrIndex{
			SchemaVersion: 2,
			MediaType:     mediaTypeOCIIndex,
			Manifests: []ociDescriptor{
				{
					MediaType: mediaTypeOCIIndex,
					Digest:    midDigest,
					Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
				},
			},
		}
		rootBytes, err := json.Marshal(root)
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", mediaTypeOCIIndex)
			switch r.URL.Path {
			case "/v2/org/deep/manifests/v1":
				_, _ = w.Write(rootBytes)
			case "/v2/org/deep/manifests/" + midDigest:
				_, _ = w.Write(midBytes)
			case "/v2/org/deep/manifests/" + leafDigest:
				_, _ = w.Write(leafBytes)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		host := strings.TrimPrefix(srv.URL, "https://")
		f := newTestFetcherWithTLSServer(t, srv)
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/deep:v1", host))
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		_, err = f.FetchToBuffer(*u, FetchOptions{})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "nesting exceeds maximum depth")
	})
}

func TestFetchFromOCI_PlatformlessNestedIndex(t *testing.T) {
	payload := []byte("sysext raw image payload")
	blobDigest := sha256Digest(payload)
	archManifest := makeSingleLayerManifest(t, mediaTypeOCIManifest, payload, blobDigest)
	archDigest := sha256Digest(archManifest)

	child := ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIIndex,
		Manifests: []ociDescriptor{
			{
				MediaType: mediaTypeOCIManifest,
				Digest:    archDigest,
				Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
			},
		},
	}
	childBytes, err := json.Marshal(child)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	childDigest := sha256Digest(childBytes)

	root := ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIIndex,
		Manifests: []ociDescriptor{
			{
				// A nested index without platform metadata: the platform
				// decision is made in the child.
				MediaType: mediaTypeOCIIndex,
				Digest:    childDigest,
			},
		},
	}
	rootBytes, err := json.Marshal(root)
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/nested/manifests/v1":
			w.Header().Set("Content-Type", mediaTypeOCIIndex)
			_, _ = w.Write(rootBytes)
		case "/v2/org/nested/manifests/" + childDigest:
			w.Header().Set("Content-Type", mediaTypeOCIIndex)
			_, _ = w.Write(childBytes)
		case "/v2/org/nested/manifests/" + archDigest:
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(archManifest)
		case "/v2/org/nested/blobs/" + blobDigest:
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	u, err := url.Parse(fmt.Sprintf("oci://%s/org/nested:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	got, err := f.FetchToBuffer(*u, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)
}

func TestFetchFromOCI_RedirectDowngradeIsNotRetried(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Location", "http://127.0.0.1:1/insecure")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	u, err := url.Parse(fmt.Sprintf("oci://%s/org/app:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	_, err = f.FetchToBuffer(*u, FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "refusing insecure redirect")
	// The rejection is terminal: it must not surface as a timeout after
	// retrying a request that can never succeed.
	assert.NotContains(t, err.Error(), ErrTimeout.Error())
	assert.Equal(t, int32(1), attempts.Load(), "a policy rejection must not be retried")
}

func TestFetchFromOCI_ReusesTokenAcrossReferences(t *testing.T) {
	first := []byte("first payload")
	second := []byte("second payload")
	firstDigest := sha256Digest(first)
	secondDigest := sha256Digest(second)
	manifestV1 := makeSingleLayerManifest(t, mediaTypeOCIManifest, first, firstDigest)
	manifestV2 := makeSingleLayerManifest(t, mediaTypeOCIManifest, second, secondDigest)

	var (
		mu       sync.Mutex
		issued   []string
		tokenGet atomic.Int32
	)
	issue := func() string {
		mu.Lock()
		defer mu.Unlock()
		token := fmt.Sprintf("tok%d", len(issued))
		issued = append(issued, token)
		return token
	}
	valid := func(candidate string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, tok := range issued {
			if tok == candidate {
				return true
			}
		}
		return false
	}

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tokenGet.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"` + issue() + `"}`))
			return
		}
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !valid(bearer) {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/org/two/manifests/v1":
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestV1)
		case "/v2/org/two/manifests/v2":
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestV2)
		case "/v2/org/two/blobs/" + firstDigest:
			_, _ = w.Write(first)
		case "/v2/org/two/blobs/" + secondDigest:
			_, _ = w.Write(second)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)

	for _, tc := range []struct {
		ref     string
		payload []byte
	}{
		{"v1", first},
		{"v2", second},
	} {
		u, err := url.Parse(fmt.Sprintf("oci://%s/org/two:%s", host, tc.ref))
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		got, err := f.FetchToBuffer(*u, FetchOptions{})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, tc.payload, got)
	}
	assert.Equal(t, int32(1), tokenGet.Load(), "the repository-scoped token should be reused across references")
}

func TestSelectOCILayerDescriptorValidation(t *testing.T) {
	digest := sha256Digest([]byte("payload"))
	size := int64(1)
	zero := int64(0)
	negative := int64(-1)

	tests := []struct {
		name    string
		layer   ociDescriptor
		wantErr string
	}{
		{"valid", ociDescriptor{MediaType: "application/octet-stream", Digest: digest, Size: &size}, ""},
		{"missing size", ociDescriptor{MediaType: "application/octet-stream", Digest: digest}, "missing size"},
		{"negative size", ociDescriptor{MediaType: "application/octet-stream", Digest: digest, Size: &negative}, "negative size"},
		{"zero size allowed", ociDescriptor{MediaType: "application/octet-stream", Digest: digest, Size: &zero}, ""},
		{"invalid digest", ociDescriptor{MediaType: "application/octet-stream", Digest: "nope", Size: &size}, "invalid layer descriptor"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manifest := ociManifestOrIndex{
				SchemaVersion: 2,
				MediaType:     mediaTypeOCIManifest,
				Layers:        []ociDescriptor{tc.layer},
			}
			_, _, err := selectOCILayer(manifest, nil)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			if !assert.Error(t, err) {
				t.FailNow()
			}
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestFetchFromOCI_ChunkedOversizedBlobRejectedWithoutForwardingExtraBytes(t *testing.T) {
	payload := []byte("0123456789")
	declared := int64(4)
	blobDigest := sha256Digest(payload[:int(declared)])
	m := ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: &declared},
		},
	}
	manifestBytes, err := json.Marshal(m)
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/oversize/manifests/v1":
			w.Header().Set("Content-Type", mediaTypeOCIManifest)
			_, _ = w.Write(manifestBytes)
		case "/v2/org/oversize/blobs/" + blobDigest:
			// Flush after the first chunk so the response is chunked (no
			// Content-Length) and VerifyReader enforces the size cap.
			_, _ = w.Write(payload[:4])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			_, _ = w.Write(payload[4:])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)
	u, err := url.Parse(fmt.Sprintf("oci://%s/org/oversize:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	var dst bytes.Buffer
	err = f.fetchFromOCI(*u, &dst, FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "OCI blob size mismatch")
	assert.Equal(t, int(declared), dst.Len(), "excess bytes must not be forwarded to the destination")
}

func TestFetchFromOCI_RejectsBearerRealmWithUserinfoWithoutEchoingPassword(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="https://user:supersecret@%s/token",service="reg"`, strings.TrimPrefix(srv.URL, "https://")))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "https://")
	f := newTestFetcherWithTLSServer(t, srv)
	u, err := url.Parse(fmt.Sprintf("oci://%s/org/userinfo:v1", host))
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	_, err = f.FetchToBuffer(*u, FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "must not contain userinfo")
	assert.NotContains(t, err.Error(), "supersecret", "realm credentials must not be echoed in errors")
}
