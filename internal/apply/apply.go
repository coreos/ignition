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

package apply

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/coreos/ignition/v2/internal/exec"
	"github.com/coreos/ignition/v2/internal/exec/stages"
	_ "github.com/coreos/ignition/v2/internal/exec/stages/disks"
	_ "github.com/coreos/ignition/v2/internal/exec/stages/fetch"
	_ "github.com/coreos/ignition/v2/internal/exec/stages/fetch_offline"
	_ "github.com/coreos/ignition/v2/internal/exec/stages/files"
	_ "github.com/coreos/ignition/v2/internal/exec/stages/kargs"
	_ "github.com/coreos/ignition/v2/internal/exec/stages/mount"
	_ "github.com/coreos/ignition/v2/internal/exec/stages/umount"
	"github.com/coreos/ignition/v2/internal/log"
	"github.com/coreos/ignition/v2/internal/resource"
	"github.com/coreos/ignition/v2/internal/state"
	"github.com/coreos/ignition/v2/internal/util"

	"github.com/coreos/ignition/v2/config/v3_7_experimental/types"
)

type Flags struct {
	Root              string
	IgnoreUnsupported bool
	Offline           bool
}

func inContainer() bool {
	// this is set by various container tools like systemd-nspawn, podman,
	// docker, etc...
	if val, _ := os.LookupEnv("container"); val != "" {
		return true
	}

	// check for the podman or docker container files
	paths := []string{"/run/.containerenv", "/.dockerenv"}
	for _, path := range paths {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}

	return false
}

func Run(cfg types.Config, flags Flags, logger *log.Logger) error {
	if !inContainer() {
		return errors.New("this tool is not designed to run on a host system; reprovision the machine instead")
	}

	// make absolute because our code assumes that
	var err error
	if flags.Root, err = filepath.Abs(flags.Root); err != nil {
		return err
	}

	fetcher := resource.Fetcher{
		Logger:  logger,
		Offline: flags.Offline,
	}

	state := state.State{}
	cfgFetcher := exec.ConfigFetcher{
		Logger:  logger,
		Fetcher: &fetcher,
		State:   &state,
	}

	// The config's own registry settings apply to the config.replace and
	// config.merge chain below. RenderConfig only updates them from nested
	// configs, so without this the first fetch of a chain would use the
	// default HTTPS policy even when the local config opts out. Registry
	// settings cost no I/O, so seeding them early is safe.
	//
	// The HTTP settings are applied only after rendering, from the rendered
	// config: installing the parent's CAs here would fetch them even when a
	// replacement discards them (failing an offline replacement), and would
	// leave them trusted by the stages when the rendered config declares no
	// CAs, since an empty list leaves the existing root pool in place.
	fetcher.UpdateOCIConfig(cfg.Ignition.Oci)

	finalCfg, err := cfgFetcher.RenderConfig(cfg)
	if err != nil {
		return err
	}

	// Nested rendering may have left another config's registry settings
	// behind; the stages below run with the rendered config's settings.
	fetcher.UpdateOCIConfig(finalCfg.Ignition.Oci)
	if err := fetcher.UpdateHttpTimeoutsAndCAs(finalCfg.Ignition.Timeouts, finalCfg.Ignition.Security.TLS.CertificateAuthorities, finalCfg.Ignition.Proxy); err != nil {
		return err
	}

	// verify upfront if we'll need networking but we're not allowed
	if flags.Offline {
		stage := stages.Get("fetch-offline").Create(logger, flags.Root, fetcher, &state)
		if err := stage.Run(finalCfg); err != nil {
			return err
		}
	}

	// Order in which to apply live. This is overkill since effectively only
	// `files` supports it right now, but let's be extensible. Also ensures that
	// all stages are accounted for.
	stagesOrder := []string{"fetch-offline", "fetch", "kargs", "disks", "mount", "files", "umount"}
	allStages := stages.Names()
	if len(stagesOrder) != len(allStages) {
		panic(fmt.Sprintf("%v != %v", stagesOrder, allStages))
	}

	for _, stageName := range stagesOrder {
		if !util.StrSliceContains(allStages, stageName) {
			panic(fmt.Sprintf("stage '%s' invalid", stageName))
		}
		stage := stages.Get(stageName).Create(logger, flags.Root, fetcher, &state)
		if err := stage.Apply(finalCfg, flags.IgnoreUnsupported); err != nil {
			return fmt.Errorf("running stage '%s': %w", stageName, err)
		}
	}

	return nil
}
