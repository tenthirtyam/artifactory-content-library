// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2026 Ryan Johnson

package artifactory_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tenthirtyam/artifactory-content-library/internal/artifactory"
	"github.com/tenthirtyam/artifactory-content-library/internal/vcsp"
)

type mockStorage struct {
	mu      sync.Mutex
	files   map[string][]byte
	dirs    map[string][]artifactory.ChildItem
	meta    map[string]*artifactory.FileMeta
	deleted []string
	uploads []string
}

func (m *mockStorage) snapshotUploads() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.uploads...)
}

func (m *mockStorage) snapshotDeleted() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.deleted...)
}

func (m *mockStorage) resetWrites() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.uploads = nil
	m.deleted = nil
}

func newMock() *mockStorage {
	return &mockStorage{
		files: map[string][]byte{},
		dirs:  map[string][]artifactory.ChildItem{},
		meta:  map[string]*artifactory.FileMeta{},
	}
}

func (m *mockStorage) FileExists(_ context.Context, p string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.files[p]
	return ok, nil
}

func (m *mockStorage) GetFileInfo(_ context.Context, p string) (*artifactory.FileMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if meta, ok := m.meta[p]; ok {
		return meta, nil
	}
	if b, ok := m.files[p]; ok {
		return &artifactory.FileMeta{Size: int64(len(b)), SHA1: "abc", MD5: "def"}, nil
	}
	return nil, nil
}

func (m *mockStorage) ListItems(_ context.Context, p string) ([]artifactory.ChildItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dirs[p], nil
}

func (m *mockStorage) Download(_ context.Context, p string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.files[p], nil
}

func (m *mockStorage) Upload(_ context.Context, p string, content []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[p] = content
	m.uploads = append(m.uploads, p)
	return nil
}

func (m *mockStorage) Delete(_ context.Context, p string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deleted = append(m.deleted, p)
	delete(m.files, p)
	return nil
}

func seedISOItem(m *mockStorage, folder, file, sha1 string) {
	m.dirs[""] = []artifactory.ChildItem{{URI: "/" + folder, Folder: true}}
	m.dirs[folder] = []artifactory.ChildItem{{URI: "/" + file, Folder: false}}
	m.meta[folder+"/"+file] = &artifactory.FileMeta{Size: 10, SHA1: sha1, MD5: "md5"}
	m.files[folder+"/"+file] = []byte("iso-data")
}

// seedISOFolder seeds a top-level folder containing one or more ISO files (and optional nested folders).
func seedISOFolder(m *mockStorage, folder string, files []string, nestedFolders []string) {
	var children []artifactory.ChildItem
	for _, file := range files {
		children = append(children, artifactory.ChildItem{URI: "/" + file, Folder: false})
		m.meta[folder+"/"+file] = &artifactory.FileMeta{Size: 10, SHA1: "sha-" + file, MD5: "md5"}
		m.files[folder+"/"+file] = []byte("iso-data-" + file)
	}
	for _, nested := range nestedFolders {
		children = append(children, artifactory.ChildItem{URI: "/" + nested, Folder: true})
	}
	m.dirs[folder] = children

	root := append([]artifactory.ChildItem{}, m.dirs[""]...)
	root = append(root, artifactory.ChildItem{URI: "/" + folder, Folder: true})
	m.dirs[""] = root
}

func itemsCollection(t *testing.T, m *mockStorage) vcsp.ItemsCollection {
	t.Helper()
	var coll vcsp.ItemsCollection
	data, ok := m.files[vcsp.ItemsFile]
	if !ok {
		t.Fatalf("expected %s; files=%v", vcsp.ItemsFile, keys(m.files))
	}
	if err := json.Unmarshal(data, &coll); err != nil {
		t.Fatalf("unmarshal items.json: %v", err)
	}
	return coll
}

func libVersion(t *testing.T, m *mockStorage) string {
	t.Helper()
	var lib vcsp.Library
	if err := json.Unmarshal(m.files[vcsp.LibFile], &lib); err != nil {
		t.Fatalf("unmarshal lib.json: %v", err)
	}
	return lib.Version
}

func TestGenerateArtifactoryNewLibrary(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")

	if err := artifactory.Generate(context.Background(), m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.files[vcsp.LibFile]; !ok {
		t.Fatal("missing lib.json")
	}
	if _, ok := m.files[vcsp.ItemsFile]; !ok {
		t.Fatal("missing items.json")
	}
}

func TestGenerateIdempotent(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	ctx := context.Background()

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	first := libVersion(t, m)
	m.resetWrites()

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	second := libVersion(t, m)
	if first != second {
		t.Fatalf("expected unchanged version; got %q then %q", first, second)
	}
	if uploads := m.snapshotUploads(); len(uploads) != 0 {
		t.Fatalf("expected no uploads on unchanged re-run; got %v", uploads)
	}
	if deleted := m.snapshotDeleted(); len(deleted) != 0 {
		t.Fatalf("expected no deletes on unchanged re-run; got %v", deleted)
	}
}

func TestGenerateContentChangeBumpsVersion(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1-old")
	ctx := context.Background()

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	before := libVersion(t, m)

	m.meta["item1/disk.iso"] = &artifactory.FileMeta{Size: 10, SHA1: "sha1-new", MD5: "md5"}
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	after := libVersion(t, m)
	if before == after {
		t.Fatalf("expected version bump; still %q", after)
	}
}

func TestGenerateOrphanISODelete(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	ctx := context.Background()

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	// Inject a legacy nested ISO orphan (folder/basename encoded as a single segment).
	var coll vcsp.ItemsCollection
	if err := json.Unmarshal(m.files[vcsp.ItemsFile], &coll); err != nil {
		t.Fatal(err)
	}
	orphanPath := "gone%2Fchild/item.json"
	m.files[orphanPath] = []byte(`{}`)
	coll.Items = append(coll.Items, vcsp.Item{
		Name:     "child",
		Type:     vcsp.TypeISO,
		Version:  "1",
		ID:       "urn:uuid:orphan",
		SelfHref: orphanPath,
	})
	data, err := artifactory.MarshalIndent(coll)
	if err != nil {
		t.Fatal(err)
	}
	m.files[vcsp.ItemsFile] = data

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	found := slices.Contains(m.deleted, orphanPath)
	if !found {
		t.Fatalf("expected delete of %s; deleted=%v", orphanPath, m.deleted)
	}
}

func TestGenerateOrphanEncodedFolderDelete(t *testing.T) {
	for _, folder := range []string{"vm one", "vm#1", "vm%1", "vm%20one"} {
		t.Run(folder, func(t *testing.T) {
			m := newMock()
			seedISOFolder(m, "keep", []string{"a.iso"}, nil)
			root := slices.Clone(m.dirs[""])
			seedISOFolder(m, folder, []string{"b.iso"}, nil)
			ctx := context.Background()
			if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
				t.Fatal(err)
			}

			m.dirs[""] = root
			if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
				t.Fatal(err)
			}
			if want := []string{folder + "/item.json"}; !slices.Equal(m.deleted, want) {
				t.Fatalf("deleted = %v, want %v", m.deleted, want)
			}
		})
	}
}

func TestGenerateOrphanKeepsCurrentItem(t *testing.T) {
	m := newMock()
	// The encoded path of the removed folder is the literal path of the remaining folder.
	seedISOFolder(m, "vm%20one", []string{"a.iso"}, nil)
	root := slices.Clone(m.dirs[""])
	seedISOFolder(m, "vm one", []string{"b.iso"}, nil)
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	m.dirs[""] = root
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	if want := []string{"vm one/item.json"}; !slices.Equal(m.deleted, want) {
		t.Fatalf("deleted = %v, want %v", m.deleted, want)
	}
}

func TestGenerateISOItemJSONAlongsideFiles(t *testing.T) {
	m := newMock()
	seedISOItem(m, "debian-iso", "debian.iso", "sha1")

	if err := artifactory.Generate(context.Background(), m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.files["debian-iso/item.json"]; !ok {
		t.Fatalf("expected debian-iso/item.json; files=%v", keys(m.files))
	}
	for p := range m.files {
		if strings.Contains(p, "%2F") {
			t.Fatalf("unexpected encoded path %q", p)
		}
	}
	var coll vcsp.ItemsCollection
	if err := json.Unmarshal(m.files[vcsp.ItemsFile], &coll); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range coll.Items {
		if it.Name == "debian-iso" && it.Type == vcsp.TypeISO && it.SelfHref == "debian-iso/item.json" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected debian-iso item; got %+v", coll.Items)
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestGenerateValidation(t *testing.T) {
	m := newMock()
	if err := artifactory.Generate(context.Background(), m, "", "", true); err == nil {
		t.Fatal("expected empty library name error")
	}
	if err := artifactory.Generate(context.Background(), m, "Lib", "../escape", true); err == nil {
		t.Fatal("expected invalid base path error")
	}
}

func TestGenerateEmptyDirectories(t *testing.T) {
	m := newMock()
	m.dirs[""] = nil
	if err := artifactory.Generate(context.Background(), m, "Empty", "", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.files[vcsp.LibFile]; ok {
		t.Fatal("should not write lib.json when no folders exist")
	}
}

func TestGenerateBasePath(t *testing.T) {
	m := newMock()
	base := "prefix"
	m.dirs[base] = []artifactory.ChildItem{{URI: "/item1", Folder: true}}
	m.dirs[base+"/item1"] = []artifactory.ChildItem{{URI: "/disk.iso", Folder: false}}
	m.meta[base+"/item1/disk.iso"] = &artifactory.FileMeta{Size: 10, SHA1: "sha1"}
	m.files[base+"/item1/disk.iso"] = []byte("iso")

	if err := artifactory.Generate(context.Background(), m, "Lib", base, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.files[base+"/"+vcsp.LibFile]; !ok {
		t.Fatal("missing prefixed lib.json")
	}
	if _, ok := m.files[vcsp.LibFile]; ok {
		t.Fatal("did not expect root lib.json")
	}
}

func TestDirToItemOVF(t *testing.T) {
	m := newMock()
	m.dirs["ovf-item"] = []artifactory.ChildItem{
		{URI: "/template.ovf", Folder: false},
		{URI: "/disk.vmdk", Folder: false},
	}
	m.meta["ovf-item/template.ovf"] = &artifactory.FileMeta{Size: 100, SHA1: "s1"}
	m.meta["ovf-item/disk.vmdk"] = &artifactory.FileMeta{Size: 200, SHA1: "s2"}
	m.files["ovf-item/template.ovf"] = []byte(`<Envelope><VirtualSystemCollection/></Envelope>`)

	items, err := artifactory.DirToItem(context.Background(), m, "ovf-item", "ovf-item", true, "urn:uuid:lib", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	it, ok := items["ovf-item"]
	if !ok {
		t.Fatalf("items=%v", items)
	}
	if it.Type != vcsp.TypeOVF {
		t.Fatalf("type %s", it.Type)
	}
	if len(it.Metadata) == 0 || !strings.Contains(it.Metadata[0].Value, `"isVappTemplate":"true"`) {
		t.Fatalf("expected vapp metadata: %+v", it.Metadata)
	}
}

func TestDirToItemSkipCert(t *testing.T) {
	m := newMock()
	m.dirs["ovf"] = []artifactory.ChildItem{
		{URI: "/a.ovf", Folder: false},
		{URI: "/a.cert", Folder: false},
	}
	m.meta["ovf/a.ovf"] = &artifactory.FileMeta{Size: 1, SHA1: "1"}
	m.meta["ovf/a.cert"] = &artifactory.FileMeta{Size: 1, SHA1: "2"}
	m.files["ovf/a.ovf"] = []byte("<Envelope></Envelope>")

	items, err := artifactory.DirToItem(context.Background(), m, "ovf", "ovf", true, "urn:uuid:x", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range items["ovf"].Files {
		if strings.HasSuffix(f.Name, ".cert") {
			t.Fatal("cert should be skipped")
		}
	}
}

func TestDirToItemISOOnly(t *testing.T) {
	m := newMock()
	m.dirs["iso-folder"] = []artifactory.ChildItem{{URI: "/ubuntu.iso", Folder: false}}
	m.meta["iso-folder/ubuntu.iso"] = &artifactory.FileMeta{Size: 5, SHA1: "", MD5: "md5etag"}

	items, err := artifactory.DirToItem(context.Background(), m, "iso-folder", "iso-folder", true, "urn:uuid:lib", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	it, ok := items["iso-folder"]
	if !ok {
		t.Fatalf("expected folder-level ISO item; got %v", items)
	}
	if it.Type != vcsp.TypeISO {
		t.Fatalf("type %s", it.Type)
	}
	if it.SelfHref != "iso-folder/item.json" {
		t.Fatalf("selfHref %q", it.SelfHref)
	}
	if len(it.Files) != 1 || it.Files[0].ETag != "md5etag" {
		t.Fatalf("expected MD5 etag fallback: %+v", it.Files)
	}
}

func TestDirToItemMultipleISOsSplit(t *testing.T) {
	m := newMock()
	m.dirs["iso-bundle"] = []artifactory.ChildItem{
		{URI: "/a.iso", Folder: false},
		{URI: "/b.iso", Folder: false},
		{URI: "/c.iso", Folder: false},
	}
	for _, name := range []string{"a.iso", "b.iso", "c.iso"} {
		m.meta["iso-bundle/"+name] = &artifactory.FileMeta{Size: 5, SHA1: "sha-" + name}
		m.files["iso-bundle/"+name] = []byte(name)
	}

	items, err := artifactory.DirToItem(context.Background(), m, "iso-bundle", "iso-bundle", true, "urn:uuid:lib", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 library items, got %d: %v", len(items), items)
	}
	for _, base := range []string{"a", "b", "c"} {
		it, ok := items["iso-bundle/"+base]
		if !ok {
			t.Fatalf("missing item iso-bundle/%s; got %v", base, items)
		}
		if it.Type != vcsp.TypeISO || it.Name != base {
			t.Fatalf("unexpected item: %+v", it)
		}
		if it.SelfHref != "iso-bundle/"+base+"/item.json" {
			t.Fatalf("selfHref %q", it.SelfHref)
		}
		if len(it.Files) != 1 || it.Files[0].Name != base+".iso" {
			t.Fatalf("expected one ISO file, got %+v", it.Files)
		}
		if len(it.Files[0].Hrefs) != 1 || it.Files[0].Hrefs[0] != "iso-bundle/"+base+".iso" {
			t.Fatalf("href %v", it.Files[0].Hrefs)
		}
	}
}

func TestDirToItemSkipsNestedFolders(t *testing.T) {
	// DirToItem itself does not recurse; nested folders under an item folder are ignored.
	m := newMock()
	m.dirs["iso"] = []artifactory.ChildItem{
		{URI: "/top.iso", Folder: false},
		{URI: "/ubuntu", Folder: true},
		{URI: "/centos", Folder: true},
	}
	m.meta["iso/top.iso"] = &artifactory.FileMeta{Size: 5, SHA1: "top"}
	m.files["iso/top.iso"] = []byte("top")
	m.dirs["iso/ubuntu"] = []artifactory.ChildItem{{URI: "/ubuntu.iso", Folder: false}}
	m.meta["iso/ubuntu/ubuntu.iso"] = &artifactory.FileMeta{Size: 5, SHA1: "ubuntu"}
	m.files["iso/ubuntu/ubuntu.iso"] = []byte("ubuntu")
	m.dirs["iso/centos"] = []artifactory.ChildItem{{URI: "/centos.iso", Folder: false}}
	m.meta["iso/centos/centos.iso"] = &artifactory.FileMeta{Size: 5, SHA1: "centos"}
	m.files["iso/centos/centos.iso"] = []byte("centos")

	items, err := artifactory.DirToItem(context.Background(), m, "iso", "iso", true, "urn:uuid:lib", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d: %v", len(items), items)
	}
	it := items["iso"]
	if len(it.Files) != 1 || it.Files[0].Name != "top.iso" {
		t.Fatalf("expected only direct top.iso; nested ISOs should be skipped: %+v", it.Files)
	}
}

func TestGenerateMultipleISOsInOneFolder(t *testing.T) {
	m := newMock()
	seedISOFolder(m, "media", []string{"installer.iso", "tools.iso", "drivers.iso"}, nil)
	ctx := context.Background()

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	coll := itemsCollection(t, m)
	if len(coll.Items) != 3 {
		t.Fatalf("expected 3 library items, got %d: %+v", len(coll.Items), coll.Items)
	}
	ids := map[string]string{}
	byName := map[string]vcsp.Item{}
	for _, it := range coll.Items {
		byName[it.Name] = it
		ids[it.Name] = it.ID
	}
	for _, name := range []string{"installer", "tools", "drivers"} {
		it, ok := byName[name]
		if !ok {
			t.Fatalf("missing item %q; got %+v", name, coll.Items)
		}
		if it.Type != vcsp.TypeISO || len(it.Files) != 1 || it.Files[0].Name != name+".iso" {
			t.Fatalf("unexpected item: %+v", it)
		}
		if it.SelfHref != "media/"+name+"/item.json" {
			t.Fatalf("selfHref %q", it.SelfHref)
		}
		if len(it.Files[0].Hrefs) != 1 || it.Files[0].Hrefs[0] != "media/"+name+".iso" {
			t.Fatalf("href %v", it.Files[0].Hrefs)
		}
		if _, ok := m.files["media/"+name+"/item.json"]; !ok {
			t.Fatalf("expected media/%s/item.json", name)
		}
	}
	if _, ok := m.files["media/item.json"]; ok {
		t.Fatal("split folder must not keep a folder-level item.json")
	}

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	for _, it := range itemsCollection(t, m).Items {
		if ids[it.Name] != it.ID {
			t.Fatalf("item %s id changed: %s -> %s", it.Name, ids[it.Name], it.ID)
		}
	}
}

func TestGenerateRootLevelISOsIgnored(t *testing.T) {
	// Loose .iso files at the library root are not content library items.
	m := newMock()
	m.dirs[""] = []artifactory.ChildItem{
		{URI: "/root-a.iso", Folder: false},
		{URI: "/root-b.iso", Folder: false},
		{URI: "/debian-iso", Folder: true},
	}
	m.meta["root-a.iso"] = &artifactory.FileMeta{Size: 5, SHA1: "a"}
	m.files["root-a.iso"] = []byte("a")
	m.meta["root-b.iso"] = &artifactory.FileMeta{Size: 5, SHA1: "b"}
	m.files["root-b.iso"] = []byte("b")
	m.dirs["debian-iso"] = []artifactory.ChildItem{{URI: "/debian.iso", Folder: false}}
	m.meta["debian-iso/debian.iso"] = &artifactory.FileMeta{Size: 5, SHA1: "d"}
	m.files["debian-iso/debian.iso"] = []byte("d")

	if err := artifactory.Generate(context.Background(), m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	coll := itemsCollection(t, m)
	if len(coll.Items) != 1 {
		t.Fatalf("expected only the folder item; root ISOs should be ignored; got %d: %+v", len(coll.Items), coll.Items)
	}
	if coll.Items[0].Name != "debian-iso" {
		t.Fatalf("expected debian-iso item, got %+v", coll.Items[0])
	}
	if _, ok := m.files["root-a.iso/item.json"]; ok {
		t.Fatal("root ISO must not produce an item.json")
	}
}

func TestGenerateNestedISOCatalog(t *testing.T) {
	// Container folders are walked; each leaf folder with an ISO becomes one item.
	m := newMock()
	m.dirs[""] = []artifactory.ChildItem{{URI: "/iso", Folder: true}}
	m.dirs["iso"] = []artifactory.ChildItem{
		{URI: "/ubuntu", Folder: true},
		{URI: "/rhel", Folder: true},
		{URI: "/debian", Folder: true},
	}
	m.dirs["iso/ubuntu"] = []artifactory.ChildItem{
		{URI: "/ubuntu-26.04", Folder: true},
		{URI: "/ubuntu-24.04", Folder: true},
	}
	m.dirs["iso/ubuntu/ubuntu-26.04"] = []artifactory.ChildItem{
		{URI: "/amd64", Folder: true},
		{URI: "/arm64", Folder: true},
	}
	m.dirs["iso/ubuntu/ubuntu-26.04/amd64"] = []artifactory.ChildItem{{URI: "/ubuntu-26.04-amd64.iso", Folder: false}}
	m.meta["iso/ubuntu/ubuntu-26.04/amd64/ubuntu-26.04-amd64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "u64"}
	m.files["iso/ubuntu/ubuntu-26.04/amd64/ubuntu-26.04-amd64.iso"] = []byte("u64")
	m.dirs["iso/ubuntu/ubuntu-26.04/arm64"] = []artifactory.ChildItem{{URI: "/ubuntu-26.04-arm64.iso", Folder: false}}
	m.meta["iso/ubuntu/ubuntu-26.04/arm64/ubuntu-26.04-arm64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "uarm"}
	m.files["iso/ubuntu/ubuntu-26.04/arm64/ubuntu-26.04-arm64.iso"] = []byte("uarm")

	m.dirs["iso/ubuntu/ubuntu-24.04"] = []artifactory.ChildItem{
		{URI: "/amd64", Folder: true},
		{URI: "/arm64", Folder: true},
	}
	m.dirs["iso/ubuntu/ubuntu-24.04/amd64"] = []artifactory.ChildItem{{URI: "/ubuntu-24.04-amd64.iso", Folder: false}}
	m.meta["iso/ubuntu/ubuntu-24.04/amd64/ubuntu-24.04-amd64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "u24a"}
	m.files["iso/ubuntu/ubuntu-24.04/amd64/ubuntu-24.04-amd64.iso"] = []byte("u24a")
	m.dirs["iso/ubuntu/ubuntu-24.04/arm64"] = []artifactory.ChildItem{{URI: "/ubuntu-24.04-arm64.iso", Folder: false}}
	m.meta["iso/ubuntu/ubuntu-24.04/arm64/ubuntu-24.04-arm64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "u24r"}
	m.files["iso/ubuntu/ubuntu-24.04/arm64/ubuntu-24.04-arm64.iso"] = []byte("u24r")

	m.dirs["iso/rhel"] = []artifactory.ChildItem{
		{URI: "/rhel-10", Folder: true},
		{URI: "/rhel-9", Folder: true},
	}
	m.dirs["iso/rhel/rhel-10"] = []artifactory.ChildItem{
		{URI: "/amd64", Folder: true},
		{URI: "/arm64", Folder: true},
	}
	m.dirs["iso/rhel/rhel-10/amd64"] = []artifactory.ChildItem{{URI: "/rhel-10-amd64.iso", Folder: false}}
	m.meta["iso/rhel/rhel-10/amd64/rhel-10-amd64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "r10a"}
	m.files["iso/rhel/rhel-10/amd64/rhel-10-amd64.iso"] = []byte("r10a")
	m.dirs["iso/rhel/rhel-10/arm64"] = []artifactory.ChildItem{{URI: "/rhel-10-arm64.iso", Folder: false}}
	m.meta["iso/rhel/rhel-10/arm64/rhel-10-arm64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "r10r"}
	m.files["iso/rhel/rhel-10/arm64/rhel-10-arm64.iso"] = []byte("r10r")

	m.dirs["iso/rhel/rhel-9"] = []artifactory.ChildItem{
		{URI: "/amd64", Folder: true},
		{URI: "/arm64", Folder: true},
	}
	m.dirs["iso/rhel/rhel-9/amd64"] = []artifactory.ChildItem{{URI: "/rhel-9-amd64.iso", Folder: false}}
	m.meta["iso/rhel/rhel-9/amd64/rhel-9-amd64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "r9a"}
	m.files["iso/rhel/rhel-9/amd64/rhel-9-amd64.iso"] = []byte("r9a")
	m.dirs["iso/rhel/rhel-9/arm64"] = []artifactory.ChildItem{{URI: "/rhel-9-arm64.iso", Folder: false}}
	m.meta["iso/rhel/rhel-9/arm64/rhel-9-arm64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "r9r"}
	m.files["iso/rhel/rhel-9/arm64/rhel-9-arm64.iso"] = []byte("r9r")

	m.dirs["iso/debian"] = []artifactory.ChildItem{
		{URI: "/debian-13", Folder: true},
		{URI: "/debian-12", Folder: true},
	}
	m.dirs["iso/debian/debian-13"] = []artifactory.ChildItem{
		{URI: "/amd64", Folder: true},
		{URI: "/arm64", Folder: true},
	}
	m.dirs["iso/debian/debian-13/amd64"] = []artifactory.ChildItem{{URI: "/debian-13-amd64.iso", Folder: false}}
	m.meta["iso/debian/debian-13/amd64/debian-13-amd64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "d13a"}
	m.files["iso/debian/debian-13/amd64/debian-13-amd64.iso"] = []byte("d13a")
	m.dirs["iso/debian/debian-13/arm64"] = []artifactory.ChildItem{{URI: "/debian-13-arm64.iso", Folder: false}}
	m.meta["iso/debian/debian-13/arm64/debian-13-arm64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "d13r"}
	m.files["iso/debian/debian-13/arm64/debian-13-arm64.iso"] = []byte("d13r")

	m.dirs["iso/debian/debian-12"] = []artifactory.ChildItem{
		{URI: "/amd64", Folder: true},
		{URI: "/arm64", Folder: true},
	}
	m.dirs["iso/debian/debian-12/amd64"] = []artifactory.ChildItem{{URI: "/debian-12-amd64.iso", Folder: false}}
	m.meta["iso/debian/debian-12/amd64/debian-12-amd64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "d12a"}
	m.files["iso/debian/debian-12/amd64/debian-12-amd64.iso"] = []byte("d12a")
	m.dirs["iso/debian/debian-12/arm64"] = []artifactory.ChildItem{{URI: "/debian-12-arm64.iso", Folder: false}}
	m.meta["iso/debian/debian-12/arm64/debian-12-arm64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "d12r"}
	m.files["iso/debian/debian-12/arm64/debian-12-arm64.iso"] = []byte("d12r")

	if err := artifactory.Generate(context.Background(), m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	coll := itemsCollection(t, m)
	wantNames := []string{
		"ubuntu-26.04-amd64",
		"ubuntu-26.04-arm64",
		"ubuntu-24.04-amd64",
		"ubuntu-24.04-arm64",
		"rhel-10-amd64",
		"rhel-10-arm64",
		"rhel-9-amd64",
		"rhel-9-arm64",
		"debian-13-amd64",
		"debian-13-arm64",
		"debian-12-amd64",
		"debian-12-arm64",
	}
	if len(coll.Items) != len(wantNames) {
		t.Fatalf("expected %d leaf ISO items, got %d: %+v", len(wantNames), len(coll.Items), coll.Items)
	}

	byName := map[string]vcsp.Item{}
	for _, it := range coll.Items {
		byName[it.Name] = it
	}
	for _, want := range wantNames {
		it, ok := byName[want]
		if !ok {
			t.Fatalf("missing item %q; got names %v", want, keysOfItems(byName))
		}
		if it.Type != vcsp.TypeISO || len(it.Files) != 1 {
			t.Fatalf("%s: %+v", want, it)
		}
	}

	if _, ok := m.files["iso/ubuntu/ubuntu-26.04/amd64/item.json"]; !ok {
		t.Fatalf("expected nested item.json; files=%v", keys(m.files))
	}
	if _, ok := m.files["iso/debian/debian-13/amd64/item.json"]; !ok {
		t.Fatalf("expected debian nested item.json; files=%v", keys(m.files))
	}
	if _, ok := m.files["iso/item.json"]; ok {
		t.Fatal("container folder iso/ must not get an item.json")
	}
}

func keysOfItems(m map[string]vcsp.Item) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestGenerateNestedISOTreeSiblingAndContainers(t *testing.T) {
	// Mix of container-only tree and flat sibling folders.
	m := newMock()
	m.dirs[""] = []artifactory.ChildItem{
		{URI: "/iso", Folder: true},
		{URI: "/ubuntu", Folder: true},
		{URI: "/centos", Folder: true},
	}

	m.dirs["iso"] = []artifactory.ChildItem{
		{URI: "/nested-a", Folder: true},
		{URI: "/nested-b", Folder: true},
	}
	m.dirs["iso/nested-a"] = []artifactory.ChildItem{{URI: "/a.iso", Folder: false}}
	m.meta["iso/nested-a/a.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "a"}
	m.files["iso/nested-a/a.iso"] = []byte("a")
	m.dirs["iso/nested-b"] = []artifactory.ChildItem{{URI: "/b.iso", Folder: false}}
	m.meta["iso/nested-b/b.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "b"}
	m.files["iso/nested-b/b.iso"] = []byte("b")

	m.dirs["ubuntu"] = []artifactory.ChildItem{{URI: "/ubuntu.iso", Folder: false}}
	m.meta["ubuntu/ubuntu.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "u"}
	m.files["ubuntu/ubuntu.iso"] = []byte("u")
	m.dirs["centos"] = []artifactory.ChildItem{{URI: "/centos.iso", Folder: false}}
	m.meta["centos/centos.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "c"}
	m.files["centos/centos.iso"] = []byte("c")

	if err := artifactory.Generate(context.Background(), m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	coll := itemsCollection(t, m)
	byName := map[string]vcsp.Item{}
	for _, it := range coll.Items {
		byName[it.Name] = it
	}

	if _, ok := byName["iso"]; ok {
		t.Fatalf("iso/ container should not be an item; got %+v", byName["iso"])
	}
	if len(coll.Items) != 4 {
		t.Fatalf("expected nested-a, nested-b, ubuntu, centos (4 items), got %d: %+v", len(coll.Items), coll.Items)
	}
	if byName["a"].Type != vcsp.TypeISO { // nested single-ISO display name from basename
		t.Fatalf("expected nested item display name a; names=%v", keysOfItems(byName))
	}
	if byName["ubuntu"].Type != vcsp.TypeISO || len(byName["ubuntu"].Files) != 1 {
		t.Fatalf("ubuntu item: %+v", byName["ubuntu"])
	}
	if byName["centos"].Type != vcsp.TypeISO || len(byName["centos"].Files) != 1 {
		t.Fatalf("centos item: %+v", byName["centos"])
	}
}

func TestGenerateManyISOsAcrossSiblingFolders(t *testing.T) {
	// A flat "one folder per ISO" layout creates one library item per folder.
	m := newMock()
	folders := []string{"iso-1", "iso-2", "iso-3", "iso-4", "iso-5"}
	var root []artifactory.ChildItem
	for _, folder := range folders {
		root = append(root, artifactory.ChildItem{URI: "/" + folder, Folder: true})
		file := folder + ".iso"
		m.dirs[folder] = []artifactory.ChildItem{{URI: "/" + file, Folder: false}}
		m.meta[folder+"/"+file] = &artifactory.FileMeta{Size: 1, SHA1: folder}
		m.files[folder+"/"+file] = []byte(folder)
	}
	m.dirs[""] = root

	if err := artifactory.Generate(context.Background(), m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	coll := itemsCollection(t, m)
	if len(coll.Items) != 5 {
		t.Fatalf("expected 5 items (one per sibling folder), got %d: %+v", len(coll.Items), coll.Items)
	}
}

func TestGenerateDuplicateDisplayName(t *testing.T) {
	// Nested ISO basename and sibling OVF folder share the same display name.
	m := newMock()
	m.dirs[""] = []artifactory.ChildItem{
		{URI: "/iso", Folder: true},
		{URI: "/rhel-10-amd64", Folder: true},
	}
	m.dirs["iso"] = []artifactory.ChildItem{{URI: "/leaf", Folder: true}}
	m.dirs["iso/leaf"] = []artifactory.ChildItem{{URI: "/rhel-10-amd64.iso", Folder: false}}
	m.meta["iso/leaf/rhel-10-amd64.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "iso"}
	m.files["iso/leaf/rhel-10-amd64.iso"] = []byte("iso")

	m.dirs["rhel-10-amd64"] = []artifactory.ChildItem{{URI: "/rhel-10-amd64.ova", Folder: false}}
	m.meta["rhel-10-amd64/rhel-10-amd64.ova"] = &artifactory.FileMeta{Size: 1, SHA1: "ova"}
	m.files["rhel-10-amd64/rhel-10-amd64.ova"] = []byte("ova")

	err := artifactory.Generate(context.Background(), m, "ArtLib", "", true)
	if err == nil {
		t.Fatal("expected duplicate display name error")
	}
	if !strings.Contains(err.Error(), "duplicate display name") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDirToItemEmptyListing(t *testing.T) {
	m := newMock()
	m.dirs["empty"] = nil
	items, err := artifactory.DirToItem(context.Background(), m, "empty", "empty", true, "urn:uuid:lib", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("expected empty map; got %v", items)
	}
}

func TestDirToItemLastModified(t *testing.T) {
	m := newMock()
	m.dirs["ovf"] = []artifactory.ChildItem{{URI: "/a.ovf", Folder: false}}
	m.meta["ovf/a.ovf"] = &artifactory.FileMeta{
		Size:         1,
		SHA1:         "s",
		LastModified: "2024-01-02T03:04:05.000-0000",
	}
	m.files["ovf/a.ovf"] = []byte("<Envelope></Envelope>")

	items, err := artifactory.DirToItem(context.Background(), m, "ovf", "ovf", true, "urn:uuid:x", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if items["ovf"].Files[0].GenerationNum == 0 {
		t.Fatal("expected generation from LastModified")
	}
}

var errStorage = errors.New("503 service unavailable")

// flakyStorage fails selected reads after the content folders have been discovered.
type flakyStorage struct {
	*mockStorage
	failList string
	failInfo string
	// failExists and failDownload fail reads of the library metadata.
	failExists   string
	failDownload string
	listed       int
}

func (f *flakyStorage) FileExists(ctx context.Context, p string) (bool, error) {
	if f.failExists != "" && p == f.failExists {
		return false, errStorage
	}
	return f.mockStorage.FileExists(ctx, p)
}

func (f *flakyStorage) Download(ctx context.Context, p string) ([]byte, error) {
	if f.failDownload != "" && p == f.failDownload {
		return nil, errStorage
	}
	return f.mockStorage.Download(ctx, p)
}

func (f *flakyStorage) ListItems(ctx context.Context, p string) ([]artifactory.ChildItem, error) {
	if f.failList != "" && p == f.failList {
		f.listed++
		if f.listed > 1 {
			return nil, errStorage
		}
	}
	return f.mockStorage.ListItems(ctx, p)
}

func (f *flakyStorage) GetFileInfo(ctx context.Context, p string) (*artifactory.FileMeta, error) {
	if f.failInfo != "" && p == f.failInfo {
		return nil, errStorage
	}
	return f.mockStorage.GetFileInfo(ctx, p)
}

func TestGenerateStorageErrorPreservesItems(t *testing.T) {
	tests := []struct {
		name  string
		flaky flakyStorage
	}{
		{name: "list items", flaky: flakyStorage{failList: "item2"}},
		{name: "get file info", flaky: flakyStorage{failInfo: "item2/b.iso"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newMock()
			seedISOFolder(m, "item1", []string{"a.iso"}, nil)
			seedISOFolder(m, "item2", []string{"b.iso"}, nil)
			ctx := context.Background()
			if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
				t.Fatal(err)
			}
			version := libVersion(t, m)

			storage := tt.flaky
			storage.mockStorage = m
			err := artifactory.Generate(ctx, &storage, "ArtLib", "", true)
			if !errors.Is(err, errStorage) {
				t.Errorf("expected storage error; got %v", err)
			}
			if _, ok := m.files["item2/item.json"]; !ok {
				t.Error("item2/item.json must not be deleted")
			}
			if got := len(itemsCollection(t, m).Items); got != 2 {
				t.Errorf("expected 2 items in items.json; got %d", got)
			}
			if got := libVersion(t, m); got != version {
				t.Errorf("lib.json version changed from %s to %s", version, got)
			}
		})
	}
}

func TestGenerateMetadataErrorPreservesLibrary(t *testing.T) {
	tests := []struct {
		name    string
		flaky   flakyStorage
		corrupt string
	}{
		{name: "lib.json exists", flaky: flakyStorage{failExists: vcsp.LibFile}},
		{name: "lib.json download", flaky: flakyStorage{failDownload: vcsp.LibFile}},
		{name: "lib.json invalid", corrupt: vcsp.LibFile},
		{name: "items.json exists", flaky: flakyStorage{failExists: vcsp.ItemsFile}},
		{name: "items.json download", flaky: flakyStorage{failDownload: vcsp.ItemsFile}},
		{name: "items.json invalid", corrupt: vcsp.ItemsFile},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newMock()
			seedISOItem(m, "item1", "disk.iso", "sha1")
			ctx := context.Background()
			if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
				t.Fatal(err)
			}
			if tt.corrupt != "" {
				m.files[tt.corrupt] = []byte("<html>unavailable</html>")
			}
			m.resetWrites()

			storage := tt.flaky
			storage.mockStorage = m
			err := artifactory.Generate(ctx, &storage, "ArtLib", "", true)
			if err == nil {
				t.Error("expected error")
			}
			if tt.corrupt == "" && !errors.Is(err, errStorage) {
				t.Errorf("expected storage error; got %v", err)
			}
			if uploads := m.snapshotUploads(); len(uploads) != 0 {
				t.Errorf("metadata must not be overwritten; uploads=%v", uploads)
			}
			if deleted := m.snapshotDeleted(); len(deleted) != 0 {
				t.Errorf("metadata must not be deleted; deleted=%v", deleted)
			}
		})
	}
}

func findChange(changes []artifactory.ItemChange, action, path string) (artifactory.ItemChange, bool) {
	for _, c := range changes {
		if c.Action == action && c.Path == path {
			return c, true
		}
	}
	return artifactory.ItemChange{}, false
}

func TestGenerateDryRunFirstCreate(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")

	result, err := artifactory.GenerateWithOptions(context.Background(), m, "ArtLib", "", artifactory.GenerateOptions{
		SkipCert: true,
		DryRun:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result == nil {
		t.Fatal("expected result")
	}
	if _, ok := findChange(result.Changes, artifactory.ChangeAdd, "item1"); !ok {
		t.Fatalf("expected add item1; got %+v", result.Changes)
	}
	if _, ok := m.files[vcsp.LibFile]; ok {
		t.Fatal("dry-run must not write lib.json")
	}
	if _, ok := m.files[vcsp.ItemsFile]; ok {
		t.Fatal("dry-run must not write items.json")
	}
	if _, ok := m.files["item1/item.json"]; ok {
		t.Fatal("dry-run must not write item.json")
	}
	if uploads := m.snapshotUploads(); len(uploads) != 0 {
		t.Fatalf("expected no uploads; got %v", uploads)
	}
}

func TestGenerateDryRunNoChange(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	version := libVersion(t, m)
	m.resetWrites()

	result, err := artifactory.GenerateWithOptions(ctx, m, "ArtLib", "", artifactory.GenerateOptions{
		SkipCert: true,
		DryRun:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Changed {
		t.Fatal("expected Changed=false")
	}
	if len(result.Changes) != 0 {
		t.Fatalf("expected no changes; got %+v", result.Changes)
	}
	if libVersion(t, m) != version {
		t.Fatalf("version changed: %s", libVersion(t, m))
	}
	if uploads := m.snapshotUploads(); len(uploads) != 0 {
		t.Fatalf("expected no uploads; got %v", uploads)
	}
	if deleted := m.snapshotDeleted(); len(deleted) != 0 {
		t.Fatalf("expected no deletes; got %v", deleted)
	}
}

func TestGenerateDryRunChecksumChange(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1-old")
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	beforeVer := libVersion(t, m)
	beforeItem := append([]byte(nil), m.files["item1/item.json"]...)
	beforeLib := append([]byte(nil), m.files[vcsp.LibFile]...)
	m.resetWrites()

	m.meta["item1/disk.iso"] = &artifactory.FileMeta{Size: 10, SHA1: "sha1-new", MD5: "md5"}
	result, err := artifactory.GenerateWithOptions(ctx, m, "ArtLib", "", artifactory.GenerateOptions{
		SkipCert: true,
		DryRun:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, ok := findChange(result.Changes, artifactory.ChangeUpdate, "item1")
	if !ok {
		t.Fatalf("expected change item1; got %+v", result.Changes)
	}
	if c.Reason != artifactory.ReasonChecksum {
		t.Fatalf("reason %q", c.Reason)
	}
	if libVersion(t, m) != beforeVer {
		t.Fatalf("dry-run bumped version to %s", libVersion(t, m))
	}
	if string(m.files["item1/item.json"]) != string(beforeItem) {
		t.Fatal("dry-run rewrote item.json")
	}
	if string(m.files[vcsp.LibFile]) != string(beforeLib) {
		t.Fatal("dry-run rewrote lib.json")
	}
	if uploads := m.snapshotUploads(); len(uploads) != 0 {
		t.Fatalf("expected no uploads; got %v", uploads)
	}
}

func TestGenerateDryRunOrphan(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	var coll vcsp.ItemsCollection
	if err := json.Unmarshal(m.files[vcsp.ItemsFile], &coll); err != nil {
		t.Fatal(err)
	}
	orphanPath := "gone%2Fchild/item.json"
	m.files[orphanPath] = []byte(`{}`)
	coll.Items = append(coll.Items, vcsp.Item{
		Name:     "child",
		Type:     vcsp.TypeISO,
		Version:  "1",
		ID:       "urn:uuid:orphan",
		SelfHref: orphanPath,
	})
	data, err := artifactory.MarshalIndent(coll)
	if err != nil {
		t.Fatal(err)
	}
	m.files[vcsp.ItemsFile] = data
	m.resetWrites()

	result, err := artifactory.GenerateWithOptions(ctx, m, "ArtLib", "", artifactory.GenerateOptions{
		SkipCert: true,
		DryRun:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := findChange(result.Changes, artifactory.ChangeRemove, "gone/child"); !ok {
		t.Fatalf("expected remove gone/child; got %+v", result.Changes)
	}
	if _, ok := m.files[orphanPath]; !ok {
		t.Fatal("dry-run must not delete orphan item.json")
	}
	if deleted := m.snapshotDeleted(); len(deleted) != 0 {
		t.Fatalf("expected no deletes; got %v", deleted)
	}
}

func TestGenerateLivePartialItemChange(t *testing.T) {
	m := newMock()
	seedISOFolder(m, "keep", []string{"keep.iso"}, nil)
	seedISOFolder(m, "touch", []string{"touch.iso"}, nil)
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	m.resetWrites()

	m.meta["touch/touch.iso"] = &artifactory.FileMeta{Size: 10, SHA1: "sha-touch-new", MD5: "md5"}
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	uploads := m.snapshotUploads()
	if !slices.Contains(uploads, "touch/item.json") {
		t.Fatalf("expected touch/item.json upload; got %v", uploads)
	}
	if slices.Contains(uploads, "keep/item.json") {
		t.Fatalf("did not expect keep/item.json re-upload; got %v", uploads)
	}
	if !slices.Contains(uploads, vcsp.LibFile) || !slices.Contains(uploads, vcsp.ItemsFile) {
		t.Fatalf("expected lib.json and items.json; got %v", uploads)
	}
}

func TestGenerateShowChangesReport(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	_, err := artifactory.GenerateWithOptions(ctx, m, "ArtLib", "", artifactory.GenerateOptions{
		SkipCert:    true,
		ShowChanges: true,
		Output:      &buf,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "Content library is already up to date.\n"; got != want {
		t.Fatalf("report = %q; want %q", got, want)
	}
}

var errUpload = errors.New("503 service unavailable")

// failingUploads rejects uploads to a single path.
type failingUploads struct {
	*mockStorage
	path string
}

func (f *failingUploads) Upload(ctx context.Context, p string, content []byte, contentType string) error {
	if p == f.path {
		return errUpload
	}
	return f.mockStorage.Upload(ctx, p, content, contentType)
}

func TestGenerateItemUploadFailure(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	ctx := context.Background()

	storage := &failingUploads{mockStorage: m, path: "item1/item.json"}
	if err := artifactory.Generate(ctx, storage, "ArtLib", "", true); !errors.Is(err, errUpload) {
		t.Fatalf("expected upload error; got %v", err)
	}
	if _, ok := m.files[vcsp.ItemsFile]; ok {
		t.Fatal("items.json must not be written when an item upload fails")
	}

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.files["item1/item.json"]; !ok {
		t.Fatal("expected item.json after a successful re-run")
	}
}

func TestGenerateRestoresMissingItemJSON(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	version := libVersion(t, m)
	delete(m.files, "item1/item.json")
	m.resetWrites()

	var buf bytes.Buffer
	opts := artifactory.GenerateOptions{SkipCert: true, DryRun: true, Output: &buf}
	result, err := artifactory.GenerateWithOptions(ctx, m, "ArtLib", "", opts)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := findChange(result.Changes, artifactory.ChangeUpdate, "item1"); !ok || c.Reason != artifactory.ReasonMissing {
		t.Fatalf("expected missing item.json change; got %+v", result.Changes)
	}
	if !strings.Contains(buf.String(), "write   item.json\n") {
		t.Fatalf("unexpected report: %q", buf.String())
	}
	if uploads := m.snapshotUploads(); len(uploads) != 0 {
		t.Fatalf("expected no uploads; got %v", uploads)
	}

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	if uploads := m.snapshotUploads(); !slices.Equal(uploads, []string{"item1/item.json"}) {
		t.Fatalf("expected only item1/item.json; got %v", uploads)
	}
	if got := libVersion(t, m); got != version {
		t.Fatalf("lib.json version changed from %s to %s", version, got)
	}
}

func TestGenerateLegacyEncodedSelfHref(t *testing.T) {
	m := newMock()
	seedISOFolder(m, "item1", []string{"a.iso"}, nil)
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	coll := itemsCollection(t, m)
	coll.Items[0].SelfHref = "%69tem1/item.json"
	data, err := json.Marshal(coll)
	if err != nil {
		t.Fatal(err)
	}
	m.files[vcsp.ItemsFile] = data
	m.files["%69tem1/item.json"] = m.files["item1/item.json"]
	delete(m.files, "item1/item.json")

	seedISOFolder(m, "item2", []string{"b.iso"}, nil)
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	for _, it := range itemsCollection(t, m).Items {
		if _, ok := m.files[it.SelfHref]; !ok {
			t.Errorf("items.json references missing %s", it.SelfHref)
		}
	}
}

func TestGenerateFileMetadataChangeKeepsVersion(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	version := libVersion(t, m)
	m.meta["item1/disk.iso"].LastModified = "2026-01-02T03:04:05.000-0000"

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	var item vcsp.Item
	if err := json.Unmarshal(m.files["item1/item.json"], &item); err != nil {
		t.Fatal(err)
	}
	listed := itemsCollection(t, m).Items[0]
	if item.Files[0].GenerationNum == 0 || item.Files[0].GenerationNum != listed.Files[0].GenerationNum {
		t.Fatalf("generationNum: item.json=%d items.json=%d", item.Files[0].GenerationNum, listed.Files[0].GenerationNum)
	}
	if got := libVersion(t, m); got != version {
		t.Fatalf("lib.json version changed from %s to %s", version, got)
	}

	m.resetWrites()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	if uploads := m.snapshotUploads(); len(uploads) != 0 {
		t.Fatalf("expected no uploads once current; got %v", uploads)
	}
}

func TestGenerateDryRunTypeMetadata(t *testing.T) {
	m := newMock()
	m.dirs[""] = []artifactory.ChildItem{{URI: "/ovf", Folder: true}}
	m.dirs["ovf"] = []artifactory.ChildItem{{URI: "/a.ovf"}}
	m.meta["ovf/a.ovf"] = &artifactory.FileMeta{Size: 1, SHA1: "sha1"}
	m.files["ovf/a.ovf"] = []byte("<Envelope></Envelope>")
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	coll := itemsCollection(t, m)
	coll.Items[0].Metadata = nil
	data, err := json.Marshal(coll)
	if err != nil {
		t.Fatal(err)
	}
	m.files[vcsp.ItemsFile] = data
	m.resetWrites()

	var buf bytes.Buffer
	opts := artifactory.GenerateOptions{SkipCert: true, DryRun: true, Output: &buf}
	if _, err := artifactory.GenerateWithOptions(ctx, m, "ArtLib", "", opts); err != nil {
		t.Fatal(err)
	}
	want := `Would update item metadata in content library "ArtLib" (lib.json unchanged)
  change  ovf (type-metadata)
  write   item.json, items.json
`
	if got := buf.String(); got != want {
		t.Fatalf("report:\n%s\nwant:\n%s", got, want)
	}

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	if uploads := m.snapshotUploads(); !slices.Equal(uploads, []string{"ovf/item.json", vcsp.ItemsFile}) {
		t.Fatalf("unexpected uploads: %v", uploads)
	}
}

func TestGenerateReportIgnoresLogLevel(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(slog.DiscardHandler))

	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	var buf bytes.Buffer
	opts := artifactory.GenerateOptions{SkipCert: true, DryRun: true, Output: &buf}
	if _, err := artifactory.GenerateWithOptions(context.Background(), m, "ArtLib", "", opts); err != nil {
		t.Fatal(err)
	}
	want := `Would create content library "ArtLib"
  add     item1
  write   lib.json, items.json
`
	if got := buf.String(); got != want {
		t.Fatalf("report:\n%s\nwant:\n%s", got, want)
	}
}

func TestGenerateDryRunNoContentFolders(t *testing.T) {
	var buf bytes.Buffer
	opts := artifactory.GenerateOptions{SkipCert: true, DryRun: true, Output: &buf}
	if _, err := artifactory.GenerateWithOptions(context.Background(), newMock(), "ArtLib", "", opts); err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "No content folders found. No JSON metadata to update.\n"; got != want {
		t.Fatalf("report = %q; want %q", got, want)
	}
}

func TestGenerateDefaultExcludesSkipSidecars(t *testing.T) {
	groups := []struct {
		name  string
		files []string
	}{
		{name: "dotfiles", files: []string{".DS_Store"}},
		{name: "part", files: []string{"ubuntu.iso.part"}},
		{name: "checksums", files: []string{"ubuntu.iso.sha256", "ubuntu.iso.sha512", "ubuntu.iso.md5"}},
		{name: "signatures", files: []string{"ubuntu.iso.asc", "ubuntu.iso.sig"}},
		{name: "json", files: []string{"ubuntu.json"}},
	}
	for _, tt := range groups {
		t.Run(tt.name, func(t *testing.T) {
			m := newMock()
			files := append([]string{"ubuntu.iso"}, tt.files...)
			seedISOFolder(m, "ubuntu", files, nil)
			if err := artifactory.Generate(context.Background(), m, "ArtLib", "", true); err != nil {
				t.Fatal(err)
			}
			coll := itemsCollection(t, m)
			if len(coll.Items) != 1 {
				t.Fatalf("expected 1 item, got %+v", coll.Items)
			}
			it := coll.Items[0]
			if len(it.Files) != 1 || it.Files[0].Name != "ubuntu.iso" {
				t.Fatalf("sidecars leaked into files[]: %+v", it.Files)
			}
		})
	}
}

func TestGenerateExcludeExtendsDefaults(t *testing.T) {
	m := newMock()
	seedISOFolder(m, "ubuntu", []string{"ubuntu.iso", "ubuntu.iso.sha256", "notes.txt"}, nil)
	ctx := context.Background()

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	it := itemsCollection(t, m).Items[0]
	names := map[string]bool{}
	for _, f := range it.Files {
		names[f.Name] = true
	}
	if names["ubuntu.iso.sha256"] {
		t.Fatal("default exclude must skip checksum files")
	}
	if !names["notes.txt"] {
		t.Fatal("notes.txt should be kept without extra exclude")
	}

	m = newMock()
	seedISOFolder(m, "ubuntu", []string{"ubuntu.iso", "ubuntu.iso.sha256", "notes.txt"}, nil)
	_, err := artifactory.GenerateWithOptions(ctx, m, "ArtLib", "", artifactory.GenerateOptions{
		SkipCert: true,
		Exclude:  []string{"*.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	it = itemsCollection(t, m).Items[0]
	if len(it.Files) != 1 || it.Files[0].Name != "ubuntu.iso" {
		t.Fatalf("expected only ubuntu.iso after exclude; got %+v", it.Files)
	}
}

func TestGenerateInvalidExcludeGlob(t *testing.T) {
	m := newMock()
	seedISOItem(m, "item1", "disk.iso", "sha1")
	_, err := artifactory.GenerateWithOptions(context.Background(), m, "ArtLib", "", artifactory.GenerateOptions{
		SkipCert: true,
		Exclude:  []string{"["},
	})
	if err == nil {
		t.Fatal("expected invalid exclude glob error")
	}
}

func TestGenerateSkippedOnlyFolderEmitsNoItem(t *testing.T) {
	m := newMock()
	m.dirs[""] = []artifactory.ChildItem{
		{URI: "/checksums", Folder: true},
		{URI: "/debian-iso", Folder: true},
	}
	m.dirs["checksums"] = []artifactory.ChildItem{
		{URI: "/ubuntu.iso.sha256", Folder: false},
		{URI: "/nested", Folder: true},
	}
	m.meta["checksums/ubuntu.iso.sha256"] = &artifactory.FileMeta{Size: 1, SHA1: "sum"}
	m.files["checksums/ubuntu.iso.sha256"] = []byte("sum")
	m.dirs["checksums/nested"] = []artifactory.ChildItem{{URI: "/nested.iso", Folder: false}}
	m.meta["checksums/nested/nested.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "n"}
	m.files["checksums/nested/nested.iso"] = []byte("n")
	m.dirs["debian-iso"] = []artifactory.ChildItem{{URI: "/debian.iso", Folder: false}}
	m.meta["debian-iso/debian.iso"] = &artifactory.FileMeta{Size: 1, SHA1: "d"}
	m.files["debian-iso/debian.iso"] = []byte("d")

	if err := artifactory.Generate(context.Background(), m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	coll := itemsCollection(t, m)
	byName := map[string]vcsp.Item{}
	for _, it := range coll.Items {
		byName[it.Name] = it
	}
	if _, ok := byName["checksums"]; ok {
		t.Fatal("folder with only skipped files must not become an item")
	}
	if _, ok := byName["nested"]; !ok {
		t.Fatalf("expected nested ISO under skipped-only folder; got %+v", coll.Items)
	}
	if _, ok := byName["debian-iso"]; !ok {
		t.Fatalf("expected debian-iso; got %+v", coll.Items)
	}
}

func TestGenerateOVFKeepsSidecarISO(t *testing.T) {
	m := newMock()
	m.dirs[""] = []artifactory.ChildItem{{URI: "/debian-ovf", Folder: true}}
	m.dirs["debian-ovf"] = []artifactory.ChildItem{
		{URI: "/debian.ovf", Folder: false},
		{URI: "/debian-disk-0.vmdk", Folder: false},
		{URI: "/debian.iso", Folder: false},
		{URI: "/tools.iso", Folder: false},
		{URI: "/debian.mf", Folder: false},
	}
	for _, name := range []string{"debian.ovf", "debian-disk-0.vmdk", "debian.iso", "tools.iso", "debian.mf"} {
		m.meta["debian-ovf/"+name] = &artifactory.FileMeta{Size: 1, SHA1: name}
		m.files["debian-ovf/"+name] = []byte(name)
	}
	m.files["debian-ovf/debian.ovf"] = []byte("<Envelope></Envelope>")

	if err := artifactory.Generate(context.Background(), m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	coll := itemsCollection(t, m)
	if len(coll.Items) != 1 {
		t.Fatalf("OVF folder must stay one item; got %+v", coll.Items)
	}
	it := coll.Items[0]
	if it.Type != vcsp.TypeOVF || it.SelfHref != "debian-ovf/item.json" {
		t.Fatalf("unexpected OVF item: %+v", it)
	}
	if len(it.Files) != 5 {
		t.Fatalf("expected OVF sidecar files kept; got %+v", it.Files)
	}
}

func TestGenerateSplitISOOrphanAndDryRun(t *testing.T) {
	m := newMock()
	seedISOFolder(m, "media", []string{"keep.iso", "drop.iso", "extra.iso"}, nil)
	ctx := context.Background()
	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.files["media/drop/item.json"]; !ok {
		t.Fatal("expected media/drop/item.json")
	}

	m.dirs["media"] = []artifactory.ChildItem{
		{URI: "/keep.iso", Folder: false},
		{URI: "/extra.iso", Folder: false},
	}
	delete(m.files, "media/drop.iso")
	delete(m.meta, "media/drop.iso")
	m.resetWrites()

	var buf bytes.Buffer
	result, err := artifactory.GenerateWithOptions(ctx, m, "ArtLib", "", artifactory.GenerateOptions{
		SkipCert: true,
		DryRun:   true,
		Output:   &buf,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := findChange(result.Changes, artifactory.ChangeRemove, "media/drop"); !ok {
		t.Fatalf("expected dry-run remove media/drop; got %+v", result.Changes)
	}
	if _, ok := m.files["media/drop/item.json"]; !ok {
		t.Fatal("dry-run must not delete split item.json")
	}

	if err := artifactory.Generate(ctx, m, "ArtLib", "", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.files["media/drop/item.json"]; ok {
		t.Fatal("expected media/drop/item.json to be deleted")
	}
	coll := itemsCollection(t, m)
	if len(coll.Items) != 2 {
		t.Fatalf("expected remaining split items; got %+v", coll.Items)
	}
	for _, it := range coll.Items {
		if it.Name == "drop" {
			t.Fatal("removed ISO item still present")
		}
	}
}
