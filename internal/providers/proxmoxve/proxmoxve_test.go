// Copyright 2026 Red Hat, Inc.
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

package proxmoxve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coreos/ignition/v2/internal/log"
)

func TestFindDevice(t *testing.T) {
	tests := []struct {
		name   string
		labels []string
		delay  time.Duration
		want   string
		err    error
	}{
		{name: "lowercase label", labels: []string{"cidata"}, want: "cidata"},
		{name: "uppercase label", labels: []string{"CIDATA"}, want: "CIDATA"},
		{name: "both labels", labels: []string{"CIDATA", "cidata"}, want: "cidata"},
		{name: "late drive", labels: []string{"CIDATA"}, delay: 5 * time.Second, want: "CIDATA"},
		{name: "other label", labels: []string{"config-2"}, err: context.DeadlineExceeded},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Use a fake clock so that waiting for the drive takes no time.
			synctest.Test(t, func(t *testing.T) {
				logger := log.New(true)
				defer logger.Close()

				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()

				dir := t.TempDir()
				go func() {
					time.Sleep(test.delay)
					for _, label := range test.labels {
						if err := os.WriteFile(filepath.Join(dir, label), nil, 0600); err != nil {
							t.Error(err)
						}
					}
				}()
				// Drives without a delay are there before the first look.
				synctest.Wait()

				path, err := findDevice(&logger, ctx, dir)
				if !errors.Is(err, test.err) {
					t.Fatalf("expected error %v, got %v", test.err, err)
				}
				if err == nil && path != filepath.Join(dir, test.want) {
					t.Errorf("expected %s, got %s", test.want, path)
				}
			})
		})
	}
}
