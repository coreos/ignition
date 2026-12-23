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
	"testing"

	"github.com/coreos/ignition/v2/config/shared/errors"
	"github.com/coreos/ignition/v2/config/util"

	"github.com/coreos/vcontext/path"
	"github.com/coreos/vcontext/report"
	"github.com/stretchr/testify/assert"
)

func TestOciRegistryValidate(t *testing.T) {
	tests := []struct {
		name     string
		in       OciRegistry
		expected report.Report
	}{
		{
			name: "valid host default insecure",
			in:   OciRegistry{Host: "ghcr.io"},
		},
		{
			name: "valid host with port and insecure false",
			in:   OciRegistry{Host: "localhost:5000", Insecure: util.BoolToPtr(false)},
		},
		{
			name: "valid bracketed ipv6 host",
			in:   OciRegistry{Host: "[2001:db8::1]"},
		},
		{
			name: "valid ipv6 host with port and insecure true",
			in:   OciRegistry{Host: "[::1]:5000", Insecure: util.BoolToPtr(true)},
			expected: func() (r report.Report) {
				r.AddOnWarn(path.New("json", "insecure"), errors.ErrInsecureOCIRegistry)
				return
			}(),
		},
		{
			name: "unbracketed ipv6 host",
			in:   OciRegistry{Host: "2001:db8::1"},
			expected: func() (r report.Report) {
				r.AddOnError(path.New("json", "host"), errors.ErrInvalidOCIRegistryHost)
				return
			}(),
		},
		{
			name: "unbracketed ipv6 host with port-like suffix",
			in:   OciRegistry{Host: "2001:db8::1:5000"},
			expected: func() (r report.Report) {
				r.AddOnError(path.New("json", "host"), errors.ErrInvalidOCIRegistryHost)
				return
			}(),
		},
		{
			name: "empty host",
			in:   OciRegistry{},
			expected: func() (r report.Report) {
				r.AddOnError(path.New("json", "host"), errors.ErrOCIRegistryHostRequired)
				return
			}(),
		},
		{
			name: "host with scheme",
			in:   OciRegistry{Host: "http://localhost:5000"},
			expected: func() (r report.Report) {
				r.AddOnError(path.New("json", "host"), errors.ErrInvalidOCIRegistryHost)
				return
			}(),
		},
		{
			name: "host with path",
			in:   OciRegistry{Host: "localhost:5000/repo"},
			expected: func() (r report.Report) {
				r.AddOnError(path.New("json", "host"), errors.ErrInvalidOCIRegistryHost)
				return
			}(),
		},
		{
			name: "host with trailing colon",
			in:   OciRegistry{Host: "localhost:"},
			expected: func() (r report.Report) {
				r.AddOnError(path.New("json", "host"), errors.ErrInvalidOCIRegistryHost)
				return
			}(),
		},
		{
			name: "host with invalid port",
			in:   OciRegistry{Host: "localhost:abc"},
			expected: func() (r report.Report) {
				r.AddOnError(path.New("json", "host"), errors.ErrInvalidOCIRegistryHost)
				return
			}(),
		},
		{
			name: "host with userinfo",
			in:   OciRegistry{Host: "user:pass@localhost:5000"},
			expected: func() (r report.Report) {
				r.AddOnError(path.New("json", "host"), errors.ErrInvalidOCIRegistryHost)
				return
			}(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.in.Validate(path.New("json"))
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestOciRegistryKey(t *testing.T) {
	r := OciRegistry{Host: "Registry.Example.COM:5000"}
	assert.Equal(t, "registry.example.com:5000", r.Key())
}

func TestParseOCIReference(t *testing.T) {
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	tests := []struct {
		name string
		in   string
		out  OCIReference
	}{
		{
			name: "defaults to latest tag",
			in:   "oci://ghcr.io/org/config",
			out:  OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: "latest"},
		},
		{
			name: "explicit tag",
			in:   "oci://ghcr.io/org/config:v1.2.3",
			out:  OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: "v1.2.3"},
		},
		{
			name: "registry with port",
			in:   "oci://localhost:5000/ns/repo:v1",
			out:  OCIReference{Host: "localhost:5000", Repository: "ns/repo", Reference: "v1"},
		},
		{
			name: "bracketed ipv6 registry with port",
			in:   "oci://[::1]:5000/ns/repo:v1",
			out:  OCIReference{Host: "[::1]:5000", Repository: "ns/repo", Reference: "v1"},
		},
		{
			name: "digest only",
			in:   "oci://ghcr.io/org/config@" + digest,
			out:  OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: digest, Digest: digest},
		},
		{
			name: "tag and digest prefers digest",
			in:   "oci://ghcr.io/org/config:v1@" + digest,
			out:  OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: digest, Digest: digest},
		},
		{
			name: "title selector",
			in:   "oci://ghcr.io/org/config:v1?title=zoxide.raw",
			out: OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: "v1",
				Layer: &OCILayerSelector{Title: util.StrToPtr("zoxide.raw")}},
		},
		{
			name: "mediaType selector",
			in:   "oci://ghcr.io/org/config:v1?mediaType=application/octet-stream",
			out: OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: "v1",
				Layer: &OCILayerSelector{MediaType: util.StrToPtr("application/octet-stream")}},
		},
		{
			name: "mediaType selector keeps a literal plus",
			in:   "oci://ghcr.io/org/config:v1?mediaType=application/vnd.oci.image.layer.v1.tar+gzip",
			out: OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: "v1",
				Layer: &OCILayerSelector{MediaType: util.StrToPtr("application/vnd.oci.image.layer.v1.tar+gzip")}},
		},
		{
			name: "mediaType selector accepts a percent-encoded plus",
			in:   "oci://ghcr.io/org/config:v1?mediaType=application/vnd.oci.image.layer.v1.tar%2Bgzip",
			out: OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: "v1",
				Layer: &OCILayerSelector{MediaType: util.StrToPtr("application/vnd.oci.image.layer.v1.tar+gzip")}},
		},
		{
			name: "title selector decodes %20 as a space",
			in:   "oci://ghcr.io/org/config:v1?title=my%20file.raw",
			out: OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: "v1",
				Layer: &OCILayerSelector{Title: util.StrToPtr("my file.raw")}},
		},
		{
			name: "digest selector",
			in:   "oci://ghcr.io/org/config:v1?digest=" + digest,
			out: OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: "v1",
				Layer: &OCILayerSelector{Digest: util.StrToPtr(digest)}},
		},
		{
			name: "index selector",
			in:   "oci://ghcr.io/org/config:v1?index=2",
			out: OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: "v1",
				Layer: &OCILayerSelector{Index: util.IntToPtr(2)}},
		},
		{
			name: "selector combines with digest pin",
			in:   "oci://ghcr.io/org/config@" + digest + "?title=zoxide.raw",
			out: OCIReference{Host: "ghcr.io", Repository: "org/config", Reference: digest, Digest: digest,
				Layer: &OCILayerSelector{Title: util.StrToPtr("zoxide.raw")}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.in)
			assert.NoError(t, err)
			got, err := ParseOCIReference(u)
			assert.NoError(t, err)
			assert.Equal(t, tc.out, got)
		})
	}
}

func TestParseOCIReferenceRejectsUnbracketedIPv6(t *testing.T) {
	for _, raw := range []string{
		"oci://2001:db8::1/repo",
		"oci://2001:db8::1:5000/repo",
	} {
		t.Run(raw, func(t *testing.T) {
			u, err := url.Parse(raw)
			if !assert.NoError(t, err) {
				t.FailNow()
			}
			_, err = ParseOCIReference(u)
			assert.ErrorIs(t, err, errors.ErrInvalidOCIReference)
		})
	}
}
