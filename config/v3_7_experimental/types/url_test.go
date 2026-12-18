// Copyright 2020 Red Hat, Inc.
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
	"testing"

	"github.com/coreos/ignition/v2/config/shared/errors"
	"github.com/coreos/ignition/v2/config/util"
)

func TestURLValidate(t *testing.T) {
	tests := []struct {
		in  *string
		out error
	}{
		{
			nil,
			nil,
		},
		{
			util.StrToPtr(""),
			nil,
		},
		{
			util.StrToPtr("http://example.com"),
			nil,
		},
		{
			util.StrToPtr("https://example.com"),
			nil,
		},
		{
			util.StrToPtr("tftp://example.com:69/foobar.txt"),
			nil,
		},
		{
			util.StrToPtr("data:,example%20file%0A"),
			nil,
		},
		{
			util.StrToPtr("bad://"),
			errors.ErrInvalidScheme,
		},
		{
			util.StrToPtr("s3://bucket/key"),
			nil,
		},
		{
			util.StrToPtr("s3://bucket/key?versionId="),
			errors.ErrInvalidS3ObjectVersionId,
		},
		{
			util.StrToPtr("s3://bucket/key?versionId=aVersionHash"),
			nil,
		},
		{
			util.StrToPtr("Arn:"),
			errors.ErrInvalidS3ARN,
		},
		{
			util.StrToPtr("arn:aws:iam:us-west-2:123456789012:resource"),
			errors.ErrInvalidS3ARN,
		},
		{
			util.StrToPtr("arn:aws:s3:::bucket-name-but-no-key"),
			errors.ErrInvalidS3ARN,
		},
		{
			util.StrToPtr("arn:aws:s3:us-west-2:123456789012:accesspoint"),
			errors.ErrInvalidS3ARN,
		},
		{
			util.StrToPtr("arn:aws:s3:us-west-2:123456789012:accesspoint/"),
			errors.ErrInvalidS3ARN,
		},
		{
			util.StrToPtr("arn:aws:s3:us-west-2:123456789012:accesspoint/accesspoint-name-but-no-bucket"),
			errors.ErrInvalidS3ARN,
		},
		{
			util.StrToPtr("arn:aws:s3:us-west-2:123456789012:bucket-name/object-key"),
			nil,
		},
		{
			util.StrToPtr("arn:aws:s3:us-west-2:123456789012:bucket-name/object-key?versionId=aVersionHash"),
			nil,
		},
		{
			util.StrToPtr("arn:aws:s3:us-west-2:123456789012:accesspoint/accesspoint-name/object"),
			nil,
		},
		{
			util.StrToPtr("arn:aws:s3:us-west-2:123456789012:accesspoint/accesspoint-name/some/nested/object"),
			nil,
		},
		{
			util.StrToPtr("arn:aws:s3:us-west-2:123456789012:accesspoint/accesspoint-name/object?versionId=aVersionHash"),
			nil,
		},
		{
			util.StrToPtr("arn:aws:s3:::bucket-name/object-key"),
			nil,
		},
		{
			util.StrToPtr("arn:aws:s3:::bucket-name/some/nested/object"),
			nil,
		},
		{
			util.StrToPtr("arn:aws:s3:::bucket-name/object-key?versionId=aVersionHash"),
			nil,
		},
		{
			util.StrToPtr("gs://bucket/object"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1.2.3"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?title=zoxide.raw"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?mediaType=application/octet-stream"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?digest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?index=0"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?title=a&mediaType=b"),
			errors.ErrInvalidOCILayerSelector,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?title="),
			errors.ErrInvalidOCILayerSelector,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?index=-1"),
			errors.ErrInvalidOCILayerSelector,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?index=007"),
			errors.ErrInvalidOCILayerSelector,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?digest=sha256:short"),
			errors.ErrInvalidOCILayerSelector,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?bogus=1"),
			errors.ErrInvalidOCILayerSelector,
		},
		{
			util.StrToPtr("oci://localhost:5000/ns/sub-ns/my_artifact.1:latest"),
			nil,
		},
		{
			util.StrToPtr("oci://[::1]:5000/repo:v1"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
			nil,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config@sha512:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"),
			nil,
		},
		{
			util.StrToPtr("oci://"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io/"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci:///org/config:v1"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://user:pass@ghcr.io/org/config:v1"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io/Org/Config:v1"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:.badtag"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config@sha256:short"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config@md5:0123456789abcdef0123456789abcdef"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1?foo=bar"),
			errors.ErrInvalidOCILayerSelector,
		},
		{
			// A malformed query string is a bad reference, not a bad selector.
			util.StrToPtr("oci://ghcr.io/org/config:v1?title=%zz"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io/org/config:v1#frag"),
			errors.ErrInvalidOCIReference,
		},
		{
			// A repository path may not traverse.
			util.StrToPtr("oci://ghcr.io/org/../secret:v1"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io/../../etc/passwd"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io:/org/config:v1"),
			errors.ErrInvalidOCIReference,
		},
		{
			// A port outside 1-65535 parses but cannot be connected to.
			util.StrToPtr("oci://ghcr.io:65536/org/config:v1"),
			errors.ErrInvalidOCIReference,
		},
		{
			util.StrToPtr("oci://ghcr.io:0/org/config:v1"),
			errors.ErrInvalidOCIReference,
		},
		{
			// A selector may not be repeated.
			util.StrToPtr("oci://ghcr.io/org/config:v1?title=a&title=b"),
			errors.ErrInvalidOCILayerSelector,
		},
	}

	for i, test := range tests {
		err := validateURLNilOK(test.in)
		if test.out != err {
			t.Errorf("#%d: bad error: want %v, got %v", i, test.out, err)
		}
	}
}
