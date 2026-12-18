// Copyright 2021 Red Hat, Inc.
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

package translate

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/coreos/ignition/v2/config/util"
	old "github.com/coreos/ignition/v2/config/v3_6/types"
	"github.com/coreos/ignition/v2/config/v3_7_experimental/types"
)

// Check that we have valid translators for the complete config struct
// hierarchy; Translate will panic if not.  We need to use a deeply non-zero
// struct to ensure translation descends into every type.
func TestTranslate(t *testing.T) {
	typ := reflect.TypeFor[old.Config]()
	config := util.NonZeroValue(typ).Interface().(old.Config)
	Translate(config)
}

// translateIgnition copies the ignition fields explicitly, because adding
// ignition.oci makes the v3_6 and v3_7 Ignition structs structurally different
// and the generic whole-struct translation no longer applies. A field that is
// not copied explicitly would be dropped silently, so check each one.
func TestTranslateIgnition(t *testing.T) {
	caSource := "https://example.com/ca.pem"
	configSource := "https://example.com/config.ign"
	proxyURL := "http://proxy.example.com:3128"
	timeout := 30
	in := old.Config{
		Ignition: old.Ignition{
			Version: "3.6.0",
			Config: old.IgnitionConfig{
				Replace: old.Resource{Source: &configSource},
			},
			Proxy: old.Proxy{
				HTTPProxy: &proxyURL,
			},
			Security: old.Security{
				TLS: old.TLS{
					CertificateAuthorities: []old.Resource{
						{Source: &caSource},
					},
				},
			},
			Timeouts: old.Timeouts{
				HTTPTotal: &timeout,
			},
		},
	}

	got := Translate(in)
	assert.Equal(t, types.MaxVersion.String(), got.Ignition.Version)
	assert.Equal(t, &configSource, got.Ignition.Config.Replace.Source)
	assert.Equal(t, &proxyURL, got.Ignition.Proxy.HTTPProxy)
	assert.Equal(t, []types.Resource{{Source: &caSource}}, got.Ignition.Security.TLS.CertificateAuthorities)
	assert.Equal(t, &timeout, got.Ignition.Timeouts.HTTPTotal)
	// ignition.oci is new in 3.7: nothing to carry over from 3.6.
	assert.Empty(t, got.Ignition.Oci.Registries)
}
