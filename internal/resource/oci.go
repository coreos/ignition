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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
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
	mediaTypeOCIManifest        = ocispec.MediaTypeImageManifest
	mediaTypeOCIIndex           = ocispec.MediaTypeImageIndex
	mediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	ociAnnotationTitle          = ocispec.AnnotationTitle

	// maxOCIManifestSize bounds manifest and index responses read into memory.
	maxOCIManifestSize = 4 * 1024 * 1024 // 4 MiB
	// maxOCIIndexDepth bounds nested OCI image index dereferencing.
	maxOCIIndexDepth = 2
	// maxOCILayersInError bounds how many candidate layers an error lists.
	maxOCILayersInError = 8
)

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

// ociCache holds resolved manifests and bearer tokens for the lifetime of one
// Ignition process. Fetcher keeps a pointer to it so copies of the Fetcher
// (each stage receives a value copy) share the cache.
type ociCache struct {
	mu        sync.Mutex
	manifests map[string]ociManifestOrIndex
	auth      auth.Cache
}

func newOCICache() *ociCache {
	return &ociCache{
		manifests: make(map[string]ociManifestOrIndex),
		auth:      auth.NewCache(),
	}
}

func ociManifestKey(scheme string, ref types.OCIReference) string {
	return scheme + "://" + ref.Host + "/" + ref.Repository + "@" + ref.Reference
}

// UpdateOCIConfig updates the OCI registry settings on the Fetcher.
func (f *Fetcher) UpdateOCIConfig(oci types.Oci) {
	// Seed the manifest/token cache here rather than lazily in fetchFromOCI:
	// stages receive a copy of the Fetcher, so a cache created later would
	// live in the copy and be discarded between file fetches.
	if f.oci == nil {
		f.oci = newOCICache()
	}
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

	ref, err := parseOCIURL(u)
	if err != nil {
		return err
	}

	insecure := f.isOCIHostInsecure(ref.Host)
	scheme := "https"
	if insecure {
		scheme = "http"
	}

	// UpdateOCIConfig normally seeds this before stages copy the Fetcher.
	// Fetchers that were never configured (providers, tests) get a cache
	// here; like the rest of the unexported Fetcher state, that path is not
	// safe for concurrent use.
	if f.oci == nil {
		f.oci = newOCICache()
	}

	ctx := context.Background()
	if f.client.timeout != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.client.timeout)
		defer cancel()
	}

	repo := f.newOCIRepository(ref, insecure)

	manifest, err := f.cachedOCIManifest(ctx, repo, scheme, ref)
	if err != nil {
		return err
	}

	layer, layerDesc, err := selectOCILayer(manifest, ref.Layer)
	if err != nil {
		return err
	}

	rc, err := repo.Blobs().Fetch(ctx, layerDesc)
	if err != nil {
		return mapOCIError(err, fmt.Sprintf("fetching blob %s", layer.Digest))
	}
	defer func() {
		_ = rc.Close()
	}()

	vr := content.NewVerifyReader(rc, layerDesc)
	decompressErr := f.decompressCopyHashAndVerify(dest, vr, opts)

	// Drain any trailing bytes (e.g. after a gzip stream trailer or an early
	// decompression error) so the OCI blob digest and size are verified and
	// reported as the primary cause when the blob itself was corrupted.
	if _, drainErr := io.Copy(io.Discard, vr); drainErr != nil {
		return mapOCIVerifyError(drainErr, layerDesc)
	}
	if verifyErr := vr.Verify(); verifyErr != nil {
		return mapOCIVerifyError(verifyErr, layerDesc)
	}
	return decompressErr
}

func (f *Fetcher) newOCIRepository(ref types.OCIReference, insecure bool) *remote.Repository {
	authClient := &auth.Client{
		Client: &http.Client{
			Transport:     &ociRetryingTransport{client: f.client},
			CheckRedirect: ociRedirectPolicy(insecure),
		},
		Header: http.Header{
			// OCI blobs are content-addressed, so a transparently decompressed
			// response would never match the descriptor digest. Ask for the
			// bytes as stored, matching what fetchFromHTTP does for http(s).
			"Accept-Encoding": []string{"identity"},
			"User-Agent":      []string{"Ignition/" + version.Raw},
		},
		Cache: f.oci.auth,
	}

	return &remote.Repository{
		Client:           authClient,
		PlainHTTP:        insecure,
		MaxMetadataBytes: maxOCIManifestSize,
		ManifestMediaTypes: []string{
			mediaTypeOCIManifest,
			mediaTypeOCIIndex,
			mediaTypeDockerManifest,
			mediaTypeDockerManifestList,
		},
		Reference: registry.Reference{
			Registry:   ref.Host,
			Repository: ref.Repository,
		},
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
		t.client.logger.Info("%s %s: attempt #%d", req.Method, req.URL.Redacted(), attempt)
		resp, err := t.client.transport.RoundTrip(req)
		if err == nil {
			t.client.logger.Info("%s result: %s", req.Method, http.StatusText(resp.StatusCode))
			if !shouldRetryHttp(resp.StatusCode, FetchOptions{}) {
				return resp, nil
			}
			_ = resp.Body.Close()
		} else {
			t.client.logger.Info("%s error: %v", req.Method, err)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, ErrTimeout
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}

		select {
		case <-time.After(duration):
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, ErrTimeout
			}
			return nil, ctx.Err()
		}
		duration = min(duration*2, maxBackoff)
	}
}

func ociRedirectPolicy(insecure bool) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if !insecure && req.URL.Scheme != "https" {
			return fmt.Errorf("refusing insecure redirect to %s", req.URL.Scheme)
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
			}
		}
		return nil
	}
}

func (f *Fetcher) cachedOCIManifest(ctx context.Context, repo *remote.Repository, scheme string, ref types.OCIReference) (ociManifestOrIndex, error) {
	manifestKey := ociManifestKey(scheme, ref)

	f.oci.mu.Lock()
	if manifest, ok := f.oci.manifests[manifestKey]; ok {
		f.oci.mu.Unlock()
		f.Logger.Debug("using cached OCI manifest for %s", manifestKey)
		return manifest, nil
	}
	f.oci.mu.Unlock()

	manifest, err := resolveOCIManifest(ctx, repo, ref)
	if err != nil {
		return ociManifestOrIndex{}, err
	}

	f.oci.mu.Lock()
	f.oci.manifests[manifestKey] = manifest
	f.oci.mu.Unlock()
	return manifest, nil
}

func resolveOCIManifest(ctx context.Context, repo *remote.Repository, ref types.OCIReference) (ociManifestOrIndex, error) {
	currentRef := ref.Reference
	expectedDigest := ref.Digest

	for depth := 0; ; depth++ {
		desc, rc, err := repo.Manifests().FetchReference(ctx, currentRef)
		if err != nil {
			return ociManifestOrIndex{}, mapOCIError(err, fmt.Sprintf("fetching manifest %s", currentRef))
		}
		if desc.Size > maxOCIManifestSize {
			_ = rc.Close()
			return ociManifestOrIndex{}, fmt.Errorf("%w: OCI manifest exceeds maximum size of %d bytes", ErrFailed, maxOCIManifestSize)
		}
		raw, readErr := io.ReadAll(io.LimitReader(rc, maxOCIManifestSize+1))
		_ = rc.Close()
		if readErr != nil {
			return ociManifestOrIndex{}, mapOCIError(readErr, fmt.Sprintf("reading manifest %s", currentRef))
		}
		if len(raw) > maxOCIManifestSize {
			return ociManifestOrIndex{}, fmt.Errorf("%w: OCI manifest exceeds maximum size of %d bytes", ErrFailed, maxOCIManifestSize)
		}

		if expectedDigest != "" {
			if err := verifyOCIManifestDigest(raw, expectedDigest); err != nil {
				return ociManifestOrIndex{}, err
			}
		}

		var doc ociManifestOrIndex
		if err := json.Unmarshal(raw, &doc); err != nil {
			return ociManifestOrIndex{}, fmt.Errorf("%w: parsing OCI manifest: %v", ErrFailed, err)
		}

		mt := effectiveOCIMediaType(desc.MediaType, doc.MediaType)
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
			currentRef = chosen.Digest
			expectedDigest = chosen.Digest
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

// selectOCILayer returns the layer of manifest addressed by selector, or the
// only layer when no selector is given. The descriptor is validated before any
// request is built from it.
func selectOCILayer(manifest ociManifestOrIndex, selector *types.OCILayerSelector) (ociDescriptor, ocispec.Descriptor, error) {
	layers := manifest.Layers
	if len(layers) == 0 {
		return ociDescriptor{}, ocispec.Descriptor{}, fmt.Errorf("%w: OCI manifest contains no layers", ErrFailed)
	}

	switch {
	case selector == nil && len(layers) > 1:
		return ociDescriptor{}, ocispec.Descriptor{}, fmt.Errorf("%w: OCI manifest contains %d layers; add a title, mediaType, digest, or index selector to the oci:// URL to choose one", ErrFailed, len(layers))
	case selector != nil && selector.Index != nil:
		if *selector.Index >= len(layers) {
			return ociDescriptor{}, ocispec.Descriptor{}, fmt.Errorf("%w: layer index %d is out of range for a manifest with %d layers", ErrFailed, *selector.Index, len(layers))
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
			return ociDescriptor{}, ocispec.Descriptor{}, fmt.Errorf("%w: %s %q matches %d layers; candidates: %s", ErrFailed, kind, value, len(matches), describeOCILayers(layers, candidates))
		}
		layers = layers[matches[0] : matches[0]+1]
	}

	layer := layers[0]
	d, err := parseOCIDigest(layer.Digest)
	if err != nil {
		return ociDescriptor{}, ocispec.Descriptor{}, fmt.Errorf("%w: invalid layer descriptor: %v", ErrFailed, err)
	}
	if layer.Size == nil {
		// The size is required by the OCI descriptor spec. Without it the
		// blob read would be unbounded and the size check skipped, so a
		// hostile registry could stream indefinitely.
		return ociDescriptor{}, ocispec.Descriptor{}, fmt.Errorf("%w: invalid layer descriptor: missing size", ErrFailed)
	}
	if *layer.Size < 0 {
		return ociDescriptor{}, ocispec.Descriptor{}, fmt.Errorf("%w: invalid layer descriptor: negative size %d", ErrFailed, *layer.Size)
	}
	return layer, ocispec.Descriptor{
		MediaType: layer.MediaType,
		Digest:    d,
		Size:      *layer.Size,
	}, nil
}

func ociLayerMatches(layer ociDescriptor, selector types.OCILayerSelector) bool {
	switch {
	case selector.Title != nil:
		return layer.Annotations[ociAnnotationTitle] == *selector.Title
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
		title := layers[i].Annotations[ociAnnotationTitle]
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

func parseOCIURL(u url.URL) (types.OCIReference, error) {
	return types.ParseOCIReference(&u)
}

func effectiveOCIMediaType(contentType, manifestMediaType string) string {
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
	return mt == mediaTypeOCIIndex || mt == mediaTypeDockerManifestList
}

func isOCIManifestMediaType(mt string) bool {
	return mt == mediaTypeOCIManifest || mt == mediaTypeDockerManifest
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

func mapOCIError(err error, action string) error {
	if errors.Is(err, errdef.ErrNotFound) {
		return ErrNotFound
	}
	if errors.Is(err, ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return ErrTimeout
	}
	if errors.Is(err, ErrFailed) {
		return err
	}
	return fmt.Errorf("%w: %s: %w", ErrFailed, action, err)
}

func mapOCIVerifyError(err error, desc ocispec.Descriptor) error {
	if errors.Is(err, content.ErrMismatchedDigest) {
		return util.ErrHashMismatch{
			Expected: desc.Digest.Encoded(),
		}
	}
	if errors.Is(err, content.ErrTrailingData) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: OCI blob size mismatch: expected %d bytes: %w", ErrFailed, desc.Size, err)
	}
	return err
}
