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
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/vincent-petithory/dataurl"
	"oras.land/oras-go/v2/registry"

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

func newTestFetcherWithPEM(t *testing.T, pems ...[]byte) *Fetcher {
	t.Helper()
	l := log.New(false)
	f := &Fetcher{Logger: &l}
	var cas []types.Resource
	for _, pemBytes := range pems {
		src := dataurl.EncodeBytes(pemBytes)
		cas = append(cas, types.Resource{Source: &src})
	}
	timeout := 5
	if !assert.NoError(t, f.UpdateHttpTimeoutsAndCAs(types.Timeouts{HTTPTotal: &timeout}, cas, types.Proxy{})) {
		t.FailNow()
	}
	return f
}

func newTestFetcherWithTLSServer(t *testing.T, servers ...*httptest.Server) *Fetcher {
	t.Helper()
	var pems [][]byte
	for _, srv := range servers {
		if srv.TLS == nil || len(srv.TLS.Certificates) == 0 {
			continue
		}
		pems = append(pems, pem.EncodeToMemory(&pem.Block{
			Type:  "CERTIFICATE",
			Bytes: srv.TLS.Certificates[0].Certificate[0],
		}))
	}
	return newTestFetcherWithPEM(t, pems...)
}

// dualProtocolListener lets one host:port serve both TLS and plaintext HTTP
// connections, choosing based on the first byte of each connection. Tests use
// it to verify that switching a registry between HTTPS and HTTP does not
// reuse state across schemes.
type dualProtocolListener struct {
	net.Listener
	tlsConfig *tls.Config
}

func (l *dualProtocolListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		pc := &peekConn{Conn: conn, r: bufio.NewReader(conn)}
		first, err := pc.r.Peek(1)
		if err != nil {
			_ = conn.Close()
			continue
		}
		if first[0] == 0x16 { // TLS handshake record
			return tls.Server(pc, l.tlsConfig), nil
		}
		return pc, nil
	}
}

type peekConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *peekConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func newDualProtocolServer(t *testing.T, handler http.Handler) (string, []byte) {
	t.Helper()
	certSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	cert := certSrv.TLS.Certificates[0]
	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Certificate[0],
	})
	certSrv.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	srv := &http.Server{Handler: handler}
	listener := &dualProtocolListener{
		Listener:  ln,
		tlsConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
	}
	go func() {
		_ = srv.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return ln.Addr().String(), certPEM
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
	reg := newFakeRegistry(t, "org/config")
	blobDigest := reg.addBlob(payload)
	raw := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)
	manifestDigest := sha256Digest(raw)
	for _, ref := range []string{"latest", "v1", "v1.2.3", manifestDigest} {
		reg.addRawManifest(ref, raw, ocispec.MediaTypeImageManifest)
	}

	tests := []struct {
		name        string
		ociURL      string
		expectedRef string
	}{
		{"default latest tag", fmt.Sprintf("oci://%s/org/config", reg.host()), "latest"},
		{"explicit tag", fmt.Sprintf("oci://%s/org/config:v1.2.3", reg.host()), "v1.2.3"},
		{"explicit digest", fmt.Sprintf("oci://%s/org/config@%s", reg.host(), manifestDigest), manifestDigest},
		{"tag and digest prefers digest", fmt.Sprintf("oci://%s/org/config:v1.2.3@%s", reg.host(), manifestDigest), manifestDigest},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manifestPath := "/v2/org/config/manifests/" + tc.expectedRef
			before := reg.requestCount(manifestPath)
			// A fresh Fetcher per case: manifests are cached per process.
			got, err := reg.fetcher().FetchToBuffer(mustURL(t, tc.ociURL), FetchOptions{})
			if !assert.NoError(t, err) {
				t.FailNow()
			}
			assert.Equal(t, payload, got)
			assert.Equal(t, before+1, reg.requestCount(manifestPath), "the manifest should be requested by %s", tc.expectedRef)
			assert.Contains(t, strings.Join(reg.headerValues(manifestPath, "Accept"), ","), ocispec.MediaTypeImageManifest)
		})
	}

	// Also verify Fetch() writing directly to an *os.File.
	t.Run("Fetch to file", func(t *testing.T) {
		tmp, err := os.CreateTemp(t.TempDir(), "oci-*")
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		defer func() { _ = tmp.Close() }()

		if !assert.NoError(t, reg.fetcher().Fetch(mustURL(t, fmt.Sprintf("oci://%s/org/config:v1", reg.host())), tmp, FetchOptions{})) {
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
	reg := newFakeRegistry(t, "org/enc")
	blobDigest := reg.addBlob(payload)
	reg.addRawManifest("v1", makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest), ocispec.MediaTypeImageManifest)

	if _, err := reg.fetcher().FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/enc:v1", reg.host())), FetchOptions{}); !assert.NoError(t, err) {
		t.FailNow()
	}

	// Go's transport transparently decompresses when the caller does not pin
	// Accept-Encoding, which would make the OCI digest of a content-addressed
	// blob unverifiable. Both requests must ask for the bytes as stored.
	assert.Equal(t, []string{"identity"}, reg.headerValues("/v2/org/enc/manifests/v1", "Accept-Encoding"))
	assert.Equal(t, []string{"identity"}, reg.headerValues("/v2/org/enc/blobs/"+blobDigest, "Accept-Encoding"))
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

	reg := newFakeRegistry(t, "org/multi")
	layers := make([]ociDescriptor, 0, len(artifacts))
	for _, a := range artifacts {
		layers = append(layers, ociDescriptor{
			MediaType:   a.mediaType,
			Digest:      reg.addBlob(a.payload),
			Size:        int64Ptr(int64(len(a.payload))),
			Annotations: map[string]string{ocispec.AnnotationTitle: a.title},
		})
	}
	raw := reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers:        layers,
	})
	manifestDigest := sha256Digest(raw)
	reg.addRawManifest(manifestDigest, raw, ocispec.MediaTypeImageManifest)

	// A second artifact whose layers share a title, to exercise ambiguity.
	dupA, dupB := []byte("dup-a"), []byte("dup-b")
	reg.addManifest("dup", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: reg.addBlob(dupA),
				Size: int64Ptr(int64(len(dupA))), Annotations: map[string]string{ocispec.AnnotationTitle: "same.raw"}},
			{MediaType: "application/octet-stream", Digest: reg.addBlob(dupB),
				Size: int64Ptr(int64(len(dupB))), Annotations: map[string]string{ocispec.AnnotationTitle: "same.raw"}},
		},
	})

	f := reg.fetcher()
	host := reg.host()

	tests := []struct {
		name    string
		url     string
		payload []byte
		errMsg  string
	}{
		{"select by title", fmt.Sprintf("oci://%s/org/multi:v1?title=htop.raw", host), artifacts[1].payload, ""},
		{"select by mediaType", fmt.Sprintf("oci://%s/org/multi:v1?mediaType=application/vnd.fedora.sysext", host), artifacts[2].payload, ""},
		{"select by digest", fmt.Sprintf("oci://%s/org/multi:v1?digest=%s", host, sha256Digest(artifacts[0].payload)), artifacts[0].payload, ""},
		{"select by index", fmt.Sprintf("oci://%s/org/multi:v1?index=1", host), artifacts[1].payload, ""},
		{"select first layer by index", fmt.Sprintf("oci://%s/org/multi:v1?index=0", host), artifacts[0].payload, ""},
		{"select by title with pinned manifest digest", fmt.Sprintf("oci://%s/org/multi@%s?title=btop.raw", host, manifestDigest), artifacts[2].payload, ""},
		{"index out of range", fmt.Sprintf("oci://%s/org/multi:v1?index=9", host), nil, "out of range for a manifest with 3 layers"},
		{"no layer matches", fmt.Sprintf("oci://%s/org/multi:v1?title=nope.raw", host), nil, `title "nope.raw" matches 0 layers; candidates: 0:zoxide.raw`},
		{"no mediaType matches", fmt.Sprintf("oci://%s/org/multi:v1?mediaType=application/nope", host), nil, `mediaType "application/nope" matches 0 layers`},
		{"no digest matches", fmt.Sprintf("oci://%s/org/multi:v1?digest=%s", host, sha256Digest([]byte("absent"))), nil, "matches 0 layers"},
		{"digest selector with pinned manifest digest", fmt.Sprintf("oci://%s/org/multi@%s?digest=%s", host, manifestDigest, sha256Digest(artifacts[1].payload)), artifacts[1].payload, ""},
		{"ambiguous title", fmt.Sprintf("oci://%s/org/multi:dup?title=same.raw", host), nil, `title "same.raw" matches 2 layers`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := f.FetchToBuffer(mustURL(t, tc.url), FetchOptions{})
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

	reg := newFakeRegistry(t, "org/idx")
	firstDigest, secondDigest := reg.addBlob(first), reg.addBlob(second)
	childRaw := reg.addManifest("child", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: firstDigest, Size: int64Ptr(int64(len(first))),
				Annotations: map[string]string{ocispec.AnnotationTitle: "first.raw"}},
			{MediaType: "application/octet-stream", Digest: secondDigest, Size: int64Ptr(int64(len(second))),
				Annotations: map[string]string{ocispec.AnnotationTitle: "second.raw"}},
		},
	})
	childDigest := sha256Digest(childRaw)
	reg.addRawManifest(childDigest, childRaw, ocispec.MediaTypeImageManifest)
	reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageIndex,
		Manifests: []ociDescriptor{
			{
				MediaType: ocispec.MediaTypeImageManifest,
				Digest:    childDigest,
				Size:      int64Ptr(int64(len(childRaw))),
				Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
			},
		},
	})

	// The selector must apply to the layers of the resolved child manifest,
	// not to the index entries.
	got, err := reg.fetcher().FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/idx:v1?title=second.raw", reg.host())), FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, second, got)
}

// Fetching several files from one artifact re-reads the manifest for each of
// them but exchanges the bearer token only once.
func TestFetchFromOCI_CachesToken(t *testing.T) {
	first, second := []byte("cached-first"), []byte("cached-second")
	firstDigest, secondDigest := sha256Digest(first), sha256Digest(second)
	firstSize, secondSize := int64(len(first)), int64(len(second))

	manifest, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: firstDigest, Size: &firstSize,
				Annotations: map[string]string{ocispec.AnnotationTitle: "first.raw"}},
			{MediaType: "application/octet-stream", Digest: secondDigest, Size: &secondSize,
				Annotations: map[string]string{ocispec.AnnotationTitle: "second.raw"}},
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
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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
	assert.Equal(t, int32(2), manifestGets.Load(), "manifests are not cached")
	assert.Equal(t, int32(1), tokenRequests.Load(), "token should be exchanged once")
	assert.Equal(t, int32(2), blobGets.Load(), "each layer should be fetched once")
}

// A token acquired for one file is reused by the next file, including when the
// fetch happens on a copy of the Fetcher the way a stage receives it.
func TestFetchFromOCI_SharedTokenCacheAcrossFetcherCopies(t *testing.T) {
	payload := []byte("copy-shared")
	reg := newFakeRegistry(t, "org/copied")
	reg.requireToken = true
	reg.token = "copy-token"
	blobDigest := reg.addBlob(payload)
	reg.addRawManifest("v1", makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest), ocispec.MediaTypeImageManifest)

	f := reg.fetcher()
	f.UpdateOCIConfig(types.Oci{})

	// Model the stage: every fetch happens on a fresh copy of the Fetcher.
	fetch := func() {
		stageFetcher := *f
		got, err := stageFetcher.FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/copied:v1", reg.host())), FetchOptions{})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, payload, got)
	}
	fetch()
	fetch()

	// Manifests are not cached: the first fetch sends an unauthenticated
	// attempt, gets a challenge, and retries with the token; the second copy
	// fetches the manifest with the shared cached token.
	assert.Equal(t, 3, reg.requestCount("/v2/org/copied/manifests/v1"))
	assert.Equal(t, 1, reg.requestCount("/token"), "the token should be exchanged once across fetcher copies")
}

// One Fetcher must fetch from two registries without confusing them.
func TestFetchFromOCI_TwoArtifactsOneFetcher(t *testing.T) {
	first, second := []byte("repo-one"), []byte("repo-two")

	one := newFakeRegistry(t, "org/one")
	one.addBlob(first)
	one.addRawManifest("v1", makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, first, sha256Digest(first)), ocispec.MediaTypeImageManifest)

	two := newFakeRegistry(t, "org/two")
	two.addBlob(second)
	two.addRawManifest("v1", makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, second, sha256Digest(second)), ocispec.MediaTypeImageManifest)

	f := newTestFetcherWithTLSServer(t, one.server, two.server)
	for _, tc := range []struct {
		reg     *fakeRegistry
		payload []byte
	}{{one, first}, {two, second}} {
		got, err := f.FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/%s:v1", tc.reg.host(), tc.reg.repository)), FetchOptions{})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, tc.payload, got)
	}
	assert.Equal(t, 1, one.requestCount("/v2/org/one/manifests/v1"))
	assert.Equal(t, 1, two.requestCount("/v2/org/two/manifests/v1"))
}
func TestFetchFromOCI_RefreshesCachedToken(t *testing.T) {
	first, second := []byte("stale-first"), []byte("stale-second")
	firstDigest, secondDigest := sha256Digest(first), sha256Digest(second)
	firstSize, secondSize := int64(len(first)), int64(len(second))

	manifest, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: firstDigest, Size: &firstSize,
				Annotations: map[string]string{ocispec.AnnotationTitle: "first.raw"}},
			{MediaType: "application/octet-stream", Digest: secondDigest, Size: &secondSize,
				Annotations: map[string]string{ocispec.AnnotationTitle: "second.raw"}},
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
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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
		{"body wins over header", ocispec.MediaTypeImageManifest, ocispec.MediaTypeImageIndex, ocispec.MediaTypeImageIndex},
		{"content-type with params", ocispec.MediaTypeImageManifest + "; charset=utf-8", "", ocispec.MediaTypeImageManifest},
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
			MediaType: ocispec.MediaTypeImageManifest,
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

func TestFetchFromOCI_MediaTypeFromContentType(t *testing.T) {
	payload := []byte("no-body-media-type")
	reg := newFakeRegistry(t, "org/notype")
	blobDigest := reg.addBlob(payload)

	// Marshal without the top-level MediaType field; the Content-Type header
	// is the only thing classifying the document.
	raw, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 2,
		Layers:        []ociDescriptor{{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))}},
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	reg.addRawManifest("v1", raw, ocispec.MediaTypeImageManifest)

	got, err := reg.fetcher().FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/notype:v1", reg.host())), FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)
}
func TestFetchFromOCI_SizeLimits(t *testing.T) {
	t.Run("manifest too large", func(t *testing.T) {
		big := bytes.Repeat([]byte("a"), maxOCIManifestSize+1)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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

	t.Run("token response is bounded", func(t *testing.T) {
		payload := []byte("token-bounded payload")
		blobDigest := sha256Digest(payload)
		manifest := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)

		for _, tc := range []struct {
			name    string
			token   string
			wantErr string
		}{
			{"oversized token rejected", strings.Repeat("a", 256*1024), "failed to decode response"},
			{"short token accepted", "short", ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var srv *httptest.Server
				srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/token" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"token":"` + tc.token + `"}`))
						return
					}
					if r.Header.Get("Authorization") != "Bearer "+tc.token {
						w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg"`, srv.URL))
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					switch r.URL.Path {
					case "/v2/org/tok/manifests/v1":
						w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
						_, _ = w.Write(manifest)
					case "/v2/org/tok/blobs/" + blobDigest:
						_, _ = w.Write(payload)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer srv.Close()

				f := newTestFetcherWithTLSServer(t, srv)
				u := mustURL(t, fmt.Sprintf("oci://%s/org/tok:v1", strings.TrimPrefix(srv.URL, "https://")))
				got, err := f.FetchToBuffer(u, FetchOptions{})
				if tc.wantErr == "" {
					if !assert.NoError(t, err) {
						t.FailNow()
					}
					assert.Equal(t, payload, got)
					return
				}
				if !assert.Error(t, err) {
					t.FailNow()
				}
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.ErrorIs(t, err, ErrFailed)
			})
		}
	})
}

func TestFetchFromOCI_ImageIndexResolution(t *testing.T) {
	payload := []byte("sysext raw image payload")
	reg := newFakeRegistry(t, "org/sysext")
	blobDigest := reg.addBlob(payload)
	archManifest := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)
	archManifestDigest := sha256Digest(archManifest)
	reg.addRawManifest(archManifestDigest, archManifest, ocispec.MediaTypeImageManifest)

	otherArch := "s390x"
	if runtime.GOARCH == "s390x" {
		otherArch = "amd64"
	}
	otherDigest := sha256Digest([]byte("other-arch"))
	attestationDigest := sha256Digest([]byte("attestation"))

	reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageIndex,
		Manifests: []ociDescriptor{
			{MediaType: ocispec.MediaTypeImageManifest, Digest: attestationDigest, Size: int64Ptr(1),
				Platform: &ocispec.Platform{OS: "unknown", Architecture: "unknown"}},
			{MediaType: ocispec.MediaTypeImageManifest, Digest: otherDigest, Size: int64Ptr(1),
				Platform: &ocispec.Platform{OS: runtime.GOOS, Architecture: otherArch}},
			{MediaType: ocispec.MediaTypeImageManifest, Digest: archManifestDigest, Size: int64Ptr(int64(len(archManifest))),
				Platform: &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}},
		},
	})

	got, err := reg.fetcher().FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/sysext:v1", reg.host())), FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)
	// Only the entry for this platform may be dereferenced.
	assert.Equal(t, 0, reg.requestCount("/v2/org/sysext/manifests/"+otherDigest))
	assert.Equal(t, 0, reg.requestCount("/v2/org/sysext/manifests/"+attestationDigest))
}
func TestFetchFromOCI_ImageIndexNoMatchingPlatform(t *testing.T) {
	reg := newFakeRegistry(t, "org/app")
	reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     mediaTypeDockerManifestList,
		Manifests: []ociDescriptor{
			{
				MediaType: mediaTypeDockerManifest,
				Digest:    sha256Digest([]byte("windows")),
				Size:      int64Ptr(1),
				Platform:  &ocispec.Platform{OS: "windows", Architecture: "amd64"},
			},
		},
	})

	_, err := reg.fetcher().FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/app:v1", reg.host())), FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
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
	manifestBytes := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/dev/artifact/manifests/latest":
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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

	reg := newFakeRegistry(t, "org/gz")
	blobDigest := reg.addBlob(compressed)
	reg.addRawManifest("v1", makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, compressed, blobDigest), ocispec.MediaTypeImageManifest)

	plainSum := sha512.Sum512(plain)
	got, err := reg.fetcher().FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/gz:v1", reg.host())), FetchOptions{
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
		manifestBytes := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, sha256Digest(payload))
		wrongDigest := sha256Digest([]byte("different"))

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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
		var hashErr util.ErrHashMismatch
		assert.ErrorAs(t, err, &hashErr)
		assert.Contains(t, err.Error(), "hash verification failed")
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
			MediaType:     ocispec.MediaTypeImageManifest,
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
				w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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
		manifestBytes := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)
		var attempts atomic.Int32

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/org/retry/manifests/v1" {
				if attempts.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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
		policy := ociRedirectPolicy(nil)
		orig := mkReq("https://registry.example.com/v2/org/app/blobs/sha256:abc", true)
		next := mkReq("http://cdn.example.com/blob", true)
		err := policy(next, []*http.Request{orig})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "refusing insecure redirect")
	})

	t.Run("strips auth on multi-hop A -> B -> A redirect", func(t *testing.T) {
		policy := ociRedirectPolicy(nil)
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

	t.Run("rejects unsupported redirect schemes even when insecure", func(t *testing.T) {
		policy := ociRedirectPolicy(func(string) bool { return true })
		orig := mkReq("http://registry.example.com/v2/org/app/blobs/sha256:abc", true)
		next := mkReq("ftp://cdn.example.com/blob", true)
		err := policy(next, []*http.Request{orig})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "unsupported scheme")
	})

	t.Run("insecure registry may redirect within its own host", func(t *testing.T) {
		policy := ociRedirectPolicy(func(host string) bool { return host == "registry.example.com:5000" })
		orig := mkReq("http://registry.example.com:5000/v2/org/app/manifests/v1", true)
		next := mkReq("http://registry.example.com:5000/v2/org/app/blobs/sha256:abc", true)
		err := policy(next, []*http.Request{orig})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, "Bearer secret", next.Header.Get("Authorization"))
	})

	t.Run("insecure registry may not redirect to another plaintext host", func(t *testing.T) {
		policy := ociRedirectPolicy(func(host string) bool { return host == "registry.example.com:5000" })
		orig := mkReq("http://registry.example.com:5000/v2/org/app/manifests/v1", true)
		next := mkReq("http://cdn.example.com/blob", true)
		err := policy(next, []*http.Request{orig})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "refusing insecure redirect")
	})

	t.Run("drops Referer when a redirect leaves the origin", func(t *testing.T) {
		policy := ociRedirectPolicy(nil)
		hop0 := mkReq("https://registry.example.com/v2/org/app/blobs/sha256:abc?sig=secret", true)
		hop1 := mkReq("https://cdn.example.com/blob", false)
		hop1.Header.Set("Referer", hop0.URL.String())
		err := policy(hop1, []*http.Request{hop0})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Empty(t, hop1.Header.Get("Referer"))
	})

	t.Run("preserves auth on same-origin https redirect", func(t *testing.T) {
		policy := ociRedirectPolicy(nil)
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
			MediaType:     ocispec.MediaTypeImageManifest,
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
				w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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
			MediaType:     ocispec.MediaTypeImageIndex,
			Manifests: []ociDescriptor{
				{
					MediaType: ocispec.MediaTypeImageManifest,
					Digest:    sha256Digest([]byte("leaf")),
					Size:      int64Ptr(1),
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
			MediaType:     ocispec.MediaTypeImageIndex,
			Manifests: []ociDescriptor{
				{
					MediaType: ocispec.MediaTypeImageIndex,
					Digest:    leafDigest,
					Size:      int64Ptr(int64(len(leafBytes))),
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
			MediaType:     ocispec.MediaTypeImageIndex,
			Manifests: []ociDescriptor{
				{
					MediaType: ocispec.MediaTypeImageIndex,
					Digest:    midDigest,
					Size:      int64Ptr(int64(len(midBytes))),
					Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
				},
			},
		}
		rootBytes, err := json.Marshal(root)
		if !assert.NoError(t, err) {
			t.FailNow()
		}

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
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
	archManifest := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)
	archDigest := sha256Digest(archManifest)

	child := ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageIndex,
		Manifests: []ociDescriptor{
			{
				MediaType: ocispec.MediaTypeImageManifest,
				Digest:    archDigest,
				Size:      int64Ptr(int64(len(archManifest))),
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
		MediaType:     ocispec.MediaTypeImageIndex,
		Manifests: []ociDescriptor{
			{
				// A nested index without platform metadata: the platform
				// decision is made in the child.
				MediaType: ocispec.MediaTypeImageIndex,
				Digest:    childDigest,
				Size:      int64Ptr(int64(len(childBytes))),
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
			w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
			_, _ = w.Write(rootBytes)
		case "/v2/org/nested/manifests/" + childDigest:
			w.Header().Set("Content-Type", ocispec.MediaTypeImageIndex)
			_, _ = w.Write(childBytes)
		case "/v2/org/nested/manifests/" + archDigest:
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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
	manifestV1 := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, first, firstDigest)
	manifestV2 := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, second, secondDigest)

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
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			_, _ = w.Write(manifestV1)
		case "/v2/org/two/manifests/v2":
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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
				MediaType:     ocispec.MediaTypeImageManifest,
				Layers:        []ociDescriptor{tc.layer},
			}
			_, err := selectOCILayer(manifest, nil)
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
		MediaType:     ocispec.MediaTypeImageManifest,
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
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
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

type fakeManifest struct {
	raw           []byte
	mediaType     string
	contentDigest string // advertised Docker-Content-Digest; may be wrong
	chunked       bool
}

// fakeRegistry is a minimal TLS OCI registry for tests. Manifest and blob
// responses are registered by path, and requests are counted so tests can
// assert how many round trips a fetch made.
type fakeRegistry struct {
	t            *testing.T
	repository   string
	requireToken bool
	token        string
	mu           sync.Mutex
	manifests    map[string]*fakeManifest
	blobs        map[string][]byte
	blobHooks    map[string]func(http.ResponseWriter, []byte)
	requests     map[string]int
	headers      map[string]http.Header
	server       *httptest.Server
}

func newFakeRegistry(t *testing.T, repository string) *fakeRegistry {
	t.Helper()
	r := &fakeRegistry{
		t:          t,
		repository: repository,
		manifests:  map[string]*fakeManifest{},
		blobs:      map[string][]byte{},
		blobHooks:  map[string]func(http.ResponseWriter, []byte){},
		requests:   map[string]int{},
		headers:    map[string]http.Header{},
	}
	r.server = httptest.NewTLSServer(http.HandlerFunc(r.handle))
	t.Cleanup(r.server.Close)
	return r
}

func (r *fakeRegistry) host() string {
	return strings.TrimPrefix(r.server.URL, "https://")
}

func (r *fakeRegistry) manifestPath(reference string) string {
	return fmt.Sprintf("/v2/%s/manifests/%s", r.repository, reference)
}

func (r *fakeRegistry) blobPath(blobDigest string) string {
	return fmt.Sprintf("/v2/%s/blobs/%s", r.repository, blobDigest)
}

// url builds an oci:// source for reference. Digests are pinned with "@",
// tags with ":".
func (r *fakeRegistry) url(reference string) string {
	sep := ":"
	if strings.Contains(reference, ":") {
		sep = "@"
	}
	return fmt.Sprintf("oci://%s/%s%s%s", r.host(), r.repository, sep, reference)
}

func (r *fakeRegistry) fetcher() *Fetcher {
	return newTestFetcherWithTLSServer(r.t, r.server)
}

func (r *fakeRegistry) addManifest(reference string, m ociManifestOrIndex) []byte {
	r.t.Helper()
	raw, err := json.Marshal(m)
	if !assert.NoError(r.t, err) {
		r.t.FailNow()
	}
	r.addRawManifest(reference, raw, m.MediaType)
	return raw
}

func (r *fakeRegistry) addRawManifest(reference string, raw []byte, mediaType string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.manifests[r.manifestPath(reference)] = &fakeManifest{raw: raw, mediaType: mediaType}
}

func (r *fakeRegistry) addManifestEntry(reference string, entry *fakeManifest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.manifests[r.manifestPath(reference)] = entry
}

func (r *fakeRegistry) addBlob(payload []byte) string {
	blobDigest := sha256Digest(payload)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blobs[r.blobPath(blobDigest)] = payload
	return blobDigest
}

func (r *fakeRegistry) addBlobHook(payload []byte, hook func(http.ResponseWriter, []byte)) string {
	blobDigest := sha256Digest(payload)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blobs[r.blobPath(blobDigest)] = payload
	r.blobHooks[r.blobPath(blobDigest)] = hook
	return blobDigest
}

func (r *fakeRegistry) requestCount(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests[path]
}

func (r *fakeRegistry) headerValues(path, key string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h, ok := r.headers[path]; ok {
		return h.Values(key)
	}
	return nil
}

func (r *fakeRegistry) handle(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests[req.URL.Path]++
	r.headers[req.URL.Path] = req.Header.Clone()
	manifest := r.manifests[req.URL.Path]
	blob, isBlob := r.blobs[req.URL.Path]
	hook := r.blobHooks[req.URL.Path]
	requireToken := r.requireToken
	token := r.token
	r.mu.Unlock()

	if requireToken {
		if req.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"` + token + `"}`))
			return
		}
		if req.Header.Get("Authorization") != "Bearer "+token {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="reg"`, r.server.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	switch {
	case manifest != nil:
		w.Header().Set("Content-Type", manifest.mediaType)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(manifest.raw)))
		if manifest.contentDigest != "" {
			w.Header().Set("Docker-Content-Digest", manifest.contentDigest)
		}
		if manifest.chunked {
			half := len(manifest.raw) / 2
			_, _ = w.Write(manifest.raw[:half])
			w.(http.Flusher).Flush()
			_, _ = w.Write(manifest.raw[half:])
			return
		}
		_, _ = w.Write(manifest.raw)
	case isBlob:
		if hook != nil {
			hook(w, blob)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(blob)))
		_, _ = w.Write(blob)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func mustURL(t *testing.T, raw string) url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	return *u
}

func int64Ptr(v int64) *int64 { return &v }

func strPtr(v string) *string { return &v }

// TestSelectOCILayerCandidatesAndErrors covers the layer-selection contract
// without any registry: these cases all fail (or succeed) before a blob is
// requested.
func TestSelectOCILayerCandidatesAndErrors(t *testing.T) {
	size := int64(1)
	d := func(v string) string { return sha256Digest([]byte(v)) }
	layer := func(v, title string) ociDescriptor {
		l := ociDescriptor{MediaType: "application/octet-stream", Digest: d(v), Size: &size}
		if title != "" {
			l.Annotations = map[string]string{ocispec.AnnotationTitle: title}
		}
		return l
	}
	manifestOf := func(layers ...ociDescriptor) ociManifestOrIndex {
		return ociManifestOrIndex{
			SchemaVersion: 2,
			MediaType:     ocispec.MediaTypeImageManifest,
			Layers:        layers,
		}
	}

	t.Run("untitled layers are reported as such", func(t *testing.T) {
		_, err := selectOCILayer(manifestOf(layer("x", ""), layer("y", "")), &types.OCILayerSelector{Title: strPtr("x.raw")})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "0:<untitled>")
		assert.Contains(t, err.Error(), "1:<untitled>")
	})

	t.Run("candidate list is bounded", func(t *testing.T) {
		const layerCount = 10
		layers := make([]ociDescriptor, 0, layerCount)
		for i := 0; i < layerCount; i++ {
			layers = append(layers, layer(fmt.Sprintf("layer-%d", i), fmt.Sprintf("file-%d.raw", i)))
		}
		_, err := selectOCILayer(manifestOf(layers...), &types.OCILayerSelector{Title: strPtr("nope.raw")})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "file-7.raw")
		assert.NotContains(t, err.Error(), "file-8.raw")
		assert.Contains(t, err.Error(), "and 2 more")
	})

	t.Run("multi-layer manifest needs a selector", func(t *testing.T) {
		_, err := selectOCILayer(manifestOf(layer("a", ""), layer("b", "")), nil)
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "add a title, mediaType, digest, or index selector")
	})

	t.Run("zero layers", func(t *testing.T) {
		_, err := selectOCILayer(manifestOf(), nil)
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "contains no layers")
	})

	t.Run("ambiguous selector reports manifest positions", func(t *testing.T) {
		// Positions 1 and 2 are the matches; ?index= must count from the
		// start of the manifest, not from the match set.
		manifest := manifestOf(layer("other", ""), layer("dup1", "dup.raw"), layer("dup2", "dup.raw"))
		_, err := selectOCILayer(manifest, &types.OCILayerSelector{Title: strPtr("dup.raw")})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.Contains(t, err.Error(), "1:dup.raw")
		assert.Contains(t, err.Error(), "2:dup.raw")

		desc, err := selectOCILayer(manifest, &types.OCILayerSelector{Index: func() *int { i := 2; return &i }()})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, d("dup2"), desc.Digest.String())
	})
}

// A sha512-pinned manifest must work even when the registry omits the optional
// Docker-Content-Digest header, which oras-go's own descriptor generation
// cannot express because it always hashes with sha256.
func TestFetchFromOCI_SHA512ManifestPinnedByDigest(t *testing.T) {
	payload := []byte("sha512 pinned payload")
	blobDigest := sha256Digest(payload)

	reg := newFakeRegistry(t, "org/sha512")
	raw := reg.addManifest("placeholder", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))},
		},
	})
	reg.addBlob(payload)

	pinned := digest.SHA512.FromBytes(raw).String()
	reg.addRawManifest(pinned, raw, ocispec.MediaTypeImageManifest)

	got, err := reg.fetcher().FetchToBuffer(mustURL(t, reg.url(pinned)), FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)
}

// A registry that advertises a Docker-Content-Digest that does not match the
// bytes it served must be rejected.
func TestFetchFromOCI_LyingDockerContentDigestRejected(t *testing.T) {
	payload := []byte("payload")
	blobDigest := sha256Digest(payload)

	reg := newFakeRegistry(t, "org/lying")
	raw := reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))},
		},
	})
	reg.addManifestEntry("v1", &fakeManifest{
		raw:           raw,
		mediaType:     ocispec.MediaTypeImageManifest,
		contentDigest: sha256Digest([]byte("something else")),
	})
	reg.addBlob(payload)

	_, err := reg.fetcher().FetchToBuffer(mustURL(t, reg.url("v1")), FetchOptions{})
	var hashErr util.ErrHashMismatch
	assert.ErrorAs(t, err, &hashErr)
}

// A chunked blob shorter than its descriptor size must fail the size check,
// not be written out truncated.
func TestFetchFromOCI_TruncatedChunkedBlobRejected(t *testing.T) {
	payload := []byte("truncated payload")
	reg := newFakeRegistry(t, "org/truncated")
	blobDigest := reg.addBlobHook(payload, func(w http.ResponseWriter, blob []byte) {
		// No Content-Length: send all but one byte in two flushes.
		half := len(blob) / 2
		_, _ = w.Write(blob[:half])
		w.(http.Flusher).Flush()
		_, _ = w.Write(blob[half : len(blob)-1])
	})
	reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))},
		},
	})

	_, err := reg.fetcher().FetchToBuffer(mustURL(t, reg.url("v1")), FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "OCI blob size mismatch")
}

// A blob read that hits the configured deadline must surface ErrTimeout rather
// than the raw context error.
func TestFetchFromOCI_MidBlobTimeoutMapsToErrTimeout(t *testing.T) {
	payload := []byte("slow payload")
	reg := newFakeRegistry(t, "org/slow")
	blobDigest := reg.addBlobHook(payload, func(w http.ResponseWriter, blob []byte) {
		half := len(blob) / 2
		_, _ = w.Write(blob[:half])
		w.(http.Flusher).Flush()
		time.Sleep(2 * time.Second)
		_, _ = w.Write(blob[half:])
	})
	reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))},
		},
	})

	f := reg.fetcher()
	timeout := 1
	if !assert.NoError(t, f.UpdateHttpTimeoutsAndCAs(types.Timeouts{HTTPTotal: &timeout}, nil, types.Proxy{})) {
		t.FailNow()
	}

	got, err := f.FetchToBuffer(mustURL(t, reg.url("v1")), FetchOptions{})
	assert.ErrorIs(t, err, ErrTimeout)
	// The deadline must have expired mid-blob: the prefix flushed by the
	// server is all that can have been written.
	half := len(payload) / 2
	assert.Equal(t, payload[:half], got, "the fetch should have failed while reading the blob")
}

// A failing destination must not cause the remainder of the blob to be drained.
func TestFetchFromOCI_DestinationErrorStopsReading(t *testing.T) {
	payload := []byte(strings.Repeat("x", 4096))
	reg := newFakeRegistry(t, "org/dest")
	restSent := make(chan struct{})
	defer close(restSent)
	blobDigest := reg.addBlobHook(payload, func(w http.ResponseWriter, blob []byte) {
		half := len(blob) / 2
		_, _ = w.Write(blob[:half])
		w.(http.Flusher).Flush()
		// Withhold the rest until the test has seen the fetch return.
		<-restSent
		_, _ = w.Write(blob[half:])
	})
	reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))},
		},
	})

	done := make(chan error, 1)
	go func() {
		done <- reg.fetcher().fetchFromOCI(mustURL(t, reg.url("v1")), &failingWriter{}, FetchOptions{})
	}()

	select {
	case err := <-done:
		if !assert.Error(t, err) {
			t.FailNow()
		}
		assert.ErrorIs(t, err, errFailingWrite)
	case <-time.After(2 * time.Second):
		t.Fatal("fetchFromOCI did not return while the body was incomplete: it kept reading after the write failed")
	}
}

var errFailingWrite = errors.New("destination write failed")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errFailingWrite }

// A certificate that does not verify fails identically on every attempt, so it
// must be reported rather than retried until httpTotal expires.
func TestFetchFromOCI_UntrustedCertificateFailsFast(t *testing.T) {
	payload := []byte("x")
	reg := newFakeRegistry(t, "org/untrusted")
	blobDigest := reg.addBlob(payload)
	reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))},
		},
	})

	// Deliberately do not install the test registry's CA.
	l := log.New(false)
	f := &Fetcher{Logger: &l}
	timeout := 5
	if !assert.NoError(t, f.UpdateHttpTimeoutsAndCAs(types.Timeouts{HTTPTotal: &timeout}, nil, types.Proxy{})) {
		t.FailNow()
	}

	start := time.Now()
	_, err := f.FetchToBuffer(mustURL(t, reg.url("v1")), FetchOptions{})
	elapsed := time.Since(start)
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "certificate")
	assert.NotErrorIs(t, err, ErrTimeout)
	assert.Less(t, elapsed, 4*time.Second, "the failure must not be retried until the deadline")
}

// oras maps docker.io to its registry endpoint; blob requests already use that
// mapping, so manifest requests must too.
func TestOCIManifestHost(t *testing.T) {
	assert.Equal(t, "registry-1.docker.io", manifestHost(registry.Reference{Registry: "docker.io"}))
	assert.Equal(t, "quay.io", manifestHost(registry.Reference{Registry: "quay.io"}))
	assert.Equal(t, "127.0.0.1:5000", manifestHost(registry.Reference{Registry: "127.0.0.1:5000"}))
}

func TestFetchFromOCI_RejectsUnsupportedSchemaVersion(t *testing.T) {
	payload := []byte("schema-version")
	reg := newFakeRegistry(t, "org/schema")
	blobDigest := reg.addBlob(payload)

	raw, err := json.Marshal(ociManifestOrIndex{
		SchemaVersion: 1,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))},
		},
	})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	reg.addRawManifest("v1", raw, ocispec.MediaTypeImageManifest)

	_, err = reg.fetcher().FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/schema:v1", reg.host())), FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "unsupported OCI manifest schema version")
}

func TestFetchFromOCI_RejectsIndexDescriptorSizeMismatch(t *testing.T) {
	payload := []byte("index-size")
	reg := newFakeRegistry(t, "org/idxsize")
	blobDigest := reg.addBlob(payload)

	childRaw := reg.addManifest("child", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))},
		},
	})
	childDigest := sha256Digest(childRaw)
	reg.addRawManifest(childDigest, childRaw, ocispec.MediaTypeImageManifest)

	// The index lies about the child's size by one byte.
	wrongSize := int64(len(childRaw) - 1)
	reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageIndex,
		Manifests: []ociDescriptor{
			{
				MediaType: ocispec.MediaTypeImageManifest,
				Digest:    childDigest,
				Size:      &wrongSize,
				Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
			},
		},
	})

	_, err := reg.fetcher().FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/idxsize:v1", reg.host())), FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.Contains(t, err.Error(), "OCI manifest size mismatch")
}

// A response that delivers exactly the declared size and then keeps the
// connection open until the deadline expires must be reported as a timeout,
// not as an oversized blob.
func TestFetchFromOCI_TrailingProbeTimeoutIsErrTimeout(t *testing.T) {
	payload := []byte("exact-size payload")
	reg := newFakeRegistry(t, "org/probe")
	blobDigest := reg.addBlobHook(payload, func(w http.ResponseWriter, blob []byte) {
		_, _ = w.Write(blob)
		w.(http.Flusher).Flush()
		// Hold the connection open without sending EOF.
		time.Sleep(2 * time.Second)
	})
	reg.addManifest("v1", ociManifestOrIndex{
		SchemaVersion: 2,
		MediaType:     ocispec.MediaTypeImageManifest,
		Layers: []ociDescriptor{
			{MediaType: "application/octet-stream", Digest: blobDigest, Size: int64Ptr(int64(len(payload)))},
		},
	})

	f := reg.fetcher()
	timeout := 1
	if !assert.NoError(t, f.UpdateHttpTimeoutsAndCAs(types.Timeouts{HTTPTotal: &timeout}, nil, types.Proxy{})) {
		t.FailNow()
	}

	_, err := f.FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/probe:v1", reg.host())), FetchOptions{})
	assert.ErrorIs(t, err, ErrTimeout)
	assert.NotContains(t, err.Error(), "size mismatch")
}

// Tokens acquired over HTTPS must not be replayed on a plaintext HTTP request
// after the same registry is switched to insecure.
func TestFetchFromOCI_TokenCacheScopedToScheme(t *testing.T) {
	payload := []byte("scheme-scoped-token")
	blobDigest := sha256Digest(payload)
	manifest := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)

	var tokenRequests atomic.Int32
	var mu sync.Mutex
	var plaintextAuth []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectedToken := "https-token"
		scheme := "https"
		if r.TLS == nil {
			expectedToken = "http-token"
			scheme = "http"
		}
		if r.URL.Path == "/token" {
			tokenRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"` + expectedToken + `"}`))
			return
		}
		if r.TLS == nil {
			mu.Lock()
			plaintextAuth = append(plaintextAuth, r.Header.Get("Authorization"))
			mu.Unlock()
		}
		if r.Header.Get("Authorization") != "Bearer "+expectedToken {
			w.Header().Set("Www-Authenticate", fmt.Sprintf(`Bearer realm="%s://%s/token",service="reg"`, scheme, r.Host))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/org/scheme/manifests/v1":
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			_, _ = w.Write(manifest)
		case "/v2/org/scheme/blobs/" + blobDigest:
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	host, certPEM := newDualProtocolServer(t, handler)
	f := newTestFetcherWithPEM(t, certPEM)
	source := mustURL(t, fmt.Sprintf("oci://%s/org/scheme:v1", host))

	got, err := f.FetchToBuffer(source, FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)

	insecure := true
	f.UpdateOCIConfig(types.Oci{
		Registries: []types.OciRegistry{{Host: host, Insecure: &insecure}},
	})
	for i := 0; i < 2; i++ {
		got, err = f.FetchToBuffer(source, FetchOptions{})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, payload, got)
	}

	mu.Lock()
	seen := append([]string(nil), plaintextAuth...)
	mu.Unlock()
	for _, auth := range seen {
		assert.NotEqual(t, "Bearer https-token", auth, "an HTTPS token must not be sent over plaintext HTTP")
	}
	assert.Equal(t, int32(2), tokenRequests.Load(), "one token per scheme, reused within HTTP")
}

// An OCI CA source resolves over HTTP or HTTPS depending on the registry
// policy. Changing the policy must not return bytes cached from the other
// transport.
func TestCABlobCacheScopedToTransportPolicy(t *testing.T) {
	httpPayload := []byte("http-ca-bytes")
	httpsPayload := []byte("https-ca-bytes")
	httpDigest, httpsDigest := sha256Digest(httpPayload), sha256Digest(httpsPayload)
	httpManifest := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, httpPayload, httpDigest)
	httpsManifest := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, httpsPayload, httpsDigest)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, manifest, blobDigest := httpPayload, httpManifest, httpDigest
		if r.TLS != nil {
			payload, manifest, blobDigest = httpsPayload, httpsManifest, httpsDigest
		}
		switch r.URL.Path {
		case "/v2/org/ca/manifests/v1":
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			_, _ = w.Write(manifest)
		case "/v2/org/ca/blobs/" + blobDigest:
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	host, certPEM := newDualProtocolServer(t, handler)
	f := newTestFetcherWithPEM(t, certPEM)
	source := fmt.Sprintf("oci://%s/org/ca:v1", host)
	ca := types.Resource{Source: &source}

	insecure := true
	f.UpdateOCIConfig(types.Oci{
		Registries: []types.OciRegistry{{Host: host, Insecure: &insecure}},
	})
	got, err := f.getCABlob(ca)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, httpPayload, got)

	insecure = false
	f.UpdateOCIConfig(types.Oci{
		Registries: []types.OciRegistry{{Host: host, Insecure: &insecure}},
	})
	got, err = f.getCABlob(ca)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, httpsPayload, got)
}

// CA cache entries must also distinguish verification and compression so a
// replacement config cannot reuse bytes that were not checked under its
// settings.
func TestCABlobCacheRespectsVerificationAndCompression(t *testing.T) {
	newFetcher := func(t *testing.T) *Fetcher {
		l := log.New(false)
		f := &Fetcher{Logger: &l}
		timeout := 5
		if !assert.NoError(t, f.UpdateHttpTimeoutsAndCAs(types.Timeouts{HTTPTotal: &timeout}, nil, types.Proxy{})) {
			t.FailNow()
		}
		return f
	}

	t.Run("verification hash", func(t *testing.T) {
		payload := []byte("ca-verification-payload")
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(payload)
		}))
		defer srv.Close()

		f := newFetcher(t)
		source := srv.URL + "/ca"
		got, err := f.getCABlob(types.Resource{Source: &source})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, payload, got)

		wrongHash := "sha256-" + strings.TrimPrefix(sha256Digest([]byte("other")), "sha256:")
		_, err = f.getCABlob(types.Resource{
			Source:       &source,
			Verification: types.Verification{Hash: &wrongHash},
		})
		if !assert.Error(t, err) {
			t.FailNow()
		}
		var hashErr util.ErrHashMismatch
		assert.ErrorAs(t, err, &hashErr)
	})

	t.Run("compression", func(t *testing.T) {
		plain := []byte("ca-compressed-payload")
		compressed := gzipBytes(t, plain)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(compressed)
		}))
		defer srv.Close()

		f := newFetcher(t)
		source := srv.URL + "/ca"
		got, err := f.getCABlob(types.Resource{Source: &source})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, compressed, got)

		gzipCompression := "gzip"
		got, err = f.getCABlob(types.Resource{Source: &source, Compression: &gzipCompression})
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		assert.Equal(t, plain, got)
	})
}

func TestOCIRequestLogURLOmitsQuery(t *testing.T) {
	u := mustURL(t, "https://registry.example/v2/org/repo/blobs/sha256:abc?sig=secret&expires=1")
	got := ociRequestLogURL(&u)
	assert.Equal(t, "https://registry.example/v2/org/repo/blobs/sha256:abc", got)
	assert.NotContains(t, got, "secret")
}

// A failed redirected blob download must not include the presigned URL's
// query string in the returned diagnostic.
func TestFetchFromOCI_ErrorDiagnosticOmitsSignedQuery(t *testing.T) {
	payload := []byte("signed-query-payload")
	blobDigest := sha256Digest(payload)
	manifest := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)

	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/signed/manifests/v1":
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			_, _ = w.Write(manifest)
		case "/v2/org/signed/blobs/" + blobDigest:
			http.Redirect(w, r, srv.URL+"/presigned/blob?sig=supersecret&expires=1", http.StatusTemporaryRedirect)
		case "/presigned/blob":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":[{"code":"DENIED","message":"access denied"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	f := newTestFetcherWithTLSServer(t, srv)
	_, err := f.FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/signed:v1", strings.TrimPrefix(srv.URL, "https://"))), FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.ErrorIs(t, err, ErrFailed)
	assert.Contains(t, err.Error(), "403")
	assert.NotContains(t, err.Error(), "supersecret")
	assert.NotContains(t, err.Error(), "sig=")
}

// net/http sets Referer from the previous hop, query string included, before
// it consults the redirect policy. A presigned URL must not be forwarded to a
// different origin that way.
func TestOCIRedirectPolicy_CrossOriginRedirectOmitsReferer(t *testing.T) {
	var gotReferer atomic.Value
	gotReferer.Store("unset")
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReferer.Store(r.Header.Get("Referer"))
	}))
	defer dest.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/final", http.StatusTemporaryRedirect)
	}))
	defer src.Close()

	get := func(checkRedirect func(*http.Request, []*http.Request) error) string {
		gotReferer.Store("unset")
		client := &http.Client{CheckRedirect: checkRedirect}
		resp, err := client.Get(src.URL + "/blob?sig=supersecret")
		if !assert.NoError(t, err) {
			t.FailNow()
		}
		_ = resp.Body.Close()
		return gotReferer.Load().(string)
	}

	// Control: with net/http's default policy the signed URL is forwarded, so
	// the assertion below cannot pass vacuously.
	assert.Contains(t, get(nil), "sig=supersecret")

	assert.Empty(t, get(ociRedirectPolicy(func(string) bool { return true })))
}

// newSelfSignedLoopbackCert returns a certificate for 127.0.0.1 that no test
// fetcher trusts.
func newSelfSignedLoopbackCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "untrusted-cdn"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// Transport failures already wrap ErrFailed but arrive as *url.Error, whose
// text carries the full request URL. A presigned CDN hop with an untrusted
// certificate must not echo its query string.
func TestFetchFromOCI_UntrustedPresignedHostErrorOmitsSignedQuery(t *testing.T) {
	payload := []byte("untrusted-cdn-payload")
	blobDigest := sha256Digest(payload)
	manifest := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)

	// httptest servers share one built-in certificate, so the CDN needs its
	// own to fall outside the fetcher's pool.
	cdn := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	cdn.TLS = &tls.Config{Certificates: []tls.Certificate{newSelfSignedLoopbackCert(t)}}
	cdn.StartTLS()
	defer cdn.Close()

	reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/untrusted/manifests/v1":
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			_, _ = w.Write(manifest)
		case "/v2/org/untrusted/blobs/" + blobDigest:
			http.Redirect(w, r, cdn.URL+"/presigned/blob?sig=supersecret&expires=1", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer reg.Close()

	f := newTestFetcherWithTLSServer(t, reg)
	_, err := f.FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/untrusted:v1", strings.TrimPrefix(reg.URL, "https://"))), FetchOptions{})
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.ErrorIs(t, err, ErrFailed)
	assert.Contains(t, err.Error(), "certificate")
	assert.NotContains(t, err.Error(), "supersecret")
	assert.NotContains(t, err.Error(), "sig=")
}

func TestMapOCIErrorSanitizesErrorsWrappingErrFailed(t *testing.T) {
	t.Run("strips the query and keeps the chain", func(t *testing.T) {
		inner := &url.Error{Op: "Get", URL: "https://cdn.example/blob?sig=supersecret", Err: errors.New("boom")}
		in := fmt.Errorf("%w: %w", ErrFailed, inner)
		got := mapOCIError(in, "fetching blob")
		assert.ErrorIs(t, got, ErrFailed)
		assert.ErrorIs(t, got, inner)
		assert.NotContains(t, got.Error(), "supersecret")
		assert.Contains(t, got.Error(), "https://cdn.example/blob")
	})

	t.Run("returns an error without a URL query unchanged", func(t *testing.T) {
		in := fmt.Errorf("%w: OCI manifest contains no layers", ErrFailed)
		assert.Same(t, in, mapOCIError(in, "fetching manifest"))
	})
}

// A plaintext HTTP response to an HTTPS attempt is a deterministic scheme
// mismatch, not a transient failure to retry until the deadline.
func TestFetchFromOCI_PlaintextHTTPResponseFailsFast(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	l := log.New(false)
	f := &Fetcher{Logger: &l}
	timeout := 2
	if !assert.NoError(t, f.UpdateHttpTimeoutsAndCAs(types.Timeouts{HTTPTotal: &timeout}, nil, types.Proxy{})) {
		t.FailNow()
	}

	start := time.Now()
	_, err := f.FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/plain:v1", host)), FetchOptions{})
	elapsed := time.Since(start)
	if !assert.Error(t, err) {
		t.FailNow()
	}
	assert.ErrorIs(t, err, ErrFailed)
	assert.NotErrorIs(t, err, ErrTimeout)
	assert.Contains(t, err.Error(), "plaintext HTTP")
	assert.Less(t, elapsed, 1500*time.Millisecond, "the failure must not be retried until the deadline")
}

// A 429 from a registry (for example Docker Hub's anonymous pull limit) is
// retried with the same backoff as 5xx responses.
func TestFetchFromOCI_RetriesTooManyRequests(t *testing.T) {
	payload := []byte("retry-429")
	blobDigest := sha256Digest(payload)
	manifest := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, blobDigest)
	var attempts atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/org/ratelimit/manifests/v1":
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			_, _ = w.Write(manifest)
		case "/v2/org/ratelimit/blobs/" + blobDigest:
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	f := newTestFetcherWithTLSServer(t, srv)
	got, err := f.FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/ratelimit:v1", strings.TrimPrefix(srv.URL, "https://"))), FetchOptions{})
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	assert.Equal(t, payload, got)
	assert.Equal(t, int32(2), attempts.Load())
}

func TestFetchFromOCI_RejectsIndexDescriptorWithoutSize(t *testing.T) {
	payload := []byte("index-no-size")
	childRaw := makeSingleLayerManifest(t, ocispec.MediaTypeImageManifest, payload, sha256Digest(payload))
	childDigest := sha256Digest(childRaw)

	for _, tc := range []struct {
		name    string
		size    *int64
		wantErr string
	}{
		{"missing size", nil, "missing size"},
		{"negative size", int64Ptr(-1), "negative size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newFakeRegistry(t, "org/nosize")
			reg.addBlob(payload)
			reg.addRawManifest(childDigest, childRaw, ocispec.MediaTypeImageManifest)
			reg.addManifest("v1", ociManifestOrIndex{
				SchemaVersion: 2,
				MediaType:     ocispec.MediaTypeImageIndex,
				Manifests: []ociDescriptor{
					{
						MediaType: ocispec.MediaTypeImageManifest,
						Digest:    childDigest,
						Size:      tc.size,
						Platform:  &ocispec.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH},
					},
				},
			})

			_, err := reg.fetcher().FetchToBuffer(mustURL(t, fmt.Sprintf("oci://%s/org/nosize:v1", reg.host())), FetchOptions{})
			if !assert.Error(t, err) {
				t.FailNow()
			}
			assert.ErrorIs(t, err, ErrFailed)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Equal(t, 0, reg.requestCount(reg.manifestPath(childDigest)), "the child manifest must not be fetched")
		})
	}
}
