package gobridge

import (
	"os"

	"github.com/syncthing/syncthing/lib/fs"
)

// safFile implements fs.File by wrapping an *os.File created from a file
// descriptor obtained via SAFBridge.OpenFd. Data I/O goes directly through
// the fd with zero JNI overhead; only Stat() crosses back to SAFBridge.
type safFile struct {
	osFile  *os.File
	name    string // path relative to the filesystem root, as the caller knows it
	inTree  string // path relative to the SAF tree root, as the bridge knows it
	bridge  SAFBridge
	treeURI string
	// writable is set when the descriptor can change the file, so that
	// closing it invalidates cached listings holding its old size and time.
	writable bool
}

func newSAFFile(fd int, name, inTree, treeURI string, bridge SAFBridge, writable bool) *safFile {
	return &safFile{
		osFile:   os.NewFile(uintptr(fd), name),
		name:     name,
		inTree:   inTree,
		bridge:   bridge,
		treeURI:  treeURI,
		writable: writable,
	}
}

func (f *safFile) Read(b []byte) (int, error)            { return f.osFile.Read(b) }
func (f *safFile) ReadAt(b []byte, off int64) (int, error) { return f.osFile.ReadAt(b, off) }
func (f *safFile) Write(b []byte) (int, error)            { return f.osFile.Write(b) }
func (f *safFile) WriteAt(b []byte, off int64) (int, error) { return f.osFile.WriteAt(b, off) }
func (f *safFile) Seek(offset int64, whence int) (int64, error) { return f.osFile.Seek(offset, whence) }
func (f *safFile) Truncate(size int64) error              { return f.osFile.Truncate(size) }
func (f *safFile) Sync() error                            { return f.osFile.Sync() }
func (f *safFile) Name() string                           { return f.name }

func (f *safFile) Close() error {
	if f.writable {
		defer listingsChanged()
	}
	return f.osFile.Close()
}

func (f *safFile) Stat() (fs.FileInfo, error) {
	raw, err := f.bridge.StatJSON(f.treeURI, f.inTree)
	if err != nil {
		return nil, err
	}
	s, err := parseStat(raw)
	if err != nil {
		return nil, err
	}
	if !s.Exists {
		return nil, fs.ErrNotExist
	}
	return newSAFFileInfo(s), nil
}
