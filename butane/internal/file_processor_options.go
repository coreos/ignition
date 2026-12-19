// Copyright 2026 Red Hat, Inc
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

package main

import (
	"errors"
	"path/filepath"
	"strings"
)

// stdinToken selects the root config when it is read from standard input.
// It is never treated as a filename suffix.
const stdinToken = "-"

func parseFileProcessorOptions(processor, extensions string, processorSet, extensionsSet bool) ([]string, bool, error) {
	if !processorSet && !extensionsSet {
		return nil, false, nil
	}
	if !processorSet {
		return nil, false, errors.New("--file-processor-allowed-ext requires --file-processor")
	}
	if processor == "" {
		return nil, false, errors.New("--file-processor must specify an executable")
	}
	if !extensionsSet || strings.TrimSpace(extensions) == "" {
		return nil, false, errors.New("--file-processor requires a non-empty --file-processor-allowed-ext")
	}
	var suffixes []string
	stdin := false
	for _, extension := range strings.Split(extensions, ",") {
		extension = strings.TrimSpace(extension)
		if extension == stdinToken {
			stdin = true
			continue
		}
		extension = strings.TrimPrefix(extension, ".")
		if extension == "" {
			return nil, false, errors.New("empty extension in --file-processor-allowed-ext")
		}
		suffixes = append(suffixes, extension)
	}
	return suffixes, stdin, nil
}

func matchesExtension(path string, extensions []string) bool {
	for _, extension := range extensions {
		if extension == "*" || strings.HasSuffix(filepath.Base(path), "."+extension) {
			return true
		}
	}
	return false
}
