package gobridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/syncthing/syncthing/lib/fs"
	"github.com/syncthing/syncthing/lib/protocol"
)

const FilesystemTypeSAF fs.FilesystemType = "saf"

func init() {
	fs.RegisterFilesystemType(FilesystemTypeSAF, newSAFFilesystem)
}

// safFilesystem implements fs.Filesystem backed by Android's Storage Access
// Framework. Metadata operations delegate to SAFBridge (JNI); data I/O uses
// file descriptors for zero-copy throughput.
type safFilesystem struct {
	// uri is what URI() reports: treeURI, plus "/"+subPath when the
	// filesystem is rooted below the tree root.
	uri string
	// treeURI is the SAF tree the bridge is addressed with.
	treeURI string
	// subPath is the directory below the tree root that this filesystem is
	// rooted at; "" for the tree root itself. This is how the versions
	// directory is reached: syncthing asks for a filesystem at the folder's
	// URI with ".stversions" joined onto it.
	subPath string
	bridge  SAFBridge
	options []fs.Option

	// recentDir is a one-slot look-aside for the most recently listed
	// directory. syncthing's scanner pattern is DirNames(p) -> Lstat(p/X)
	// for every X, microseconds apart, so caching the listing's stat data
	// lets every per-child Lstat skip its Binder roundtrip.
	recentMu      sync.Mutex
	recentDir     string
	recentEntries map[string]safStatJSON
	recentGen     uint64 // safListingGen when the listing was taken
}

func newSAFFilesystem(uri string, opts ...fs.Option) (fs.Filesystem, error) {
	if globalSAFBridge == nil {
		return nil, errors.New("SAF bridge not initialised")
	}
	treeURI, subPath := splitSAFURI(uri)
	if subPath != "" {
		uri = treeURI + "/" + subPath
	} else {
		uri = treeURI
	}
	return &safFilesystem{
		uri:     uri,
		treeURI: treeURI,
		subPath: subPath,
		bridge:  globalSAFBridge,
		options: opts,
	}, nil
}

// splitSAFURI separates a SAF filesystem URI into the tree URI the bridge
// understands and a path below that tree's root.
//
// syncthing handles filesystem URIs as if they were paths: the versioner
// asks for filepath.Join(folderURI, ".stversions"), and osutil.RenameOrCopy
// for fs.CommonPrefix of two URIs. Both go through filepath.Clean, which
// turns "content://" into "content:/", and the first leaves path elements
// behind the tree's document ID. Android rejects the former as "Invalid URI"
// and silently ignores the latter, so both are undone here.
//
// Anything that isn't recognisably a tree URI is returned untouched.
func splitSAFURI(uri string) (treeURI, subPath string) {
	const scheme = "content:"
	if !strings.HasPrefix(uri, scheme+"/") {
		return uri, ""
	}
	// authority / "tree" / <document id> [ / sub / path ]
	parts := strings.Split(strings.TrimLeft(uri[len(scheme):], "/"), "/")
	if len(parts) < 3 || parts[0] == "" || parts[1] != "tree" || parts[2] == "" {
		return uri, ""
	}
	rest := parts[3:]
	if len(rest) == 2 && rest[0] == "document" {
		// ".../tree/<id>/document/<id>" addresses one document through
		// the tree; that is part of the URI, not a sub-path.
		return scheme + "//" + strings.Join(parts, "/"), ""
	}
	return scheme + "//" + strings.Join(parts[:3], "/"), cleanRel(strings.Join(rest, "/"))
}

func (f *safFilesystem) Type() fs.FilesystemType { return FilesystemTypeSAF }
func (f *safFilesystem) URI() string             { return f.uri }
func (f *safFilesystem) Options() []fs.Option    { return f.options }

// inTree maps a name relative to this filesystem's root to a path relative
// to the SAF tree root, which is what the bridge works with.
func (f *safFilesystem) inTree(name string) string {
	name = cleanRel(name)
	switch {
	case f.subPath == "":
		return name
	case name == "":
		return f.subPath
	default:
		return f.subPath + "/" + name
	}
}

// inTreeSplit is inTree, split into parent directory and base name.
func (f *safFilesystem) inTreeSplit(name string) (dir, base string) {
	return splitDirBase(f.inTree(name))
}

func splitDirBase(path string) (dir, base string) {
	dir = filepath.Dir(path)
	if dir == "." {
		dir = ""
	}
	return dir, filepath.Base(path)
}

// safListingGen counts the changes made through any SAF filesystem. A cached
// directory listing is only trusted while the count is what it was when the
// listing was taken.
//
// It is shared rather than per filesystem because several filesystems reach
// the same files: the folder as the model sees it, the copy the versioner
// keeps, the versions directory, and the common-prefix one that
// osutil.RenameOrCopy builds to move a file between those two.
var safListingGen atomic.Uint64

// listingsChanged is called by everything that adds, removes, moves or
// rewrites an entry, once the change is made, so that no later Stat is
// answered from a listing taken before it.
func listingsChanged() {
	safListingGen.Add(1)
}

// --- Stat / Lstat ---

func (f *safFilesystem) stat(name string) (safStatJSON, error) {
	name = cleanRel(name)

	// Fast path: if this is a child of the most recently listed directory,
	// the stat data is already in memory from DirNames. The scanner's walk
	// loop hits this for every file, eliminating one Binder roundtrip each.
	if name != "" {
		parent := filepath.Dir(name)
		if parent == "." {
			parent = ""
		}
		base := filepath.Base(name)
		f.recentMu.Lock()
		if f.recentDir == parent && f.recentEntries != nil && f.recentGen == safListingGen.Load() {
			if cached, ok := f.recentEntries[base]; ok {
				f.recentMu.Unlock()
				cached.Name = base
				cached.Exists = true
				return cached, nil
			}
		}
		f.recentMu.Unlock()
	}

	raw, err := f.bridge.StatJSON(f.treeURI, f.inTree(name))
	if err != nil {
		return safStatJSON{}, err
	}
	s, err := parseStat(raw)
	if err != nil {
		return safStatJSON{}, err
	}
	if !s.Exists {
		return safStatJSON{}, fs.ErrNotExist
	}
	// ensure the Name field matches what the caller expects
	if name == "" || name == "." {
		s.Name = "."
	} else {
		s.Name = filepath.Base(name)
	}
	return s, nil
}

func (f *safFilesystem) Stat(name string) (fs.FileInfo, error) {
	s, err := f.stat(name)
	if err != nil {
		return nil, err
	}
	return newSAFFileInfo(s), nil
}

func (f *safFilesystem) Lstat(name string) (fs.FileInfo, error) {
	// SAF has no symlinks
	return f.Stat(name)
}

// --- Open / Create ---

func (f *safFilesystem) Open(name string) (fs.File, error) {
	return f.openFile(name, "r")
}

func (f *safFilesystem) OpenFile(name string, flags int, _ fs.FileMode) (fs.File, error) {
	mode := flagsToSAFMode(flags)
	if flags&os.O_CREATE != 0 {
		// ensure file exists first
		_, statErr := f.stat(name)
		if errors.Is(statErr, fs.ErrNotExist) {
			dir, base := f.inTreeSplit(name)
			_, err := f.bridge.CreateFile(f.treeURI, dir, base, "application/octet-stream")
			if err != nil {
				return nil, err
			}
		}
	}
	// Opening for write may truncate; closing the file accounts for what
	// is written to it afterwards.
	if mode != "r" {
		defer listingsChanged()
	}
	return f.openFile(name, mode)
}

func (f *safFilesystem) Create(name string) (fs.File, error) {
	dir, base := f.inTreeSplit(name)
	defer listingsChanged()
	// delete existing file if present (Create = truncate)
	if _, err := f.stat(name); err == nil {
		_ = f.bridge.Delete(f.treeURI, f.inTree(name))
	}
	_, err := f.bridge.CreateFile(f.treeURI, dir, base, "application/octet-stream")
	if err != nil {
		return nil, err
	}
	return f.openFile(name, "rw")
}

func (f *safFilesystem) openFile(name, mode string) (fs.File, error) {
	name = cleanRel(name)
	inTree := f.inTree(name)
	fd, err := f.bridge.OpenFd(f.treeURI, inTree, mode)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return newSAFFile(fd, name, inTree, f.treeURI, f.bridge, mode != "r"), nil
}

// --- Directory operations ---

func (f *safFilesystem) Mkdir(name string, _ fs.FileMode) error {
	dir, base := f.inTreeSplit(name)
	defer listingsChanged()
	_, err := f.bridge.CreateDir(f.treeURI, dir, base)
	return err
}

func (f *safFilesystem) MkdirAll(name string, _ fs.FileMode) error {
	// Walk down from the tree root rather than from this filesystem's
	// root: when rooted at a sub-path the root itself may not exist yet,
	// and MkdirAll(".") is how the versioner creates .stversions.
	defer listingsChanged()
	cur := ""
	for _, p := range strings.Split(f.inTree(name), "/") {
		if p == "" || p == "." {
			continue
		}
		parent := cur
		if cur == "" {
			cur = p
		} else {
			cur = cur + "/" + p
		}
		if f.existsInTree(cur) {
			continue
		}
		if _, err := f.bridge.CreateDir(f.treeURI, parent, p); err != nil {
			return err
		}
	}
	return nil
}

// existsInTree reports whether a path relative to the tree root exists.
func (f *safFilesystem) existsInTree(inTree string) bool {
	raw, err := f.bridge.StatJSON(f.treeURI, inTree)
	if err != nil {
		return false
	}
	s, err := parseStat(raw)
	return err == nil && s.Exists
}

func (f *safFilesystem) DirNames(name string) ([]string, error) {
	name = cleanRel(name)
	// Read before listing: a change that lands while the listing is being
	// taken must invalidate it too.
	gen := safListingGen.Load()
	raw, err := f.bridge.ListChildrenJSON(f.treeURI, f.inTree(name))
	if err != nil {
		return nil, err
	}
	entries, err := parseStatList(raw)
	if err != nil {
		return nil, err
	}

	// Cache this listing's stat data so the scanner's per-child Lstat
	// calls (which immediately follow DirNames) hit memory instead of SAF.
	cache := make(map[string]safStatJSON, len(entries))
	for _, e := range entries {
		cache[e.Name] = e
	}
	f.recentMu.Lock()
	f.recentDir = name
	f.recentEntries = cache
	f.recentGen = gen
	f.recentMu.Unlock()

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}
	sort.Strings(names)
	return names, nil
}

// --- Remove ---

func (f *safFilesystem) Remove(name string) error {
	defer listingsChanged()
	return wrapNotFound(f.bridge.Delete(f.treeURI, f.inTree(name)))
}

func (f *safFilesystem) RemoveAll(name string) error {
	// SAF Delete is recursive for directories
	defer listingsChanged()
	return wrapNotFound(f.bridge.Delete(f.treeURI, f.inTree(name)))
}

// --- Rename ---

func (f *safFilesystem) Rename(oldname, newname string) error {
	defer listingsChanged()
	return wrapNotFound(f.bridge.Rename(f.treeURI, f.renameInTree(oldname), f.renameInTree(newname)))
}

// renameInTree resolves a Rename argument to a path relative to the tree
// root. Normally the argument is a name relative to this filesystem.
//
// The exception is osutil.RenameOrCopy moving a file between two
// filesystems, as the versioner does between a folder and its .stversions.
// It opens a filesystem at the common prefix of the two URIs and renames
// with names that still carry the whole, path-cleaned URI in front, e.g.
// "content:/authority/tree/id/.stversions/a~20260101-120000.txt". Recognise
// this filesystem's own URI there and drop it, so the file is moved within
// the tree instead of failing over to a full copy.
func (f *safFilesystem) renameInTree(name string) string {
	if rest, ok := strings.CutPrefix(filepath.Clean(name), filepath.Clean(f.uri)+"/"); ok {
		name = rest
	}
	return f.inTree(name)
}

// --- Times / Permissions ---

func (f *safFilesystem) Chmod(_ string, _ fs.FileMode) error { return nil }

func (f *safFilesystem) Lchown(_ string, _, _ string) error { return nil }

func (f *safFilesystem) Chtimes(name string, _ time.Time, mtime time.Time) error {
	return f.bridge.SetLastModified(f.treeURI, f.inTree(name), mtime.UnixMilli())
}

// --- Symlinks (unsupported) ---

func (f *safFilesystem) SymlinksSupported() bool                  { return false }
func (f *safFilesystem) CreateSymlink(_, _ string) error          { return fs.ErrNotExist }
func (f *safFilesystem) ReadSymlink(_ string) (string, error)     { return "", fs.ErrNotExist }

// --- Walk ---

// Walk is implemented by syncthing's WalkFilesystem wrapper, which traverses
// the tree via Lstat + DirNames recursion. The wrapper never calls down into
// this method, so it stays a stub — same shape as BasicFilesystem.Walk.
func (*safFilesystem) Walk(_ string, _ fs.WalkFunc) error {
	return errors.New("not implemented")
}

// --- Watch ---

func (f *safFilesystem) Watch(_ string, _ fs.Matcher, ctx context.Context, _ bool) (<-chan fs.Event, <-chan error, error) {
	if ctx == nil {
		return nil, nil, fs.ErrWatchNotSupported
	}
	watchID, err := f.bridge.RegisterWatch(f.treeURI)
	if err != nil {
		return nil, nil, fs.ErrWatchNotSupported
	}

	outChan := make(chan fs.Event)
	errChan := make(chan error, 1)

	go func() {
		defer close(outChan)
		defer close(errChan)
		defer func() { _ = f.bridge.UnregisterWatch(watchID) }()

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			raw, pollErr := f.bridge.PollWatchEventsJSON(watchID, 2000)
			if pollErr != nil {
				errChan <- pollErr
				return
			}

			var events []safWatchEvent
			if err := json.Unmarshal([]byte(raw), &events); err != nil {
				continue
			}

			for _, ev := range events {
				var evType fs.EventType
				switch ev.Type {
				case "remove":
					evType = fs.Remove
				default:
					evType = fs.NonRemove
				}
				select {
				case outChan <- fs.Event{Name: ev.Path, Type: evType}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	return outChan, errChan, nil
}

type safWatchEvent struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

// --- Hide / Unhide (no-ops on SAF) ---

func (f *safFilesystem) Hide(_ string) error   { return nil }
func (f *safFilesystem) Unhide(_ string) error  { return nil }

// --- Glob ---

func (f *safFilesystem) Glob(pattern string) ([]string, error) {
	dir := filepath.Dir(pattern)
	if dir == "." {
		dir = ""
	}
	names, err := f.DirNames(dir)
	if err != nil {
		return nil, err
	}
	var matches []string
	for _, name := range names {
		fullPath := name
		if dir != "" {
			fullPath = dir + "/" + name
		}
		matched, matchErr := filepath.Match(pattern, fullPath)
		if matchErr != nil {
			return nil, matchErr
		}
		if matched {
			matches = append(matches, fullPath)
		}
	}
	return matches, nil
}

// --- Roots ---

func (f *safFilesystem) Roots() ([]string, error) {
	return []string{f.treeURI}, nil
}

// --- Usage ---

func (f *safFilesystem) Usage(_ string) (fs.Usage, error) {
	raw, err := f.bridge.UsageJSON(f.treeURI)
	if err != nil {
		return fs.Usage{}, err
	}
	var u fs.Usage
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		return fs.Usage{}, err
	}
	return u, nil
}

// --- SameFile ---

func (f *safFilesystem) SameFile(fi1, fi2 fs.FileInfo) bool {
	return fi1.Name() == fi2.Name() &&
		fi1.Size() == fi2.Size() &&
		fi1.ModTime().Equal(fi2.ModTime()) &&
		fi1.IsDir() == fi2.IsDir()
}

// --- Platform / Xattr (unsupported) ---

func (f *safFilesystem) PlatformData(_ string, _, _ bool, _ fs.XattrFilter) (protocol.PlatformData, error) {
	return protocol.PlatformData{}, nil
}

func (f *safFilesystem) GetXattr(_ string, _ fs.XattrFilter) ([]protocol.Xattr, error) {
	return nil, fs.ErrXattrsNotSupported
}

func (f *safFilesystem) SetXattr(_ string, _ []protocol.Xattr, _ fs.XattrFilter) error {
	return fs.ErrXattrsNotSupported
}

// --- Batch Stat (performance) ---

// StatBatch stats multiple paths in a single JNI crossing.
// Returns results in the same order as the input paths.
func (f *safFilesystem) StatBatch(paths []string) ([]fs.FileInfo, error) {
	cleaned := make([]string, len(paths))
	for i, p := range paths {
		cleaned[i] = f.inTree(p)
	}
	pathsJSON, err := json.Marshal(cleaned)
	if err != nil {
		return nil, err
	}
	raw, err := f.bridge.StatBatchJSON(f.treeURI, string(pathsJSON))
	if err != nil {
		return nil, err
	}
	var stats []safStatJSON
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		return nil, err
	}
	infos := make([]fs.FileInfo, len(stats))
	for i, s := range stats {
		if !s.Exists {
			infos[i] = nil
			continue
		}
		infos[i] = newSAFFileInfo(s)
	}
	return infos, nil
}

// --- helpers ---

// wrapNotFound converts bridge errors containing "not found" into fs.ErrNotExist
// so syncthing's error checks (errors.Is(err, fs.ErrNotExist)) work correctly.
func wrapNotFound(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "not found") ||
		strings.Contains(msg, "no such file") ||
		strings.Contains(msg, "filenotfound") {
		return fmt.Errorf("%s: %w", err.Error(), fs.ErrNotExist)
	}
	return err
}

// cleanRel normalises a path to a clean relative form suitable for SAF.
// "" and "." both mean the tree root.
func cleanRel(name string) string {
	name = filepath.Clean(name)
	name = strings.TrimPrefix(name, "/")
	if name == "." {
		return ""
	}
	return name
}

func flagsToSAFMode(flags int) string {
	switch {
	case flags&os.O_RDWR != 0:
		if flags&os.O_TRUNC != 0 {
			return "wt"
		}
		return "rw"
	case flags&os.O_WRONLY != 0:
		if flags&os.O_TRUNC != 0 {
			return "wt"
		}
		return "w"
	default:
		return "r"
	}
}
