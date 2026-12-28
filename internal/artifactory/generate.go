// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2026 Ryan Johnson

package artifactory

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tenthirtyam/artifactory-content-library/internal/logging"
	"github.com/tenthirtyam/artifactory-content-library/internal/security"
	"github.com/tenthirtyam/artifactory-content-library/internal/vcsp"
)

type fileEntry struct {
	itemPath string
	fileName string
}

// contentFolder is a directory that contains content files and becomes one or more library items.
type contentFolder struct {
	// relPath is relative to the library base path (SelfHref parent), e.g. "debian-iso" or
	// "iso/ubuntu/ubuntu-26.04/amd64".
	relPath string
	// absPath is the Artifactory path including the base path prefix.
	absPath string
}

// DirToItem builds item JSON structures for an Artifactory directory.
// itemRelPath is the path relative to the library base (used for SelfHref and file hrefs).
// exclude adds filename globs on top of the default non-content skips.
func DirToItem(ctx context.Context, client StorageClient, dirPath, itemRelPath string, skipCert bool, libID string, oldItem *vcsp.Item, exclude []string) (map[string]vcsp.Item, error) {
	itemsJSON := map[string]vcsp.Item{}
	vcspType := vcsp.TypeOther
	isVApp := "false"

	items, err := client.ListItems(ctx, dirPath)
	if err != nil {
		return nil, fmt.Errorf("list %q: %w", dirPath, err)
	}
	if len(items) == 0 {
		logging.Warn("No items found in Artifactory path", "path", dirPath)
		return itemsJSON, nil
	}

	var ovfFiles, isoFiles, otherFiles []fileEntry

	for _, item := range items {
		if item.Folder {
			continue
		}
		fileName := strings.TrimLeft(item.URI, "/")
		itemPath := fileName
		if dirPath != "" {
			itemPath = strings.TrimRight(dirPath, "/") + "/" + fileName
		}
		if skipGenerateFile(fileName, exclude) {
			continue
		}
		switch vcsp.TypeFromExt(fileName) {
		case vcsp.TypeOVF:
			ovfFiles = append(ovfFiles, fileEntry{itemPath, fileName})
			vcspType = vcsp.TypeOVF
		case vcsp.TypeISO:
			isoFiles = append(isoFiles, fileEntry{itemPath, fileName})
			if vcspType == vcsp.TypeOther {
				vcspType = vcsp.TypeISO
			}
		default:
			otherFiles = append(otherFiles, fileEntry{itemPath, fileName})
		}
	}

	for _, fe := range ovfFiles {
		if oldItem != nil {
			b, _ := json.Marshal(oldItem)
			if strings.Contains(string(b), "type-metadata") {
				continue
			}
		}
		content, err := client.Download(ctx, fe.itemPath)
		if err != nil {
			logging.Error("Failed to download OVF descriptor", "item_path", fe.itemPath, "error", err)
			continue
		}
		if strings.Contains(string(content), "<VirtualSystemCollection") {
			isVApp = "true"
			break
		}
	}

	if vcspType != vcsp.TypeOVF && len(isoFiles) >= 2 {
		for _, fe := range isoFiles {
			info, ok, err := fileInfoFor(ctx, client, fe, itemRelPath)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			base := strings.TrimSuffix(fe.fileName, path.Ext(fe.fileName))
			storagePath := joinArtifactoryPath(itemRelPath, base)
			item := vcsp.MakeItem(storagePath, vcsp.TypeISO, base, []vcsp.FileInfo{info}, vcsp.MakeItemOptions{
				Identifier: uuid.New().String(),
				LibraryID:  libID,
			})
			itemsJSON[storagePath] = item
		}
		return itemsJSON, nil
	}

	allFiles := append(append(ovfFiles, isoFiles...), otherFiles...)
	var filesItems []vcsp.FileInfo
	for _, fe := range allFiles {
		if vcspType == vcsp.TypeOVF && strings.HasSuffix(fe.fileName, vcsp.FileExtCert) && skipCert {
			continue
		}
		info, ok, err := fileInfoFor(ctx, client, fe, itemRelPath)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		filesItems = append(filesItems, info)
	}

	if len(filesItems) > 0 {
		id := uuid.New().String()
		if oldItem != nil && oldItem.ID != "" {
			id = oldItem.ID
		}
		displayName := itemDisplayName(itemRelPath, vcspType, isoFiles, ovfFiles)
		item := vcsp.MakeItem(itemRelPath, vcspType, displayName, filesItems, vcsp.MakeItemOptions{
			Identifier:     id,
			LibraryID:      libID,
			IsVAppTemplate: isVApp,
		})
		if vcspType == vcsp.TypeOVF && oldItem != nil && len(oldItem.Metadata) > 0 {
			item.Metadata = oldItem.Metadata
		}
		itemsJSON[itemRelPath] = item
	}
	return itemsJSON, nil
}

func fileInfoFor(ctx context.Context, client StorageClient, fe fileEntry, hrefDir string) (vcsp.FileInfo, bool, error) {
	meta, err := client.GetFileInfo(ctx, fe.itemPath)
	if err != nil {
		return vcsp.FileInfo{}, false, fmt.Errorf("get file info for %q: %w", fe.itemPath, err)
	}
	if meta == nil {
		logging.Warn("Could not get file info", "item_path", fe.itemPath)
		return vcsp.FileInfo{}, false, nil
	}
	etag := meta.SHA1
	if etag == "" {
		etag = meta.MD5
	}
	var generationNum int64
	if meta.LastModified != "" {
		if t, err := time.Parse(time.RFC3339, strings.Replace(meta.LastModified, "Z", "+00:00", 1)); err == nil {
			generationNum = t.Unix()
		} else if t, err := time.Parse("2006-01-02T15:04:05.999-0700", meta.LastModified); err == nil {
			generationNum = t.Unix()
		}
	}
	return vcsp.FileInfo{
		Name:          fe.fileName,
		Size:          meta.Size,
		ETag:          etag,
		GenerationNum: generationNum,
		Hrefs:         []string{hrefDir + "/" + fe.fileName},
	}, true, nil
}

func itemDisplayName(itemRelPath string, vcspType vcsp.Type, isoFiles, ovfFiles []fileEntry) string {
	// Flat layouts keep the folder name for stable display (e.g. debian-iso).
	if !strings.Contains(itemRelPath, "/") {
		return itemRelPath
	}
	// Nested single-ISO leaf: use the ISO basename (e.g. ubuntu-26.04-amd64).
	if vcspType == vcsp.TypeISO && len(isoFiles) == 1 && len(ovfFiles) == 0 {
		return strings.TrimSuffix(isoFiles[0].fileName, path.Ext(isoFiles[0].fileName))
	}
	if vcspType == vcsp.TypeOVF {
		return path.Base(itemRelPath)
	}
	return strings.ReplaceAll(itemRelPath, "/", "-")
}

func joinArtifactoryPath(parts ...string) string {
	var b []string
	for _, p := range parts {
		p = strings.Trim(p, "/")
		if p != "" {
			b = append(b, p)
		}
	}
	return strings.Join(b, "/")
}

// discoverContentFolders walks container folders and returns leaf folders that hold content files.
// A folder with content files is an item (nested subfolders there are not walked).
// A folder with only subfolders is a container and is recursed into.
// Files directly under the library base path are ignored.
func discoverContentFolders(ctx context.Context, client StorageClient, basePath string, exclude []string) ([]contentFolder, error) {
	var out []contentFolder

	var walk func(relPath string) error
	walk = func(relPath string) error {
		absPath := joinArtifactoryPath(basePath, relPath)
		children, err := client.ListItems(ctx, absPath)
		if err != nil {
			return err
		}

		var folders []ChildItem
		hasFiles := false
		for _, child := range children {
			name := strings.TrimLeft(child.URI, "/")
			if name == "" {
				continue
			}
			if child.Folder {
				folders = append(folders, child)
				continue
			}
			if skipGenerateFile(name, exclude) {
				continue
			}
			hasFiles = true
		}

		if hasFiles {
			if relPath == "" {
				// Loose files at the library root are ignored; still walk sibling folders.
				for _, folder := range folders {
					childRel := joinArtifactoryPath(relPath, strings.TrimLeft(folder.URI, "/"))
					if err := walk(childRel); err != nil {
						return err
					}
				}
				return nil
			}
			out = append(out, contentFolder{relPath: relPath, absPath: absPath})
			return nil
		}

		for _, folder := range folders {
			childRel := joinArtifactoryPath(relPath, strings.TrimLeft(folder.URI, "/"))
			if err := walk(childRel); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walk(""); err != nil {
		return nil, err
	}
	return out, nil
}

func unquotePath(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		if u, err := url.PathUnescape(p); err == nil {
			parts[i] = u
		}
	}
	return strings.Join(parts, "/")
}

// itemStoragePath returns the library-relative directory for an item (SelfHref parent).
func itemStoragePath(it vcsp.Item) string {
	if it.SelfHref != "" {
		href := unquotePath(it.SelfHref)
		if dir, ok := strings.CutSuffix(href, "/"+vcsp.ItemFile); ok {
			return dir
		}
		return path.Dir(href)
	}
	return it.Name
}

// orphanPaths returns the library-relative paths where an orphaned item.json may be stored.
func orphanPaths(it vcsp.Item) []string {
	if it.SelfHref == "" {
		if it.Type == vcsp.TypeISO {
			// Legacy nested ISO items stored item.json under folder/basename.
			return []string{path.Join(it.Name, vcsp.ItemFile)}
		}
		return nil
	}
	paths := []string{unquotePath(it.SelfHref)}
	if it.SelfHref != paths[0] {
		// Legacy items may be stored under the encoded path.
		paths = append(paths, it.SelfHref)
	}
	return paths
}

const (
	// ChangeAdd is a new library item.
	ChangeAdd = "add"
	// ChangeUpdate is an existing item whose files changed.
	ChangeUpdate = "change"
	// ChangeRemove is an item whose folder disappeared.
	ChangeRemove = "remove"

	// ReasonNew is reported for added items.
	ReasonNew = "new"
	// ReasonFiles is a change in the item file name set.
	ReasonFiles = "files"
	// ReasonChecksum is a checksum (ETag) change on an existing file.
	ReasonChecksum = "checksum"
	// ReasonOrphan is a removed item no longer present in storage.
	ReasonOrphan = "orphan"
	// ReasonContentVer is a missing item content version on an existing item.
	ReasonContentVer = "content-version"
	// ReasonTypeMetadata is an OVF item gaining type-metadata.
	ReasonTypeMetadata = "type-metadata"
	// ReasonMetadata is a path, name, or file detail change that does not alter the content.
	ReasonMetadata = "metadata"
	// ReasonMissing is an item.json that is not present in storage.
	ReasonMissing = "missing"
)

// GenerateOptions controls metadata generation.
type GenerateOptions struct {
	// SkipCert omits .cert files from OVF items.
	SkipCert bool
	// DryRun compares and reports without uploading or deleting metadata.
	DryRun bool
	// ShowChanges reports added, removed, and changed items.
	ShowChanges bool
	// Output receives the change report. Defaults to standard output.
	Output io.Writer
	// Exclude adds filename globs skipped in addition to the default non-content patterns.
	Exclude []string
}

// ItemChange is one add, update, or remove relative to existing library metadata.
type ItemChange struct {
	Action string // add | change | remove
	Path   string // library-relative folder
	Name   string // VCSP display name
	Reason string // checksum | files | new | orphan | ...
}

// GenerateResult summarizes what generate did or would do.
type GenerateResult struct {
	// Updating is true when lib.json already existed.
	Updating bool
	// Changed is true when an existing library needs a version bump.
	Changed bool
	// Changes lists items that were or would be added, updated, or removed.
	Changes []ItemChange
}

// readMetadata decodes a JSON metadata file into v and reports whether the file exists.
func readMetadata(ctx context.Context, client StorageClient, relPath string, v any) (bool, error) {
	ok, err := client.FileExists(ctx, relPath)
	if err != nil {
		return false, fmt.Errorf("check metadata %q: %w", relPath, err)
	}
	if !ok {
		return false, nil
	}
	content, err := client.Download(ctx, relPath)
	if err != nil {
		return false, fmt.Errorf("download metadata %q: %w", relPath, err)
	}
	if err := json.Unmarshal(content, v); err != nil {
		return false, fmt.Errorf("parse metadata %q: %w", relPath, err)
	}
	return true, nil
}

// Generate creates or updates Artifactory content library metadata.
func Generate(ctx context.Context, client StorageClient, libName, basePath string, skipCert bool) error {
	_, err := GenerateWithOptions(ctx, client, libName, basePath, GenerateOptions{SkipCert: skipCert})
	return err
}

// GenerateWithOptions creates or updates Artifactory content library metadata with dry-run
// and change-reporting options.
func GenerateWithOptions(ctx context.Context, client StorageClient, libName, basePath string, opts GenerateOptions) (*GenerateResult, error) {
	var err error
	libName, err = security.SanitizeLibraryName(libName)
	if err != nil {
		return nil, err
	}
	basePath = strings.Trim(basePath, "/")
	if strings.Contains(basePath, "..") || strings.Contains(basePath, "\x00") {
		return nil, security.NewError("base path contains invalid characters")
	}
	if err := ValidateExcludeGlobs(opts.Exclude); err != nil {
		return nil, err
	}

	if opts.DryRun {
		opts.ShowChanges = true
	}
	if opts.Output == nil {
		opts.Output = os.Stdout
	}

	logging.Audit("Starting content library generation...",
		"library_name", libName, "base_path", basePath, "skip_cert", opts.SkipCert, "dry_run", opts.DryRun)

	libJSONPath := vcsp.LibFile
	itemsJSONPath := vcsp.ItemsFile
	if basePath != "" {
		libJSONPath = basePath + "/" + vcsp.LibFile
		itemsJSONPath = basePath + "/" + vcsp.ItemsFile
	}

	libID := uuid.New().String()
	libCreate := time.Now().UTC()
	libVersion := 1
	updating := false

	// Stop if existing metadata cannot be read; otherwise the library would be recreated with new IDs.
	var oldLib vcsp.Library
	exists, err := readMetadata(ctx, client, libJSONPath, &oldLib)
	if err != nil {
		return nil, err
	}
	if exists {
		if oldLib.ID != "" {
			libID = vcsp.StripURN(oldLib.ID)
		}
		if t, err := vcsp.ParseCreated(oldLib.Created); err == nil {
			libCreate = t
		}
		if oldLib.Version != "" {
			_, _ = fmt.Sscanf(oldLib.Version, "%d", &libVersion)
			updating = true
		}
	}

	oldItems := map[string]vcsp.Item{}
	var coll vcsp.ItemsCollection
	if _, err := readMetadata(ctx, client, itemsJSONPath, &coll); err != nil {
		return nil, err
	}
	for _, it := range coll.Items {
		oldItems[itemStoragePath(it)] = it
	}

	result := &GenerateResult{Updating: updating}

	folders, err := discoverContentFolders(ctx, client, basePath, opts.Exclude)
	if err != nil {
		logging.Error("Failed to discover content folders in Artifactory path", "path", basePath, "error", err)
		return nil, err
	}
	if len(folders) == 0 {
		logging.Info("No content folders found in the specified path", "path", basePath)
		if opts.ShowChanges {
			_, _ = fmt.Fprintln(opts.Output, "No content folders found. No JSON metadata to update.")
		}
		return result, nil
	}

	logging.Info(fmt.Sprintf("Processing %d content folders...", len(folders)))

	var items []vcsp.Item
	changed := false
	updateItemsJSON := false

	for _, folder := range folders {
		var oldPtr *vcsp.Item
		if old, ok := oldItems[folder.relPath]; ok {
			oldPtr = &old
		}
		generated, err := DirToItem(ctx, client, folder.absPath, folder.relPath, opts.SkipCert, vcsp.NormalizeItemID(libID), oldPtr, opts.Exclude)
		if err != nil {
			// Stop here; skipping the folder would remove its item from the library as an orphan.
			return nil, fmt.Errorf("process directory %q: %w", folder.relPath, err)
		}
		for itemRelPath, itemJSON := range generated {
			itemJSONPath := joinArtifactoryPath(basePath, unquotePath(itemJSON.SelfHref))
			itemJSON.ContentVersion = "2"
			writeItem := false
			if _, exists := oldItems[itemRelPath]; !exists {
				writeItem = true
				result.Changes = append(result.Changes, ItemChange{
					Action: ChangeAdd,
					Path:   itemRelPath,
					Name:   itemJSON.Name,
					Reason: ReasonNew,
				})
				if updating {
					changed = true
				}
			} else if old, exists := oldItems[itemRelPath]; exists {
				fileChanged := false
				changeReason := ""
				itemJSON.ID = old.ID
				itemJSON.Created = old.Created
				itemJSON.Version = old.Version
				if old.ContentVersion != "" {
					itemJSON.ContentVersion = old.ContentVersion
				} else {
					changed = true
					writeItem = true
					changeReason = ReasonContentVer
				}
				oldStr := fmt.Sprintf("%v", old)
				newStr := fmt.Sprintf("%v", itemJSON)
				if !strings.Contains(oldStr, "type-metadata") && strings.Contains(newStr, "type-metadata") {
					updateItemsJSON = true
					writeItem = true
					if changeReason == "" {
						changeReason = ReasonTypeMetadata
					}
				}
				if !fileNamesEqual(itemJSON.Files, old.Files) {
					changed = true
					fileChanged = true
					changeReason = ReasonFiles
				}
				if !fileChanged {
					for _, f := range itemJSON.Files {
						for _, of := range old.Files {
							if f.Name == of.Name && f.ETag != of.ETag {
								changed = true
								fileChanged = true
								changeReason = ReasonChecksum
								break
							}
						}
						if fileChanged {
							break
						}
					}
				}
				if fileChanged {
					v, cv := 0, 0
					_, _ = fmt.Sscanf(itemJSON.Version, "%d", &v)
					_, _ = fmt.Sscanf(itemJSON.ContentVersion, "%d", &cv)
					itemJSON.Version = fmt.Sprintf("%d", v+1)
					itemJSON.ContentVersion = fmt.Sprintf("%d", cv+1)
					writeItem = true
				}
				if itemDetailsChanged(itemJSON, old) {
					updateItemsJSON = true
					writeItem = true
					if changeReason == "" {
						changeReason = ReasonMetadata
					}
				}
				if !writeItem {
					ok, err := client.FileExists(ctx, itemJSONPath)
					if err != nil {
						return nil, fmt.Errorf("check item metadata %q: %w", itemJSONPath, err)
					}
					if !ok {
						writeItem = true
						changeReason = ReasonMissing
					}
				}
				if writeItem {
					result.Changes = append(result.Changes, ItemChange{
						Action: ChangeUpdate,
						Path:   itemRelPath,
						Name:   itemJSON.Name,
						Reason: changeReason,
					})
				}
				delete(oldItems, itemRelPath)
			}

			if writeItem && !opts.DryRun {
				data, err := MarshalIndent(itemJSON)
				if err != nil {
					return nil, err
				}
				if err := client.Upload(ctx, itemJSONPath, data, "application/json; charset=utf-8"); err != nil {
					// items.json must not reference metadata that was not written.
					return nil, fmt.Errorf("upload item metadata %q: %w", itemJSONPath, err)
				}
			}
			items = append(items, itemJSON)
		}
	}

	seenNames := map[string]string{}
	for _, it := range items {
		if prev, ok := seenNames[it.Name]; ok {
			return nil, fmt.Errorf("duplicate display name %q for items %q and %q; vSphere requires unique item names within a library",
				it.Name, prev, itemStoragePath(it))
		}
		seenNames[it.Name] = itemStoragePath(it)
	}

	if updating && len(oldItems) > 0 {
		changed = true
		logging.Info("Removing orphaned items from content library..", "removed_count", len(oldItems))
		current := make(map[string]struct{}, len(items))
		for _, it := range items {
			current[itemStoragePath(it)+"/"+vcsp.ItemFile] = struct{}{}
		}
		for _, old := range oldItems {
			rel := itemStoragePath(old)
			result.Changes = append(result.Changes, ItemChange{
				Action: ChangeRemove,
				Path:   rel,
				Name:   old.Name,
				Reason: ReasonOrphan,
			})
			if opts.DryRun {
				continue
			}
			for _, orphaned := range orphanPaths(old) {
				if _, ok := current[orphaned]; ok {
					continue
				}
				orphaned = joinArtifactoryPath(basePath, orphaned)
				if ok, _ := client.FileExists(ctx, orphaned); ok {
					_ = client.Delete(ctx, orphaned)
				}
			}
		}
	}

	result.Changed = changed
	summaryVersion := libVersion

	if updating && !changed {
		if updateItemsJSON && !opts.DryRun {
			data, err := MarshalIndent(vcsp.MakeItems(items))
			if err != nil {
				return nil, err
			}
			if err := client.Upload(ctx, itemsJSONPath, data, "application/json; charset=utf-8"); err != nil {
				return nil, fmt.Errorf("upload items metadata %q: %w", itemsJSONPath, err)
			}
		}
		switch {
		case opts.ShowChanges:
			reportChanges(libName, updating, changed, updateItemsJSON, opts, summaryVersion, result.Changes)
		case len(result.Changes) > 0:
			logging.Info("Successfully updated item metadata.", "library_name", libName, "status", "success")
		default:
			logging.Info("Content library is already up to date.", "status", "up_to_date")
		}
		return result, nil
	}

	if opts.DryRun {
		reportChanges(libName, updating, changed, updateItemsJSON, opts, summaryVersion, result.Changes)
		return result, nil
	}

	if changed {
		libVersion++
	}

	logging.Info("Saving content library metadata...", "lib_file", libJSONPath, "items_file", itemsJSONPath)
	libData, err := MarshalIndent(vcsp.MakeLib(libName, libID, libCreate, libVersion))
	if err != nil {
		return nil, err
	}
	itemsData, err := MarshalIndent(vcsp.MakeItems(items))
	if err != nil {
		return nil, err
	}
	libOK := client.Upload(ctx, libJSONPath, libData, "application/json; charset=utf-8") == nil
	itemsOK := client.Upload(ctx, itemsJSONPath, itemsData, "application/json; charset=utf-8") == nil
	if libOK && itemsOK {
		logging.Info("Successfully created/updated content library.", "library_name", libName, "status", "success")
		if opts.ShowChanges {
			reportChanges(libName, updating, changed, updateItemsJSON, opts, summaryVersion, result.Changes)
		}
		return result, nil
	}
	return result, fmt.Errorf("failed to upload some content library metadata files")
}

// reportChanges prints the change report regardless of the log level and logs each change.
func reportChanges(libName string, updating, changed, updateItemsJSON bool, opts GenerateOptions, libVersion int, changes []ItemChange) {
	for _, line := range formatChangeSummary(libName, updating, changed, updateItemsJSON, opts.DryRun, libVersion, changes) {
		_, _ = fmt.Fprintln(opts.Output, line)
	}
	for _, c := range changes {
		logging.Info("metadata change",
			"action", c.Action, "item", c.Path, "name", c.Name, "reason", c.Reason)
	}
}

func formatChangeSummary(libName string, updating, changed, updateItemsJSON, dryRun bool, libVersion int, changes []ItemChange) []string {
	metadataOnly := updating && !changed
	if metadataOnly && len(changes) == 0 {
		if dryRun {
			return []string{"No JSON metadata would change. Content library is already up to date."}
		}
		return []string{"Content library is already up to date."}
	}

	nextVer := libVersion
	if updating && changed {
		nextVer = libVersion + 1
	}

	var lines []string
	writes := "lib.json, items.json"
	switch {
	case metadataOnly:
		verb := "Updated"
		if dryRun {
			verb = "Would update"
		}
		lines = append(lines, fmt.Sprintf("%s item metadata in content library %q (lib.json unchanged)", verb, libName))
		writes = "item.json"
		if updateItemsJSON {
			writes = "item.json, items.json"
		}
	case dryRun && updating:
		lines = append(lines, fmt.Sprintf("Would update content library %q (lib.json %d -> %d)", libName, libVersion, nextVer))
	case dryRun:
		lines = append(lines, fmt.Sprintf("Would create content library %q", libName))
	case updating:
		lines = append(lines, fmt.Sprintf("Updated content library %q (lib.json %d -> %d)", libName, libVersion, nextVer))
	default:
		lines = append(lines, fmt.Sprintf("Created content library %q", libName))
	}

	for _, c := range changes {
		label := c.Path
		if label == "" {
			label = c.Name
		}
		line := fmt.Sprintf("  %-7s %s", c.Action, label)
		if c.Action == ChangeUpdate && c.Reason != "" {
			line += " (" + c.Reason + ")"
		}
		lines = append(lines, line)
	}
	lines = append(lines, "  write   "+writes)
	return lines
}

// itemDetailsChanged reports whether an item's path, name, or file details differ from its
// existing metadata. Files are matched by name because listing order is not significant.
func itemDetailsChanged(item, old vcsp.Item) bool {
	if item.SelfHref != old.SelfHref || item.Name != old.Name {
		return true
	}
	oldFiles := make(map[string]vcsp.FileInfo, len(old.Files))
	for _, f := range old.Files {
		oldFiles[f.Name] = f
	}
	for _, f := range item.Files {
		if !reflect.DeepEqual(f, oldFiles[f.Name]) {
			return true
		}
	}
	return false
}

func fileNamesEqual(a, b []vcsp.FileInfo) bool {
	if len(a) != len(b) {
		return false
	}
	ma := map[string]struct{}{}
	for _, f := range a {
		ma[f.Name] = struct{}{}
	}
	for _, f := range b {
		if _, ok := ma[f.Name]; !ok {
			return false
		}
	}
	return true
}
