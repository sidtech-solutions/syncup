package gobridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/syncthing/syncthing/lib/config"
	"github.com/syncthing/syncthing/lib/fs"
	"github.com/syncthing/syncthing/lib/versioner"
)

// mockSAFBridge is an in-memory implementation of SAFBridge for testing.
type mockSAFBridge struct {
	files map[string]mockFile // key: "treeURI\nrelPath"
	// noMove makes Rename fail when the parent directory changes, like a
	// document provider without move support.
	noMove bool
	// moves records every successful Rename as "old -> new".
	moves []string
}

type mockFile struct {
	name      string
	size      int64
	modTimeMs int64
	isDir     bool
	data      []byte
	// backing is the real file an fd was handed out for, so that writes
	// made through the fd can be read back. Empty until first opened.
	backing string
}

func newMockBridge() *mockSAFBridge {
	return &mockSAFBridge{files: make(map[string]mockFile)}
}

func (m *mockSAFBridge) key(treeURI, relPath string) string {
	return treeURI + "\n" + relPath
}

// resolveTree mimics how Android reads a tree URI
// (DocumentsContract.getTreeDocumentId): the path must start with
// "tree/<document id>", anything else is rejected as "Invalid URI", and
// anything after the document ID is ignored.
func (m *mockSAFBridge) resolveTree(treeURI string) (string, error) {
	u, err := url.Parse(treeURI)
	if err != nil {
		return "", fmt.Errorf("Invalid URI: %s", treeURI)
	}
	segs := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if u.Scheme != "content" || u.Host == "" || len(segs) < 2 || segs[0] != "tree" {
		return "", fmt.Errorf("Invalid URI: %s", treeURI)
	}
	return "content://" + u.Host + "/tree/" + segs[1], nil
}

func (m *mockSAFBridge) addFile(treeURI, relPath string, data []byte, modMs int64) {
	m.files[m.key(treeURI, relPath)] = mockFile{
		name:      filepath.Base(relPath),
		size:      int64(len(data)),
		modTimeMs: modMs,
		isDir:     false,
		data:      data,
	}
}

func (m *mockSAFBridge) addDir(treeURI, relPath string) {
	name := filepath.Base(relPath)
	if relPath == "" {
		name = "."
	}
	m.files[m.key(treeURI, relPath)] = mockFile{
		name:      name,
		modTimeMs: 1000,
		isDir:     true,
	}
}

func (m *mockSAFBridge) StatJSON(treeURI, relativePath string) (string, error) {
	treeURI, err := m.resolveTree(treeURI)
	if err != nil {
		return "", err
	}
	f, ok := m.files[m.key(treeURI, relativePath)]
	if !ok {
		return `{"exists":false}`, nil
	}
	b, _ := json.Marshal(map[string]interface{}{
		"name":      f.name,
		"size":      f.size,
		"modTimeMs": f.modTimeMs,
		"isDir":     f.isDir,
		"exists":    true,
	})
	return string(b), nil
}

func (m *mockSAFBridge) ListChildrenJSON(treeURI, relativePath string) (string, error) {
	treeURI, err := m.resolveTree(treeURI)
	if err != nil {
		return "", err
	}
	prefix := relativePath
	if prefix != "" {
		prefix += "/"
	}
	var entries []map[string]interface{}
	for k, f := range m.files {
		parts := strings.SplitN(k, "\n", 2)
		if parts[0] != treeURI {
			continue
		}
		relPath := parts[1]
		if relPath == relativePath {
			continue // skip self
		}
		if !strings.HasPrefix(relPath, prefix) {
			continue
		}
		// only immediate children
		rest := relPath[len(prefix):]
		if strings.Contains(rest, "/") {
			continue
		}
		entries = append(entries, map[string]interface{}{
			"name":      f.name,
			"size":      f.size,
			"modTimeMs": f.modTimeMs,
			"isDir":     f.isDir,
		})
	}
	b, _ := json.Marshal(entries)
	return string(b), nil
}

func (m *mockSAFBridge) OpenFd(treeURI, relativePath, mode string) (int, error) {
	treeURI, err := m.resolveTree(treeURI)
	if err != nil {
		return 0, err
	}
	f, ok := m.files[m.key(treeURI, relativePath)]
	if !ok {
		return 0, fmt.Errorf("not found: %s", relativePath)
	}

	// Back the document with a real file, so the fd behaves like one and
	// whatever is written through it can be read back by content().
	if f.backing == "" {
		tmp, err := os.CreateTemp("", "saf-test-*")
		if err != nil {
			return 0, err
		}
		_, werr := tmp.Write(f.data)
		tmp.Close()
		if werr != nil {
			return 0, werr
		}
		f.backing = tmp.Name()
		m.files[m.key(treeURI, relativePath)] = f
	}
	flags := os.O_RDONLY
	switch mode {
	case "w":
		flags = os.O_WRONLY
	case "rw":
		flags = os.O_RDWR
	case "wt":
		flags = os.O_RDWR | os.O_TRUNC
	}
	osFile, err := os.OpenFile(f.backing, flags, 0o600)
	if err != nil {
		return 0, err
	}
	// Hand the caller its own descriptor; it closes it via safFile.
	fd, err := syscall.Dup(int(osFile.Fd()))
	osFile.Close()
	if err != nil {
		return 0, err
	}
	return fd, nil
}

// content returns a document's current bytes, including anything written
// through a descriptor from OpenFd.
func (m *mockSAFBridge) content(treeURI, relPath string) []byte {
	f := m.files[m.key(treeURI, relPath)]
	if f.backing == "" {
		return f.data
	}
	b, _ := os.ReadFile(f.backing)
	return b
}

func (m *mockSAFBridge) CreateFile(treeURI, parentRelPath, name, mimeType string) (string, error) {
	treeURI, err := m.resolveTree(treeURI)
	if err != nil {
		return "", err
	}
	relPath := name
	if parentRelPath != "" {
		relPath = parentRelPath + "/" + name
	}
	m.files[m.key(treeURI, relPath)] = mockFile{
		name:      name,
		modTimeMs: time.Now().UnixMilli(),
		isDir:     false,
	}
	return relPath, nil
}

func (m *mockSAFBridge) CreateDir(treeURI, parentRelPath, name string) (string, error) {
	treeURI, err := m.resolveTree(treeURI)
	if err != nil {
		return "", err
	}
	relPath := name
	if parentRelPath != "" {
		relPath = parentRelPath + "/" + name
	}
	m.files[m.key(treeURI, relPath)] = mockFile{
		name:      name,
		modTimeMs: time.Now().UnixMilli(),
		isDir:     true,
	}
	return relPath, nil
}

func (m *mockSAFBridge) Delete(treeURI, relativePath string) error {
	treeURI, err := m.resolveTree(treeURI)
	if err != nil {
		return err
	}
	key := m.key(treeURI, relativePath)
	if _, ok := m.files[key]; !ok {
		return fmt.Errorf("not found: %s", relativePath)
	}
	delete(m.files, key)
	// delete children
	prefix := m.key(treeURI, relativePath+"/")
	for k := range m.files {
		if strings.HasPrefix(k, prefix) {
			delete(m.files, k)
		}
	}
	return nil
}

func (m *mockSAFBridge) Rename(treeURI, oldRelPath, newRelPath string) error {
	treeURI, err := m.resolveTree(treeURI)
	if err != nil {
		return err
	}
	oldKey := m.key(treeURI, oldRelPath)
	f, ok := m.files[oldKey]
	if !ok {
		return fmt.Errorf("not found: %s", oldRelPath)
	}
	if m.noMove && filepath.Dir(oldRelPath) != filepath.Dir(newRelPath) {
		return fmt.Errorf("move not supported: %s", oldRelPath)
	}
	if _, ok := m.files[m.key(treeURI, filepath.Dir(newRelPath))]; !ok && filepath.Dir(newRelPath) != "." {
		return fmt.Errorf("new parent not found: %s", filepath.Dir(newRelPath))
	}
	f.name = filepath.Base(newRelPath)
	m.files[m.key(treeURI, newRelPath)] = f
	delete(m.files, oldKey)
	m.moves = append(m.moves, oldRelPath+" -> "+newRelPath)
	return nil
}

func (m *mockSAFBridge) SetLastModified(treeURI, relativePath string, mtimeMs int64) error {
	treeURI, err := m.resolveTree(treeURI)
	if err != nil {
		return err
	}
	key := m.key(treeURI, relativePath)
	f, ok := m.files[key]
	if !ok {
		return fmt.Errorf("not found: %s", relativePath)
	}
	f.modTimeMs = mtimeMs
	m.files[key] = f
	return nil
}

func (m *mockSAFBridge) UsageJSON(treeURI string) (string, error) {
	return `{"Free":1073741824,"Total":2147483648}`, nil
}

func (m *mockSAFBridge) GetDisplayName(treeURI string) (string, error) {
	return "Mock Storage", nil
}

func (m *mockSAFBridge) RegisterWatch(treeURI string) (int64, error) {
	return 1, nil
}

func (m *mockSAFBridge) UnregisterWatch(watchID int64) error {
	return nil
}

func (m *mockSAFBridge) PollWatchEventsJSON(watchID int64, timeoutMs int64) (string, error) {
	return "[]", nil
}

func (m *mockSAFBridge) StatBatchJSON(treeURI string, pathsJSON string) (string, error) {
	var paths []string
	if err := json.Unmarshal([]byte(pathsJSON), &paths); err != nil {
		return "", err
	}
	var results []json.RawMessage
	for _, p := range paths {
		stat, err := m.StatJSON(treeURI, p)
		if err != nil {
			return "", err
		}
		results = append(results, json.RawMessage(stat))
	}
	b, _ := json.Marshal(results)
	return string(b), nil
}

func (m *mockSAFBridge) ValidatePermission(treeURI string) bool {
	return true
}

// --- Tests ---

const testTreeURI = "content://com.example/tree/root"

func setupTestFS(t *testing.T) (*safFilesystem, *mockSAFBridge) {
	t.Helper()
	bridge := newMockBridge()
	bridge.addDir(testTreeURI, "")
	bridge.addDir(testTreeURI, "docs")
	bridge.addFile(testTreeURI, "docs/hello.txt", []byte("hello world"), 1700000000000)
	bridge.addFile(testTreeURI, "readme.md", []byte("# README"), 1700000001000)

	oldBridge := globalSAFBridge
	globalSAFBridge = bridge
	t.Cleanup(func() { globalSAFBridge = oldBridge })

	raw, err := newSAFFilesystem(testTreeURI)
	if err != nil {
		t.Fatal(err)
	}
	return raw.(*safFilesystem), bridge
}

func TestSAFStat(t *testing.T) {
	sfs, _ := setupTestFS(t)

	fi, err := sfs.Stat("docs/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Name() != "hello.txt" {
		t.Errorf("expected name 'hello.txt', got %q", fi.Name())
	}
	if fi.Size() != 11 {
		t.Errorf("expected size 11, got %d", fi.Size())
	}
	if fi.IsDir() {
		t.Error("expected file, got dir")
	}
}

func TestSAFStatNotExist(t *testing.T) {
	sfs, _ := setupTestFS(t)

	_, err := sfs.Stat("nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent file")
	}
	if !fs.IsNotExist(err) {
		t.Errorf("expected ErrNotExist, got %v", err)
	}
}

func TestSAFStatDir(t *testing.T) {
	sfs, _ := setupTestFS(t)

	fi, err := sfs.Stat("docs")
	if err != nil {
		t.Fatal(err)
	}
	if !fi.IsDir() {
		t.Error("expected dir")
	}
}

func TestSAFDirNames(t *testing.T) {
	sfs, _ := setupTestFS(t)

	names, err := sfs.DirNames("")
	if err != nil {
		t.Fatal(err)
	}
	// should have "docs" and "readme.md" as root children
	found := map[string]bool{}
	for _, n := range names {
		found[n] = true
	}
	if !found["docs"] {
		t.Error("expected 'docs' in root listing")
	}
	if !found["readme.md"] {
		t.Error("expected 'readme.md' in root listing")
	}
}

func TestSAFMkdir(t *testing.T) {
	sfs, bridge := setupTestFS(t)

	err := sfs.Mkdir("photos", 0o755)
	if err != nil {
		t.Fatal(err)
	}
	_, ok := bridge.files[bridge.key(testTreeURI, "photos")]
	if !ok {
		t.Error("directory not created in bridge")
	}
}

func TestSAFMkdirAll(t *testing.T) {
	sfs, bridge := setupTestFS(t)

	err := sfs.MkdirAll("a/b/c", 0o755)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a", "a/b", "a/b/c"} {
		if _, ok := bridge.files[bridge.key(testTreeURI, p)]; !ok {
			t.Errorf("expected directory %q to exist", p)
		}
	}
}

func TestSAFRemove(t *testing.T) {
	sfs, bridge := setupTestFS(t)

	err := sfs.Remove("readme.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bridge.files[bridge.key(testTreeURI, "readme.md")]; ok {
		t.Error("file should have been deleted")
	}
}

func TestSAFRename(t *testing.T) {
	sfs, bridge := setupTestFS(t)

	err := sfs.Rename("readme.md", "README.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := bridge.files[bridge.key(testTreeURI, "readme.md")]; ok {
		t.Error("old file should not exist")
	}
	if _, ok := bridge.files[bridge.key(testTreeURI, "README.md")]; !ok {
		t.Error("new file should exist")
	}
}

func TestSAFOpenRead(t *testing.T) {
	sfs, _ := setupTestFS(t)

	f, err := sfs.Open("docs/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	buf := make([]byte, 20)
	n, err := f.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if string(buf[:n]) != "hello world" {
		t.Errorf("expected 'hello world', got %q", string(buf[:n]))
	}
}

func TestSAFCreate(t *testing.T) {
	sfs, bridge := setupTestFS(t)

	f, err := sfs.Create("newfile.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()

	if _, ok := bridge.files[bridge.key(testTreeURI, "newfile.txt")]; !ok {
		t.Error("created file should exist in bridge")
	}
}

func TestSAFUsage(t *testing.T) {
	sfs, _ := setupTestFS(t)

	u, err := sfs.Usage(".")
	if err != nil {
		t.Fatal(err)
	}
	if u.Free != 1073741824 {
		t.Errorf("expected Free=1073741824, got %d", u.Free)
	}
	if u.Total != 2147483648 {
		t.Errorf("expected Total=2147483648, got %d", u.Total)
	}
}

func TestSAFType(t *testing.T) {
	sfs, _ := setupTestFS(t)
	if sfs.Type() != FilesystemTypeSAF {
		t.Errorf("expected type %q, got %q", FilesystemTypeSAF, sfs.Type())
	}
}

func TestSAFURI(t *testing.T) {
	sfs, _ := setupTestFS(t)
	if sfs.URI() != testTreeURI {
		t.Errorf("expected URI %q, got %q", testTreeURI, sfs.URI())
	}
}

func TestSAFSymlinksNotSupported(t *testing.T) {
	sfs, _ := setupTestFS(t)
	if sfs.SymlinksSupported() {
		t.Error("SAF should not support symlinks")
	}
}

func TestSAFWatch(t *testing.T) {
	sfs, _ := setupTestFS(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	outCh, errCh, err := sfs.Watch(".", nil, ctx, false)
	if err != nil {
		t.Fatalf("Watch returned error: %v", err)
	}
	if outCh == nil || errCh == nil {
		t.Fatal("Watch channels should not be nil")
	}
	// cancel to stop the goroutine
	cancel()
}

func TestSAFChtimes(t *testing.T) {
	sfs, bridge := setupTestFS(t)

	mtime := time.Unix(1800000000, 0)
	err := sfs.Chtimes("docs/hello.txt", time.Time{}, mtime)
	if err != nil {
		t.Fatal(err)
	}
	f := bridge.files[bridge.key(testTreeURI, "docs/hello.txt")]
	if f.modTimeMs != mtime.UnixMilli() {
		t.Errorf("expected modTimeMs=%d, got %d", mtime.UnixMilli(), f.modTimeMs)
	}
}

func TestCleanRel(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"", ""},
		{".", ""},
		{"/", ""},
		{"/foo/bar", "foo/bar"},
		{"foo/bar/", "foo/bar"},
		{"./foo", "foo"},
	}
	for _, tt := range tests {
		got := cleanRel(tt.in)
		if got != tt.want {
			t.Errorf("cleanRel(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestFlagsToSAFMode(t *testing.T) {
	tests := []struct {
		flags int
		want  string
	}{
		{os.O_RDONLY, "r"},
		{os.O_WRONLY, "w"},
		{os.O_RDWR, "rw"},
		{os.O_WRONLY | os.O_TRUNC, "wt"},
		{os.O_RDWR | os.O_TRUNC, "wt"},
	}
	for _, tt := range tests {
		got := flagsToSAFMode(tt.flags)
		if got != tt.want {
			t.Errorf("flagsToSAFMode(%d) = %q, want %q", tt.flags, got, tt.want)
		}
	}
}

// --- Sub-path filesystems (the versions directory) ---

func TestSplitSAFURI(t *testing.T) {
	tests := []struct {
		in, tree, sub string
	}{
		// what the folder picker hands out
		{"content://com.example/tree/root", "content://com.example/tree/root", ""},
		{"content://com.android.externalstorage.documents/tree/primary%3AShared", "content://com.android.externalstorage.documents/tree/primary%3AShared", ""},
		// filepath.Join(folderURI, ".stversions"), as the versioner builds it
		{"content:/com.example/tree/root/.stversions", "content://com.example/tree/root", ".stversions"},
		{"content://com.example/tree/root/.stversions", "content://com.example/tree/root", ".stversions"},
		{"content:/com.example/tree/root/a/b/", "content://com.example/tree/root", "a/b"},
		// fs.CommonPrefix of a folder and its versions directory
		{"content:/com.example/tree/root", "content://com.example/tree/root", ""},
		// a single document inside a tree is not a sub-path
		{"content://com.example/tree/root/document/root%2Fa", "content://com.example/tree/root/document/root%2Fa", ""},
		// not a tree URI: left alone
		{"content://com.example/tree", "content://com.example/tree", ""},
		{"/storage/emulated/0/Sync", "/storage/emulated/0/Sync", ""},
		{"", "", ""},
	}
	for _, tt := range tests {
		tree, sub := splitSAFURI(tt.in)
		if tree != tt.tree || sub != tt.sub {
			t.Errorf("splitSAFURI(%q) = (%q, %q), want (%q, %q)", tt.in, tree, sub, tt.tree, tt.sub)
		}
	}
}

func setupSubFS(t *testing.T, uri string) (*safFilesystem, *mockSAFBridge) {
	t.Helper()
	_, bridge := setupTestFS(t)
	raw, err := newSAFFilesystem(uri)
	if err != nil {
		t.Fatal(err)
	}
	return raw.(*safFilesystem), bridge
}

func TestSAFSubPathOperations(t *testing.T) {
	// The versioner asks for exactly this: the folder URI with ".stversions"
	// path-joined onto it, which collapses the "//" after the scheme.
	sfs, bridge := setupSubFS(t, filepath.Join(testTreeURI, ".stversions"))
	has := func(rel string) bool {
		_, ok := bridge.files[bridge.key(testTreeURI, rel)]
		return ok
	}

	if got, want := sfs.URI(), testTreeURI+"/.stversions"; got != want {
		t.Errorf("URI() = %q, want %q", got, want)
	}

	// The root of a sub-path filesystem does not exist until it is created.
	if _, err := sfs.Stat("."); !fs.IsNotExist(err) {
		t.Fatalf("Stat(.) before creation: want ErrNotExist, got %v", err)
	}
	if err := sfs.MkdirAll(".", 0o755); err != nil {
		t.Fatal(err)
	}
	if !has(".stversions") {
		t.Fatal("MkdirAll(.) should create the sub-path root")
	}
	fi, err := sfs.Stat(".")
	if err != nil {
		t.Fatal(err)
	}
	if !fi.IsDir() || fi.Name() != "." {
		t.Errorf("Stat(.) = name %q dir %v, want \".\" true", fi.Name(), fi.IsDir())
	}

	if err := sfs.MkdirAll("a/b", 0o755); err != nil {
		t.Fatal(err)
	}
	if !has(".stversions/a") || !has(".stversions/a/b") {
		t.Error("MkdirAll should create directories below the sub-path root")
	}

	f, err := sfs.Create("a/b/file.txt")
	if err != nil {
		t.Fatal(err)
	}
	if f.Name() != "a/b/file.txt" {
		t.Errorf("file Name() = %q, want it relative to the filesystem root", f.Name())
	}
	if _, err := f.Stat(); err != nil {
		t.Errorf("file Stat(): %v", err)
	}
	f.Close()
	if !has(".stversions/a/b/file.txt") {
		t.Error("Create should land below the sub-path root")
	}

	names, err := sfs.DirNames("a/b")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "file.txt" {
		t.Errorf("DirNames(a/b) = %v, want [file.txt]", names)
	}
	// Nothing outside the sub-path leaks in.
	names, err = sfs.DirNames(".")
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0] != "a" {
		t.Errorf("DirNames(.) = %v, want [a]", names)
	}

	if err := sfs.Rename("a/b/file.txt", "a/moved.txt"); err != nil {
		t.Fatal(err)
	}
	if has(".stversions/a/b/file.txt") || !has(".stversions/a/moved.txt") {
		t.Error("Rename should stay below the sub-path root")
	}

	if err := sfs.Remove("a/moved.txt"); err != nil {
		t.Fatal(err)
	}
	if has(".stversions/a/moved.txt") {
		t.Error("Remove should delete below the sub-path root")
	}

	// The folder's own files were never touched.
	if !has("readme.md") || !has("docs/hello.txt") {
		t.Error("files outside the sub-path must be left alone")
	}
}

// A listing is cached so the scanner's per-child Lstat calls are free. A
// change made through the filesystem must not be answered from that cache.
func TestSAFListingCacheDroppedOnChange(t *testing.T) {
	sfs, _ := setupTestFS(t)

	list := func() {
		t.Helper()
		if _, err := sfs.DirNames("docs"); err != nil {
			t.Fatal(err)
		}
	}

	list()
	if err := sfs.Remove("docs/hello.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := sfs.Stat("docs/hello.txt"); !fs.IsNotExist(err) {
		t.Errorf("Stat after Remove: want ErrNotExist, got %v", err)
	}

	list()
	if err := sfs.Rename("readme.md", "docs/readme.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := sfs.Stat("docs/readme.md"); err != nil {
		t.Errorf("Stat after Rename into listed dir: %v", err)
	}

	list()
	if err := sfs.Rename("docs/readme.md", "readme.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := sfs.Stat("docs/readme.md"); !fs.IsNotExist(err) {
		t.Errorf("Stat after Rename out of listed dir: want ErrNotExist, got %v", err)
	}
}

func safVersionedFolder(versioningType string, params map[string]string) config.FolderConfiguration {
	return config.FolderConfiguration{
		ID:             "saf-versioned",
		FilesystemType: config.FilesystemType(FilesystemTypeSAF),
		Path:           testTreeURI,
		Versioning: config.VersioningConfiguration{
			Type:   versioningType,
			Params: params,
		},
	}
}

// Regression test for siddarthkay/syncup#76: with versioning enabled on a
// SAF folder every replaced or deleted file failed with "Invalid URI:
// content:/...tree/primary%3AShared/.stversions" and the folder stopped
// syncing. This drives syncthing's real versioners against the SAF
// filesystem.
func TestSAFVersionerArchiveAndRestore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params map[string]string
		tagged bool
	}{
		{"simple", map[string]string{"keep": "5"}, true},
		{"staggered", map[string]string{"maxAge": "0"}, true},
		{"trashcan", map[string]string{"cleanoutDays": "0"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, bridge := setupTestFS(t)
			const name = "docs/hello.txt"

			v, err := versioner.New(safVersionedFolder(tc.name, tc.params))
			if err != nil {
				t.Fatal(err)
			}
			if err := v.Archive(name); err != nil {
				t.Fatalf("Archive: %v", err)
			}

			if _, ok := bridge.files[bridge.key(testTreeURI, name)]; ok {
				t.Error("archived file should be gone from the folder")
			}
			var archived []string
			for k, f := range bridge.files {
				tree, rel, _ := strings.Cut(k, "\n")
				if tree != testTreeURI {
					t.Errorf("entry created outside the folder's tree: %q", k)
				}
				if strings.HasPrefix(rel, ".stversions/docs/") && !f.isDir {
					archived = append(archived, rel)
					if got := string(bridge.content(testTreeURI, rel)); got != "hello world" {
						t.Errorf("archived content = %q, want %q", got, "hello world")
					}
				}
			}
			if len(archived) != 1 {
				t.Fatalf("want one archived version under .stversions/docs, got %v", archived)
			}
			// Moved within the tree, not copied and deleted.
			if want := []string{name + " -> " + archived[0]}; !slices.Equal(bridge.moves, want) {
				t.Errorf("archive moves = %v, want %v", bridge.moves, want)
			}
			base := filepath.Base(archived[0])
			if tc.tagged && (!strings.HasPrefix(base, "hello~") || !strings.HasSuffix(base, ".txt")) {
				t.Errorf("archived name = %q, want hello~<timestamp>.txt", base)
			}
			if !tc.tagged && base != "hello.txt" {
				t.Errorf("archived name = %q, want hello.txt", base)
			}

			versions, err := v.GetVersions()
			if err != nil {
				t.Fatalf("GetVersions: %v", err)
			}
			if len(versions[name]) != 1 {
				t.Fatalf("GetVersions()[%q] = %v, want one version (all: %v)", name, versions[name], versions)
			}

			if err := v.Restore(name, versions[name][0].VersionTime); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			if _, ok := bridge.files[bridge.key(testTreeURI, name)]; !ok {
				t.Fatal("restored file should be back in the folder")
			}
			if got := string(bridge.content(testTreeURI, name)); got != "hello world" {
				t.Errorf("restored content = %q, want %q", got, "hello world")
			}
		})
	}
}

// When a provider can't move documents between directories the rename fails
// and syncthing falls back to copy + delete; that path has to work too.
func TestSAFVersionerArchiveWithoutMoveSupport(t *testing.T) {
	_, bridge := setupTestFS(t)
	bridge.noMove = true
	const name = "docs/hello.txt"

	v, err := versioner.New(safVersionedFolder("simple", map[string]string{"keep": "5"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Archive(name); err != nil {
		t.Fatalf("Archive: %v", err)
	}
	if _, ok := bridge.files[bridge.key(testTreeURI, name)]; ok {
		t.Error("archived file should be gone from the folder")
	}
	var archived []string
	for k, f := range bridge.files {
		_, rel, _ := strings.Cut(k, "\n")
		if strings.HasPrefix(rel, ".stversions/docs/") && !f.isDir {
			archived = append(archived, rel)
		}
	}
	if len(archived) != 1 {
		t.Fatalf("want one archived version under .stversions/docs, got %v", archived)
	}
	if got := string(bridge.content(testTreeURI, archived[0])); got != "hello world" {
		t.Errorf("archived content = %q, want %q", got, "hello world")
	}
	if len(bridge.moves) != 0 {
		t.Errorf("expected copy + delete, got moves %v", bridge.moves)
	}
}

// The folder, the versions directory and the filesystem that moves files
// between them are separate objects over the same tree. A listing cached by
// one must not outlive a change made through another, or a file that was
// just archived still looks present.
func TestSAFListingCacheSharedAcrossFilesystems(t *testing.T) {
	folder, _ := setupTestFS(t)
	raw, err := newSAFFilesystem(testTreeURI)
	if err != nil {
		t.Fatal(err)
	}
	other := raw.(*safFilesystem)

	if _, err := folder.DirNames("docs"); err != nil {
		t.Fatal(err)
	}
	if err := other.Rename("docs/hello.txt", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := folder.Stat("docs/hello.txt"); !fs.IsNotExist(err) {
		t.Errorf("Stat after a move through another filesystem: want ErrNotExist, got %v", err)
	}
}
