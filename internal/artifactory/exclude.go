// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2026 Ryan Johnson

package artifactory

import (
	"fmt"
	"path"
	"strings"

	"github.com/tenthirtyam/artifactory-content-library/internal/vcsp"
)

// defaultExcludeGlobs are filename patterns skipped during generate.
// Matching is case-insensitive. Generated metadata JSON is skipped separately.
var defaultExcludeGlobs = []string{
	".*",
	"*.part",
	"*.sha256",
	"*.sha512",
	"*.md5",
	"*.asc",
	"*.sig",
	"*.json",
}

// ValidateExcludeGlobs reports whether every pattern is a valid path.Match glob.
func ValidateExcludeGlobs(patterns []string) error {
	for _, pattern := range patterns {
		if _, err := path.Match(pattern, ""); err != nil {
			return fmt.Errorf("invalid exclude glob %q: %w", pattern, err)
		}
	}
	return nil
}

func excludeGlobs(extra []string) []string {
	out := make([]string, 0, len(defaultExcludeGlobs)+len(extra))
	out = append(out, defaultExcludeGlobs...)
	out = append(out, extra...)
	return out
}

// skipGenerateFile reports whether name is library metadata or matches an exclude glob.
func skipGenerateFile(name string, extra []string) bool {
	if isMetadataFile(name) {
		return true
	}
	lower := strings.ToLower(name)
	for _, pattern := range excludeGlobs(extra) {
		ok, err := path.Match(strings.ToLower(pattern), lower)
		if err != nil {
			continue
		}
		if ok {
			return true
		}
	}
	return false
}

func isMetadataFile(name string) bool {
	return name == vcsp.LibFile || name == vcsp.ItemsFile || name == vcsp.ItemFile
}
