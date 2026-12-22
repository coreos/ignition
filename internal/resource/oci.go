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
	"context"
	_ "crypto/sha256"
	_ "crypto/sha512"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/coreos/ignition/v2/config/v3_7_experimental/types"
	"github.com/coreos/ignition/v2/internal/util"
	"github.com/coreos/ignition/v2/internal/version"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

const (
	mediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"

	// maxOCIManifestSize bounds manifest and index responses read into memory.
	maxOCIManifestSize = 4 * 1024 * 1024 // 4 MiB
	// maxOCIIndexDepth bounds nested OCI image index dereferencing.
	maxOCIIndexDepth = 2
	// maxOCILayersInError bounds how many candidate layers an error lists.
	maxOCILayersInError = 8
)

var ociManifestAccept = strings.Join([]string{
	ocispec.MediaTypeImageManifest,
	ocispec.MediaTypeImageIndex,
	mediaTypeDockerManifest,
	mediaTypeDockerManifestList,
}, ", ")

// ociErrorURLRegexp finds HTTP(S) URLs embedded in errors returned by
// oras-go so query strings (which may contain presigned credentials) can be
// stripped before logging or returning the error.
var ociErrorURLRegexp = regexp.MustCompile(`https?://[^\s"']+`)

// ociDescriptor is a minimal descriptor used when decoding manifests and
// indexes. Size is a pointer so missing sizes can be distinguished from 0.
type ociDescriptor struct {
	MediaType   string            `json:"mediaType,omitempty"`
	Digest      string            `json:"digest"`
	Size        *int64            `json:"size,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Platform    *ocispec.Platform `json:"platform,omitempty"`
}

type ociManifestOrIndex struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType,omitempty"`
	ArtifactType  string          `json:"artifactType,omitempty"`
	Manifests     []ociDescriptor `json:"manifests,omitempty"`
	Layers        []ociDescriptor `json:"layers,omitempty"`
}

// UpdateOCIConfig updates the OCI registry settings on the Fetcher.
func (f *Fetcher) UpdateOCIConfig(oci types.Oci) {
	// Seed the bearer token caches here rather than lazily in fetchFromOCI:
	// stages receive a copy of the Fetcher, so a cache created later would
	// live in the copy and be discarded between file fetches. auth.Cache is
	// an interface over a pointer, so copies share the same caches.
	f.ensureOCIAuthCaches()
	if len(oci.Registries) == 0 {
		f.ociInsecureRegistries = nil
		return
	}
	insecure := make(map[string]bool, len(oci.Registries))
	for _, r := range oci.Registries {
		if r.Insecure != nil && *r.Insecure {
			insecure[strings.ToLower(r.Host)] = true
		}
	}
	f.ociInsecureRegistries = insecure
}

func (f *Fetcher) isOCIHostInsecure(host string) bool {
	return f.ociInsecureRegistries[strings.ToLower(host)]
}

func (f *Fetcher) ensureOCIAuthCaches() {
	if f.ociAuthHTTP == nil {
		f.ociAuthHTTP = auth.NewCache()
	}
	if f.ociAuthHTTPS == nil {
		f.ociAuthHTTPS = auth.NewCache()
	}
}

func (f *Fetcher) ociAuthCache(insecure bool) auth.Cache {
	f.ensureOCIAuthCaches()
	if insecure {
		return f.ociAuthHTTP
	}
	return f.ociAuthHTTPS
}

// fetchFromOCI fetches an OCI artifact blob into dest and verifies its OCI
// digest and size. FetchOptions.HTTPVerb, Headers, RetryCodes, and LocalPort
// are not used: Resource validation rejects httpHeaders for the oci scheme,
// and the OCI client manages its own Accept, Accept-Encoding, and Bearer auth
// headers.
func (f *Fetcher) fetchFromOCI(u url.URL, dest io.Writer, opts FetchOptions) error {
	if f.client == nil {
		if err := f.newHttpClient(); err != nil {
			return err
		}
	}

	ref, err := types.ParseOCIReference(&u)
	if err != nil {
		return err
	}

	insecure := f.isOCIHostInsecure(ref.Host)
	scheme := "https"
	if insecure {
		scheme = "http"
	}

	ctx := context.Background()
	if f.client.timeout != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.client.timeout)
		defer cancel()
	}

	// UpdateOCIConfig normally seeds these before stages copy the Fetcher.
	// Fetchers that were never configured (providers, tests) get them here;
	// like the rest of the unexported Fetcher state, that path is not safe
	// for concurrent use.
	client := f.newOCIClient(insecure, f.ociAuthCache(insecure))
	repo := &remote.Repository{
		Client:    client,
		PlainHTTP: insecure,
		Reference: registry.Reference{
			Registry:   strings.ToLower(ref.Host),
			Repository: ref.Repository,
		},
	}

	manifest, err := resolveOCIManifest(ctx, client, scheme, manifestHost(repo.Reference), ref)
	if err != nil {
		return err
	}

	layerDesc, err := selectOCILayer(manifest, ref.Layer)
	if err != nil {
		return err
	}

	rc, err := repo.Blobs().Fetch(ctx, layerDesc)
	if err != nil {
		return mapOCIError(err, fmt.Sprintf("fetching blob %s", layerDesc.Digest))
	}
	defer func() {
		_ = rc.Close()
	}()

	// Hash the bytes as they arrive so a digest mismatch can report what was
	// actually received, not just what was expected.
	sum := layerDesc.Digest.Algorithm().Hash()
	verifyReader := content.NewVerifyReader(io.TeeReader(rc, sum), layerDesc)
	verifiedDest := &ociDestWriter{dest: dest}
	decompressErr := f.decompressCopyHashAndVerify(verifiedDest, verifyReader, opts)
	if verifiedDest.err != nil {
		// Writing the resource failed (e.g. ENOSPC). Report that rather than
		// draining the rest of the blob only to fail the size check.
		return verifiedDest.err
	}

	// Drain any trailing bytes (e.g. after a gzip stream trailer or an early
	// decompression error) so the OCI blob digest and size are verified and
	// reported as the primary cause when the blob itself was corrupted.
	if _, drainErr := io.Copy(io.Discard, verifyReader); drainErr != nil {
		return mapOCIVerifyError(ctx, drainErr, layerDesc, sum)
	}
	if verifyErr := verifyReader.Verify(); verifyErr != nil {
		return mapOCIVerifyError(ctx, verifyErr, layerDesc, sum)
	}
	return decompressErr
}

// ociDestWriter records the first write error so the caller can distinguish a
// failing destination from a corrupt blob.
type ociDestWriter struct {
	dest io.Writer
	err  error
}

func (w *ociDestWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	n, err := w.dest.Write(p)
	if err != nil {
		w.err = err
	}
	return n, err
}

func (f *Fetcher) newOCIClient(insecure bool, cache auth.Cache) *auth.Client {
	return &auth.Client{
		Client: &http.Client{
			Transport:     &ociRetryingTransport{client: f.client},
			CheckRedirect: ociRedirectPolicy(f.isOCIHostInsecure),
		},
		Header: http.Header{
			// OCI blobs are content-addressed, so a transparently decompressed
			// response would never match the descriptor digest. Ask for the
			// bytes as stored, matching what fetchFromHTTP does for http(s).
			"Accept-Encoding": []string{"identity"},
			"User-Agent":      []string{"Ignition/" + version.Raw},
		},
		Cache: cache,
	}
}

// ociRetryingTransport wraps Ignition's configured http.Transport (custom CAs,
// proxy, ResponseHeaderTimeout, earlyrand TLS) with Ignition's retry and
// backoff policy. Redirect policy rejections happen in http.Client.Do above
// RoundTrip, so they are terminal and never retried.
type ociRetryingTransport struct {
	client *HttpClient
}

func (t *ociRetryingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || req.URL.Host == "" {
		return nil, fmt.Errorf("%w: OCI request URL has no host", ErrFailed)
	}
	if req.URL.User != nil {
		return nil, fmt.Errorf("%w: OCI request URL must not contain userinfo", ErrFailed)
	}

	ctx := req.Context()
	duration := initialBackoff
	for attempt := 1; ; attempt++ {
		t.client.logger.Info("%s %s: attempt #%d", req.Method, ociRequestLogURL(req.URL), attempt)
		resp, err := t.client.transport.RoundTrip(req)
		if err == nil {
			t.client.logger.Info("%s result: %s", req.Method, http.StatusText(resp.StatusCode))
			if !shouldRetryHttp(resp.StatusCode, FetchOptions{RetryCodes: ociRetryCodes}) {
				return resp, nil
			}
			_ = resp.Body.Close()
		} else {
			t.client.logger.Info("%s error: %v", req.Method, err)
			if ctx.Err() != nil {
				return nil, mapOCIRequestError(ctx.Err())
			}
			// A certificate verification failure is deterministic: the same
			// certificate and the same pool will fail identically on every
			// retry, so report it instead of hanging until httpTotal expires.
			var verifyErr *tls.CertificateVerificationError
			if errors.As(err, &verifyErr) {
				return nil, fmt.Errorf("%w: %v", ErrFailed, err)
			}
			// Speaking TLS to a plaintext HTTP endpoint produces a TLS
			// record header error instead of a certificate error. Retrying
			// cannot succeed until the operator opts the registry into
			// plaintext or the endpoint switches to HTTPS.
			var recordErr tls.RecordHeaderError
			if errors.As(err, &recordErr) && string(recordErr.RecordHeader[:]) == "HTTP/" {
				return nil, fmt.Errorf("%w: registry responded with plaintext HTTP to an HTTPS request; set ignition.oci.registries[].insecure to opt in: %v", ErrFailed, err)
			}
		}

		select {
		case <-time.After(duration):
		case <-ctx.Done():
			return nil, mapOCIRequestError(ctx.Err())
		}
		duration = min(duration*2, maxBackoff)
	}
}

// ociRetryCodes are status codes retried in addition to 5xx responses. A
// registry may answer with 429 when a rate or anonymous pull limit is hit.
var ociRetryCodes = []int{http.StatusTooManyRequests}

// ociRequestLogURL returns u without its query string, which for redirected
// blob downloads may contain presigned credentials.
func ociRequestLogURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	clean := *u
	clean.RawQuery = ""
	clean.ForceQuery = false
	return clean.Redacted()
}

func mapOCIRequestError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrTimeout
	}
	return err
}

// ociRedirectPolicy returns an HTTP redirect policy that allows plaintext
// HTTP redirects only to hosts accepted by isInsecure (host:port), and strips
// credentials and the Referer header when a redirect leaves the original
// origin. A nil isInsecure allows no plaintext HTTP redirects.
func ociRedirectPolicy(isInsecure func(host string) bool) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		// Any scheme other than http(s) is rejected even for an insecure
		// registry: the transport would fail on it deterministically and the
		// retry loop would never end.
		if req.URL.Scheme != "https" && req.URL.Scheme != "http" {
			return fmt.Errorf("refusing redirect to unsupported scheme %q", req.URL.Scheme)
		}
		// Plaintext is only allowed to a host the configuration opted in, not
		// merely because the registry that redirected us was opted in.
		if req.URL.Scheme != "https" {
			if isInsecure == nil || !isInsecure(req.URL.Host) {
				return fmt.Errorf("refusing insecure redirect to %s", req.URL.Host)
			}
		}
		if len(via) > 0 {
			orig := via[0]
			sameOriginChain := strings.EqualFold(req.URL.Host, orig.URL.Host) && req.URL.Scheme == orig.URL.Scheme
			if sameOriginChain {
				for _, hop := range via[1:] {
					if !strings.EqualFold(hop.URL.Host, orig.URL.Host) || hop.URL.Scheme != orig.URL.Scheme {
						sameOriginChain = false
						break
					}
				}
			}
			if !sameOriginChain {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
				// net/http sets Referer from the previous hop, query
				// string included, before calling this policy.
				req.Header.Del("Referer")
			}
		}
		return nil
	}
}

// manifestHost returns the registry endpoint to use for manifest requests.
// oras rewrites docker.io to its registry endpoint and blob requests already
// use that mapping, so manifests must be requested from the same host.
func manifestHost(ref registry.Reference) string {
	return ref.Host()
}

func resolveOCIManifest(ctx context.Context, client *auth.Client, scheme, host string, ref types.OCIReference) (ociManifestOrIndex, error) {
	currentRef := ref.Reference
	expectedDigest := ref.Digest
	var expectedSize *int64

	for depth := 0; ; depth++ {
		raw, contentType, err := fetchOCIManifestBytes(ctx, client, scheme, host, ref.Repository, currentRef, expectedDigest, expectedSize)
		if err != nil {
			return ociManifestOrIndex{}, err
		}

		var doc ociManifestOrIndex
		if err := json.Unmarshal(raw, &doc); err != nil {
			return ociManifestOrIndex{}, fmt.Errorf("%w: parsing OCI manifest: %v", ErrFailed, err)
		}
		if doc.SchemaVersion != 2 {
			return ociManifestOrIndex{}, fmt.Errorf("%w: unsupported OCI manifest schema version %d", ErrFailed, doc.SchemaVersion)
		}

		mt := effectiveOCIMediaType(contentType, doc.MediaType)
		switch {
		case isOCIIndexMediaType(mt) || (mt == "" && len(doc.Manifests) > 0 && len(doc.Layers) == 0):
			if depth >= maxOCIIndexDepth {
				return ociManifestOrIndex{}, fmt.Errorf("%w: OCI image index nesting exceeds maximum depth", ErrFailed)
			}
			chosen, err := selectOCIIndexManifest(doc.Manifests, runtime.GOOS, runtime.GOARCH)
			if err != nil {
				// A nested index may be listed without platform metadata;
				// the platform match is then made in the child index. Only
				// follow a single such descriptor, so an index that lists
				// several remains an error rather than a guess.
				nested, ok := platformlessIndexDescriptor(doc.Manifests)
				if !ok {
					return ociManifestOrIndex{}, fmt.Errorf("%w: %v", ErrFailed, err)
				}
				chosen = nested
			}
			if _, err := parseOCIDigest(chosen.Digest); err != nil {
				return ociManifestOrIndex{}, fmt.Errorf("%w: invalid manifest digest %q in OCI image index", ErrFailed, chosen.Digest)
			}
			if chosen.Size == nil {
				// The size is required by the OCI descriptor spec. Without it
				// the child manifest would bypass the expected-size check.
				return ociManifestOrIndex{}, fmt.Errorf("%w: invalid manifest descriptor in OCI image index: missing size", ErrFailed)
			}
			if *chosen.Size < 0 {
				return ociManifestOrIndex{}, fmt.Errorf("%w: invalid manifest descriptor in OCI image index: negative size %d", ErrFailed, *chosen.Size)
			}
			currentRef = chosen.Digest
			expectedDigest = chosen.Digest
			expectedSize = chosen.Size
		case isOCIManifestMediaType(mt) || mt == "":
			// An empty media type is treated as a manifest: Docker registries
			// have served schema 2 manifests without one. A document with no
			// layers then fails in selectOCILayer with a clearer message than
			// "unsupported media type".
			return doc, nil
		default:
			return ociManifestOrIndex{}, fmt.Errorf("%w: unsupported OCI manifest media type %q", ErrFailed, mt)
		}
	}
}

// fetchOCIManifestBytes fetches a manifest, following redirects and exchanging
// a bearer token as needed. The body is verified against expectedDigest when it
// is set, and against the registry's Docker-Content-Digest header otherwise.
func fetchOCIManifestBytes(ctx context.Context, client *auth.Client, scheme, host, repository, reference, expectedDigest string, expectedSize *int64) ([]byte, string, error) {
	ctx = auth.AppendRepositoryScope(ctx, registry.Reference{
		Registry:   host,
		Repository: repository,
	}, auth.ActionPull)

	manifestURL := fmt.Sprintf("%s://%s/v2/%s/manifests/%s", scheme, host, repository, reference)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrFailed, err)
	}
	req.Header.Set("Accept", ociManifestAccept)

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", mapOCIError(err, fmt.Sprintf("fetching manifest %s", reference))
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, "", ErrNotFound
	default:
		return nil, "", fmt.Errorf("%w: registry returned HTTP %d fetching manifest %s", ErrFailed, resp.StatusCode, reference)
	}

	// Read one byte past the limit so an oversized response is detected
	// without being buffered in full.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOCIManifestSize+1))
	if err != nil {
		return nil, "", mapOCIError(err, fmt.Sprintf("reading manifest %s", reference))
	}
	if len(raw) > maxOCIManifestSize {
		return nil, "", fmt.Errorf("%w: OCI manifest exceeds maximum size of %d bytes", ErrFailed, maxOCIManifestSize)
	}
	if expectedSize != nil && int64(len(raw)) != *expectedSize {
		return nil, "", fmt.Errorf("%w: OCI manifest size mismatch: index declares %d bytes, response has %d", ErrFailed, *expectedSize, len(raw))
	}

	verifyDigest := expectedDigest
	if verifyDigest == "" {
		// The header is optional, but when a registry sends one it must match
		// the bytes it just served.
		verifyDigest = resp.Header.Get("Docker-Content-Digest")
	}
	if verifyDigest != "" {
		if err := verifyOCIManifestDigest(raw, verifyDigest); err != nil {
			return nil, "", err
		}
	}

	return raw, resp.Header.Get("Content-Type"), nil
}

// selectOCILayer returns the descriptor of the layer addressed by selector, or
// of the only layer when no selector is given. The descriptor is validated
// before any request is built from it.
func selectOCILayer(manifest ociManifestOrIndex, selector *types.OCILayerSelector) (ocispec.Descriptor, error) {
	layers := manifest.Layers
	if len(layers) == 0 {
		return ocispec.Descriptor{}, fmt.Errorf("%w: OCI manifest contains no layers", ErrFailed)
	}

	switch {
	case selector == nil && len(layers) > 1:
		return ocispec.Descriptor{}, fmt.Errorf("%w: OCI manifest contains %d layers; add a title, mediaType, digest, or index selector to the oci:// URL to choose one", ErrFailed, len(layers))
	case selector != nil && selector.Index != nil:
		if *selector.Index >= len(layers) {
			return ocispec.Descriptor{}, fmt.Errorf("%w: layer index %d is out of range for a manifest with %d layers", ErrFailed, *selector.Index, len(layers))
		}
		layers = layers[*selector.Index : *selector.Index+1]
	case selector != nil:
		matches := make([]int, 0, 1)
		for i, candidate := range layers {
			if ociLayerMatches(candidate, *selector) {
				matches = append(matches, i)
			}
		}
		if len(matches) != 1 {
			kind, value := selector.Kind()
			// Report positions within the manifest: an ambiguous selector is
			// best disambiguated with ?index=, which counts from the start of
			// the manifest, not from the set of matches.
			candidates := make([]int, len(layers))
			for i := range layers {
				candidates[i] = i
			}
			if len(matches) > 1 {
				candidates = matches
			}
			return ocispec.Descriptor{}, fmt.Errorf("%w: %s %q matches %d layers; candidates: %s", ErrFailed, kind, value, len(matches), describeOCILayers(layers, candidates))
		}
		layers = layers[matches[0] : matches[0]+1]
	}

	layer := layers[0]
	d, err := parseOCIDigest(layer.Digest)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("%w: invalid layer descriptor: %v", ErrFailed, err)
	}
	if layer.Size == nil {
		// The size is required by the OCI descriptor spec. Without it the
		// blob read would be unbounded and the size check skipped, so a
		// hostile registry could stream indefinitely.
		return ocispec.Descriptor{}, fmt.Errorf("%w: invalid layer descriptor: missing size", ErrFailed)
	}
	if *layer.Size < 0 {
		return ocispec.Descriptor{}, fmt.Errorf("%w: invalid layer descriptor: negative size %d", ErrFailed, *layer.Size)
	}
	return ocispec.Descriptor{
		MediaType: layer.MediaType,
		Digest:    d,
		Size:      *layer.Size,
	}, nil
}

func ociLayerMatches(layer ociDescriptor, selector types.OCILayerSelector) bool {
	switch {
	case selector.Title != nil:
		return layer.Annotations[ocispec.AnnotationTitle] == *selector.Title
	case selector.MediaType != nil:
		return layer.MediaType == *selector.MediaType
	case selector.Digest != nil:
		return layer.Digest == *selector.Digest
	}
	return false
}

func describeOCILayers(layers []ociDescriptor, indices []int) string {
	shown := indices
	if len(shown) > maxOCILayersInError {
		shown = shown[:maxOCILayersInError]
	}
	descriptions := make([]string, 0, len(shown))
	for _, i := range shown {
		title := layers[i].Annotations[ocispec.AnnotationTitle]
		if title == "" {
			title = "<untitled>"
		}
		descriptions = append(descriptions, fmt.Sprintf("%d:%s (%s)", i, title, layers[i].Digest))
	}
	if len(indices) > len(shown) {
		descriptions = append(descriptions, fmt.Sprintf("and %d more", len(indices)-len(shown)))
	}
	return strings.Join(descriptions, ", ")
}

func effectiveOCIMediaType(contentType, manifestMediaType string) string {
	// The document's own mediaType is authoritative when present: some
	// registries serve manifests with an unhelpful Content-Type.
	if manifestMediaType != "" {
		return manifestMediaType
	}
	if contentType == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])
	}
	return mt
}

func isOCIIndexMediaType(mt string) bool {
	return mt == ocispec.MediaTypeImageIndex || mt == mediaTypeDockerManifestList
}

func isOCIManifestMediaType(mt string) bool {
	return mt == ocispec.MediaTypeImageManifest || mt == mediaTypeDockerManifest
}

// selectOCIIndexManifest picks the manifest for targetOS/targetArch. Variants
// are only considered for arm64, where an empty variant and "v8" are the
// default; other architectures take the first descriptor matching the
// architecture (Ignition does not target 32-bit arm).
func selectOCIIndexManifest(manifests []ociDescriptor, targetOS, targetArch string) (ociDescriptor, error) {
	var fallback *ociDescriptor
	for i := range manifests {
		desc := &manifests[i]
		if desc.Platform == nil {
			continue
		}
		if desc.Platform.OS != targetOS || desc.Platform.Architecture != targetArch {
			continue
		}
		if targetArch == "arm64" && desc.Platform.Variant != "" && desc.Platform.Variant != "v8" {
			if fallback == nil {
				fallback = desc
			}
			continue
		}
		return *desc, nil
	}
	if fallback != nil {
		return *fallback, nil
	}
	return ociDescriptor{}, fmt.Errorf("no manifest matching platform %s/%s in OCI image index", targetOS, targetArch)
}

// platformlessIndexDescriptor returns the only descriptor that carries no
// platform metadata and points at a nested index. Platformless leaf manifests
// are still skipped.
func platformlessIndexDescriptor(manifests []ociDescriptor) (ociDescriptor, bool) {
	var found ociDescriptor
	count := 0
	for _, desc := range manifests {
		if desc.Platform != nil || !isOCIIndexMediaType(desc.MediaType) {
			continue
		}
		found = desc
		count++
	}
	return found, count == 1
}

// parseOCIDigest parses and validates an OCI digest, restricting algorithms to
// sha256 and sha512 to match the config URL grammar.
func parseOCIDigest(raw string) (digest.Digest, error) {
	d, err := digest.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid OCI digest %q: %v", raw, err)
	}
	switch d.Algorithm() {
	case digest.SHA256, digest.SHA512:
		return d, nil
	default:
		return "", fmt.Errorf("unsupported OCI digest algorithm %q", d.Algorithm())
	}
}

// verifyOCIManifestDigest checks raw against expectedDigest. Unlike a blob, a
// manifest is read into memory, so the digest is computed over the whole body.
func verifyOCIManifestDigest(raw []byte, expectedDigest string) error {
	d, err := parseOCIDigest(expectedDigest)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrFailed, err)
	}
	actual := d.Algorithm().FromBytes(raw)
	if actual != d {
		return util.ErrHashMismatch{
			Calculated: actual.Encoded(),
			Expected:   d.Encoded(),
		}
	}
	return nil
}

// sanitizedOCIError reports an error text with URL query strings removed
// while keeping the original error in the unwrap chain for classification.
type sanitizedOCIError struct {
	msg string
	err error
}

func (e *sanitizedOCIError) Error() string { return e.msg }
func (e *sanitizedOCIError) Unwrap() error { return e.err }

func sanitizeOCIErrorMessage(msg string) string {
	return ociErrorURLRegexp.ReplaceAllStringFunc(msg, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		u.RawQuery = ""
		u.ForceQuery = false
		return u.String()
	})
}

func mapOCIError(err error, action string) error {
	if errors.Is(err, errdef.ErrNotFound) {
		return ErrNotFound
	}
	if errors.Is(err, ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return ErrTimeout
	}
	if errors.Is(err, ErrFailed) {
		// Transport failures such as an untrusted certificate or a plaintext
		// response already wrap ErrFailed, but they arrive as *url.Error
		// whose text carries the full request URL, query string included.
		if msg := sanitizeOCIErrorMessage(err.Error()); msg != err.Error() {
			return &sanitizedOCIError{msg: msg, err: err}
		}
		return err
	}
	return fmt.Errorf("%w: %s: %w", ErrFailed, action, &sanitizedOCIError{
		msg: sanitizeOCIErrorMessage(err.Error()),
		err: err,
	})
}

func mapOCIVerifyError(ctx context.Context, err error, desc ocispec.Descriptor, sum hash.Hash) error {
	if errors.Is(err, content.ErrMismatchedDigest) {
		return util.ErrHashMismatch{
			Calculated: hex.EncodeToString(sum.Sum(nil)),
			Expected:   desc.Digest.Encoded(),
		}
	}
	if errors.Is(err, content.ErrTrailingData) || errors.Is(err, io.ErrUnexpectedEOF) {
		// The probe for trailing bytes also fails when the deadline expires
		// while waiting for the end of the response, which oras-go reports as
		// trailing data. That is a timeout, not an oversized blob.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return mapOCIRequestError(ctxErr)
		}
		return fmt.Errorf("%w: OCI blob size mismatch: expected %d bytes: %w", ErrFailed, desc.Size, err)
	}
	return mapOCIError(err, fmt.Sprintf("reading blob %s", desc.Digest))
}
