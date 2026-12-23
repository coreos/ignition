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

package types

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/coreos/ignition/v2/config/shared/errors"
	"github.com/coreos/ignition/v2/config/util"

	"github.com/coreos/vcontext/path"
	"github.com/coreos/vcontext/report"
)

var (
	// OCI Distribution Spec v1.1 repository name and tag grammars.
	ociRepoRegexp      = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(\/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	ociTagRegexp       = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
	ociDigestSHA256Reg = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	ociDigestSHA512Reg = regexp.MustCompile(`^sha512:[0-9a-f]{128}$`)
)

func (r OciRegistry) Key() string {
	return strings.ToLower(r.Host)
}

func (r OciRegistry) Validate(c path.ContextPath) (rpt report.Report) {
	if r.Host == "" {
		rpt.AddOnError(c.Append("host"), errors.ErrOCIRegistryHostRequired)
	} else if !isValidOCIRegistryHost(r.Host) {
		rpt.AddOnError(c.Append("host"), errors.ErrInvalidOCIRegistryHost)
	}
	if util.IsTrue(r.Insecure) {
		rpt.AddOnWarn(c.Append("insecure"), errors.ErrInsecureOCIRegistry)
	}
	return
}

func isValidOCIRegistryHost(host string) bool {
	if host == "" || strings.HasSuffix(host, ":") || strings.ContainsAny(host, " \t\r\n") {
		return false
	}
	// IPv6 literals must be bracketed. Otherwise URL parsing treats the final
	// colon-separated component as a port (e.g. 2001:db8::1 -> host 2001:db8:
	// with port 1).
	if strings.Count(host, ":") > 1 && !strings.HasPrefix(host, "[") {
		return false
	}
	u, err := url.Parse("https://" + host)
	if err != nil {
		return false
	}
	if port := u.Port(); port != "" {
		// url.Parse only checks that the port is numeric. Out-of-range ports
		// parse here but fail when connecting, which the fetcher would retry.
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	return u.Host == host && u.Hostname() != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}

// OCIReference is a parsed oci:// URL.
type OCIReference struct {
	// Host is the registry host, optionally including a port.
	Host string
	// Repository is the repository name within the registry.
	Repository string
	// Reference is the tag or digest used to resolve the manifest. It
	// defaults to "latest" when the URL specifies neither.
	Reference string
	// Digest is the digest pinned by the URL, or empty if none was given.
	Digest string
	// Layer selects one layer of a multi-layer artifact, or is nil to
	// require a single-layer artifact.
	Layer *OCILayerSelector
}

// OCILayerSelector selects one layer of a multi-layer OCI artifact. Exactly one
// field is set.
type OCILayerSelector struct {
	// Title matches the layer's org.opencontainers.image.title annotation.
	Title *string
	// MediaType matches the layer's media type.
	MediaType *string
	// Digest matches the layer's digest.
	Digest *string
	// Index selects the layer by its zero-based position.
	Index *int
}

// Kind reports which selector is set, for error messages and logs.
func (s OCILayerSelector) Kind() (kind, value string) {
	switch {
	case s.Title != nil:
		return "title", *s.Title
	case s.MediaType != nil:
		return "mediaType", *s.MediaType
	case s.Digest != nil:
		return "digest", *s.Digest
	case s.Index != nil:
		return "index", strconv.Itoa(*s.Index)
	}
	return "", ""
}

// parseOCILayerSelector parses the layer selector query parameters. No query
// parameters means no selector; otherwise exactly one of title, mediaType,
// digest, and index must be present, and any other parameter is rejected.
func parseOCILayerSelector(q url.Values) (*OCILayerSelector, error) {
	if len(q) == 0 {
		return nil, nil
	}

	selector := &OCILayerSelector{}
	set := 0
	for key, values := range q {
		if len(values) != 1 {
			return nil, errors.ErrInvalidOCILayerSelector
		}
		value := values[0]
		switch key {
		case "title":
			if value == "" {
				return nil, errors.ErrInvalidOCILayerSelector
			}
			selector.Title = util.StrToPtr(value)
		case "mediaType":
			if value == "" {
				return nil, errors.ErrInvalidOCILayerSelector
			}
			selector.MediaType = util.StrToPtr(value)
		case "digest":
			if !ociDigestSHA256Reg.MatchString(value) && !ociDigestSHA512Reg.MatchString(value) {
				return nil, errors.ErrInvalidOCILayerSelector
			}
			selector.Digest = util.StrToPtr(value)
		case "index":
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 || strconv.Itoa(n) != value {
				return nil, errors.ErrInvalidOCILayerSelector
			}
			selector.Index = util.IntToPtr(n)
		default:
			return nil, errors.ErrInvalidOCILayerSelector
		}
		set++
	}

	if set != 1 {
		return nil, errors.ErrInvalidOCILayerSelector
	}
	return selector, nil
}

// ParseOCIReference parses and validates an oci:// URL. The registry host is
// required. The reference defaults to the "latest" tag, and an optional digest
// may be pinned with or without a tag. A single layer may be selected from a
// multi-layer artifact with a title, mediaType, digest, or index query
// parameter; selectors apply to the layers of the manifest that remains after
// OCI image index resolution.
func ParseOCIReference(u *url.URL) (OCIReference, error) {
	if u.Scheme != "oci" || u.User != nil || u.Fragment != "" {
		return OCIReference{}, errors.ErrInvalidOCIReference
	}
	if !isValidOCIRegistryHost(u.Host) {
		return OCIReference{}, errors.ErrInvalidOCIReference
	}
	if !strings.HasPrefix(u.Path, "/") {
		return OCIReference{}, errors.ErrInvalidOCIReference
	}
	raw := strings.TrimPrefix(u.Path, "/")
	if raw == "" {
		return OCIReference{}, errors.ErrInvalidOCIReference
	}

	// A '+' is a literal character here, not an encoded space: media types
	// such as application/vnd.oci.image.layer.v1.tar+gzip contain one, and
	// url.ParseQuery would otherwise decode it as ' '. Use %20 for a space.
	query, err := url.ParseQuery(strings.ReplaceAll(u.RawQuery, "+", "%2B"))
	if err != nil {
		// The query is part of the reference URL; a malformed one is not a
		// layer selector problem.
		return OCIReference{}, errors.ErrInvalidOCIReference
	}
	layer, err := parseOCILayerSelector(query)
	if err != nil {
		return OCIReference{}, err
	}

	beforeAt, digest, hasDigest := strings.Cut(raw, "@")
	if hasDigest {
		if !ociDigestSHA256Reg.MatchString(digest) && !ociDigestSHA512Reg.MatchString(digest) {
			return OCIReference{}, errors.ErrInvalidOCIReference
		}
	}

	repo, tag, hasTag := strings.Cut(beforeAt, ":")
	if hasTag && !ociTagRegexp.MatchString(tag) {
		return OCIReference{}, errors.ErrInvalidOCIReference
	}
	if !ociRepoRegexp.MatchString(repo) {
		return OCIReference{}, errors.ErrInvalidOCIReference
	}

	ref := OCIReference{
		Host:       u.Host,
		Repository: repo,
		Reference:  "latest",
		Layer:      layer,
	}
	if hasTag {
		ref.Reference = tag
	}
	if hasDigest {
		ref.Reference = digest
		ref.Digest = digest
	}
	return ref, nil
}

func validateOCIURL(u *url.URL) error {
	_, err := ParseOCIReference(u)
	return err
}
