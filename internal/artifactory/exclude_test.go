// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2026 Ryan Johnson

package artifactory

import "testing"

func TestSkipGenerateFileDefaults(t *testing.T) {
	skipped := []string{
		".DS_Store",
		".hidden",
		"ubuntu.iso.part",
		"ubuntu.iso.sha256",
		"SHA256SUMS.sha512",
		"ubuntu.iso.md5",
		"ubuntu.iso.asc",
		"ubuntu.iso.sig",
		"manifest.json",
		"lib.json",
		"items.json",
		"item.json",
		"Ubuntu.ISO.SHA256",
	}
	for _, name := range skipped {
		if !skipGenerateFile(name, nil) {
			t.Errorf("expected default skip for %q", name)
		}
	}
	kept := []string{
		"ubuntu.iso",
		"disk.vmdk",
		"template.ovf",
		"template.ova",
		"template.mf",
		"template.nvram",
		"readme.txt",
	}
	for _, name := range kept {
		if skipGenerateFile(name, nil) {
			t.Errorf("did not expect default skip for %q", name)
		}
	}
}

func TestSkipGenerateFileExtendsDefaults(t *testing.T) {
	if !skipGenerateFile("notes.txt", []string{"*.txt"}) {
		t.Fatal("expected extra glob to skip notes.txt")
	}
	if skipGenerateFile("ubuntu.iso", []string{"*.txt"}) {
		t.Fatal("extra glob must not skip ubuntu.iso")
	}
	if !skipGenerateFile("ubuntu.iso.sha256", []string{"*.txt"}) {
		t.Fatal("defaults must still skip checksum files when extra globs are set")
	}
}

func TestValidateExcludeGlobs(t *testing.T) {
	if err := ValidateExcludeGlobs([]string{"*.txt", "foo*"}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateExcludeGlobs([]string{"["}); err == nil {
		t.Fatal("expected invalid glob error")
	}
}
