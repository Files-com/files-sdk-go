//go:build linux || windows

package fsmount

import (
	"errors"
	"fmt"
	"sync"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/Files-com/files-sdk-go/v3/fsmount/events"
	ff "github.com/Files-com/files-sdk-go/v3/fsmount/internal/flags"
	"github.com/Files-com/files-sdk-go/v3/lib"
	gogitignore "github.com/sabhiram/go-gitignore"
	"github.com/winfsp/cgofuse/fuse"
)

const (
	blockSize = 4096

	// Longest file or folder name the mount reports, in bytes. Files.com only
	// limits the full path, so this is the usual Linux NAME_MAX. Statfs must
	// report it: GNOME Files rejects every rename on a filesystem that
	// reports 0.
	maxNameLength = 255

	// Maximum time without upload progress before Fsync gives up.
	// The deadline resets on every transferred chunk, so large but actively
	// uploading files (e.g. InDesign, Photoshop) never time out prematurely.
	// A timeout only fires when the remote stops responding entirely.
	fsyncTimeout = 30 * time.Second
)

var (
	// This is the length of time used when establishing a lock on a file.
	// This is used to prevent the lock from being held indefinitely if the lock is not released properly.
	fileLockSeconds = int64((1 * time.Hour).Seconds())
)

// Filescomfs is a file system that implements the fuse.FileSystem interface,
// allowing it to be mounted using FUSE. It provides a virtual files system
// interface to Files.com, allowing users to interact with their Files.com
// account as if it were a local file system.
type Filescomfs struct {
	remote         *RemoteFs
	local          *LocalFs
	vfs            *virtualfs
	log            lib.LeveledLogger
	mountPoint     string
	remoteRoot     string
	localFsRoot    string
	storage        mountStorage
	disableLocking bool
	ignore         *gogitignore.GitIgnore
	events         events.EventPublisher
	initOnce       sync.Once
	destroyOnce    sync.Once
	mountReady     chan struct{}
	mountReadyOnce sync.Once

	// hiddenPaths maps a libfuse hidden name to the remote path that was
	// deleted in its place, until libfuse unlinks the hidden name. See Rename.
	hiddenPaths sync.Map
}

// Init initializes the Filescomfs file system.
func (fs *Filescomfs) Init() {
	defer logPanics(fs.log)
	// cgofuse should call Init once per mount, but keep it idempotent so duplicate startup callbacks
	// cannot start duplicate background maintenance.
	fs.initOnce.Do(func() {
		fs.remote.Init()
		fs.local.Init()

		fs.log.Info("File system initialized successfully.")
		fs.log.Debug("Mount point: %s, Remote file system root: %s, Local file system root: %s", fs.mountPoint, fs.remote.root, fs.local.localFsRoot)
	})
	fs.signalMountReady()
}

func (fs *Filescomfs) Destroy() {
	defer logPanics(fs.log)
	fs.destroyOnce.Do(func() {
		fs.log.Info("Shutting down file system mounted at: %s", fs.mountPoint)
		fs.remote.Destroy()
		fs.local.Destroy()
		fs.vfs.destroy()
		if err := fs.storage.remove(); err != nil {
			fs.log.Debug("Filescomfs: Destroy: failed to remove the mount's private storage %v: %v", fs.storage.root, err)
		}
	})
}

// Validate checks if the Filescomfs file system is valid by attempting to list the root directories of the RemoteFs and LocalFs.
func (fs *Filescomfs) Validate() error {
	defer logPanics(fs.log)
	lerr := fs.local.Validate()
	rerr := fs.remote.Validate()
	return errors.Join(lerr, rerr)
}

func (fs *Filescomfs) signalMountReady() {
	if fs.mountReady == nil {
		return
	}
	fs.mountReadyOnce.Do(func() {
		close(fs.mountReady)
	})
}

func (fs *Filescomfs) Statfs(path string, stat *fuse.Statfs_t) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	defer func() {
		fs.logMountCallback("Statfs", path, "filesystem", start, errc, "")
	}()
	fs.log.Trace("Statfs: path=%v", path)

	totalBytes := remoteCapacityBytes()

	// TODO: get used bytes from the remote
	usedBytes := uint64(0)
	freeBytes := totalBytes - usedBytes

	stat.Bsize = blockSize
	stat.Frsize = blockSize
	stat.Blocks = totalBytes / blockSize
	stat.Bfree = freeBytes / blockSize
	stat.Bavail = freeBytes / blockSize
	stat.Namemax = maxNameLength

	return errc
}

func remoteCapacityBytes() uint64 {
	// The remote capacity is functionally unlimited, so report ~1PB.
	return uint64(1 << 50)
}

func (fs *Filescomfs) Mkdir(path string, mode uint32) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Mkdir", path, storage, start, errc, "mode=%o", mode)
	}()
	// determine if the directory should be created locally or remotely based on the ignore patterns
	if storage == "remote" {
		errc = fs.remote.Mkdir(path, mode)
		fs.log.Trace("Filescomfs: Mkdir: creating directory remotely: path=%v, mode=%v, errc=%v", path, mode, errc)
		return errc
	}
	errc = fs.local.Mkdir(path, mode)
	fs.log.Trace("Filescomfs: Mkdir: creating directory locally: path=%v, mode=%v, errc=%v", path, mode, errc)
	return errc
}

func (fs *Filescomfs) Unlink(path string) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Unlink", path, storage, start, errc, "")
	}()
	if _, ok := fs.hiddenPaths.LoadAndDelete(path); ok {
		fs.log.Trace("Filescomfs: Unlink: forgetting hidden name of a deleted file: path=%v", path)
		return errc
	}
	if storage == "remote" {
		errc = fs.remote.Unlink(path)
		fs.log.Trace("Filescomfs: Unlink: deleting file remotely: path=%v, errc=%v", path, errc)
		return errc
	}
	errc = fs.local.Unlink(path)
	fs.log.Trace("Filescomfs: Unlink: deleting file locally: path=%v, errc=%v", path, errc)
	return errc
}

func (fs *Filescomfs) Rmdir(path string) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Rmdir", path, storage, start, errc, "")
	}()
	if storage == "remote" {
		errc = fs.remote.Rmdir(path)
		fs.log.Trace("Filescomfs: Rmdir: removing directory remotely: path=%v, errc=%v", path, errc)
		return errc
	}
	errc = fs.local.Rmdir(path)
	fs.log.Trace("Filescomfs: Rmdir: removing directory locally: path=%v, errc=%v", path, errc)
	return errc
}

func (fs *Filescomfs) Rename(oldpath string, newpath string) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	defer func() {
		fs.logMountCallback("Rename", oldpath, "mixed", start, errc, "new_path=%q", newpath)
	}()
	fs.log.Trace("Filescomfs: Rename: renaming file: oldpath=%v, newpath=%v", oldpath, newpath)

	// When a file that is still open is deleted, libfuse renames it to a hidden
	// name and unlinks that name after the last handle closes. The hard_remove
	// option that turns this off is only settable from libfuse3's init callback,
	// which cgofuse doesn't expose. Delete the remote file now, as hard_remove
	// would, instead of moving it to Files.com or downloading it to local
	// storage. Later reads and writes on the open handle fail, and its Release
	// is sent to the remote file system under the deleted path.
	if fs.isStoredRemotely(oldpath) && isLibfuseHiddenRename(oldpath, newpath) {
		errc = fs.remote.Unlink(oldpath)
		if errc == 0 {
			fs.hiddenPaths.Store(newpath, oldpath)
		}
		fs.log.Trace("Filescomfs: Rename: deleted open file in place of hiding it: oldpath=%v, newpath=%v, errc=%v", oldpath, newpath, errc)
		return errc
	}

	// A file on the storage is renamed there, also when new files with its new
	// name stay on this computer: moved to this computer, it would be lost when
	// the drive unmounts. While the storage can't be reached, such a rename
	// moves the file to this computer instead. Office saves made offline need
	// that: they rename the document they replace to a temporary name.
	if fs.isStoredRemotely(oldpath) && (fs.isStoredRemotely(newpath) || fs.remote.storageReachable(oldpath)) {
		errc = fs.remote.Rename(oldpath, newpath)
		if errc == 0 && fs.local.exists(newpath) {
			// The renamed file replaces the one this computer had under its new name.
			fs.local.Unlink(newpath)
		}
		fs.log.Trace("Filescomfs: Rename: renaming file remotely: oldpath=%v, newpath=%v, errc=%v", oldpath, newpath, errc)
		return errc
	}
	if fs.isStoredLocally(oldpath) && fs.isStoredLocally(newpath) {
		errc = fs.local.Rename(oldpath, newpath)
		fs.log.Trace("Filescomfs: Rename: renaming file locally: oldpath=%v, newpath=%v, errc=%v", oldpath, newpath, errc)
		return errc
	}

	// for renames that cross storage boundaries (local to remote, remote to local
	// while the storage can't be reached) copy the file and then delete the source
	if fs.isStoredLocally(oldpath) && fs.isStoredRemotely(newpath) {
		fs.log.Trace("Filescomfs: Rename: renaming file from local to remote: oldpath=%v, newpath=%v", oldpath, newpath)
		// oldpath = /var/folders/xx/xx/T/filescomfs-xxxxxx/filename.txt
		// newpath = /remote/path/filename.txt
		oldFq := fs.local.fqPath(oldpath)
		// A save of the replaced file that waits for the storage mustn't upload
		// over the new version, so it is held and then dropped.
		replaced, _ := fs.vfs.fetch(newpath)
		release := fs.remote.holdRetries(replaced)
		waiting, err := fs.remote.uploadForRename(oldFq, newpath, replaced)
		if err != nil {
			release()
			errc = -fuse.EIO
			fs.log.Error("Filescomfs: Rename: error uploading file from local to remote: oldpath=%v, newpath=%v, err=%v, errc=%v", oldpath, newpath, err, errc)
			return errc
		}
		if !waiting {
			fs.remote.dropReplacedSave(replaced, nil)
			fs.vfs.rename(oldpath, newpath)
		}
		release()
		errc = fs.local.Unlink(oldpath)
		fs.log.Trace("Filescomfs: Rename: finished unlink after upload: oldpath=%v, newpath=%v, errc=%v", oldpath, newpath, errc)
		return errc
	}
	if fs.isStoredRemotely(oldpath) && fs.isStoredLocally(newpath) {
		fs.log.Trace("Filescomfs: Rename: renaming file from remote to local: oldpath=%v, newpath=%v", oldpath, newpath)
		// oldpath = /remote/path/filename.txt
		// newpath = /var/folders/xx/xx/T/filescomfs-xxxxxx/filename.txt
		// 1) If an upload is active, wait for it to finalize (bounded).
		if n, ok := fs.vfs.fetch(oldpath); ok {
			if session := n.getWriteSession(); session != nil {
				snap := session.snapshot()
				if snap.dirty || snap.uploading || snap.finalizing {
					fs.log.Trace("Filescomfs: Rename: waiting for finalize of active write session before renaming: oldpath=%v, newpath=%v", oldpath, newpath)
					if err := fs.remote.flushWriteSession(oldpath, n, ^uint64(0)); err != 0 {
						errc = -fuse.EAGAIN
						fs.log.Trace("Filescomfs: Rename: wait-for-finalize of write session failed: errc=%v", errc)
						return errc
					}
				}
			} else {
				fs.log.Trace("Filescomfs: Rename: no active upload to wait for: oldpath=%v, newpath=%v", oldpath, newpath)
			}
		} else {
			// TODO: maybe load parent directories to populate the vfs?
			errc = -fuse.ENOENT
			fs.log.Trace("Filescomfs: Rename: file to rename is not in the vfs: oldpath=%v, newpath=%v, errc=%v", oldpath, newpath, errc)
			return errc
		}

		// a best effort has been made to ensure that any active upload has finalized
		// before proceeding with the copy
		fqNew := fs.local.fqPath(newpath)
		if err := fs.remote.copyForRename(oldpath, fqNew); err != nil {
			errc = -fuse.EIO
			fs.log.Error("Filescomfs: Rename: error copying file from remote to local: oldpath=%v, newpath=%v, err=%v, errc=%v", oldpath, newpath, err, errc)
			return errc
		}
		// rename removes the node from the vfs, so calling Unlink will return ENOENT
		// so issue the delete directly
		errc = fs.remote.deleteMovedOut(oldpath, fs.vfs.rename(oldpath, newpath))
		fs.log.Trace("Filescomfs: Rename: finished delete after copy: oldpath=%v, newpath=%v, errc=%v", oldpath, newpath, errc)
		return errc
	}
	errc = -fuse.ENOENT
	fs.log.Trace("Filescomfs: Rename: invalid rename operation: oldpath=%v, newpath=%v, errc=%v", oldpath, newpath, errc)
	return errc
}

func (fs *Filescomfs) Utimens(path string, tmsp []fuse.Timespec) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Utimens", path, storage, start, errc, "")
	}()
	if storage == "remote" {
		errc = fs.remote.Utimens(path, tmsp)
		fs.log.Trace("Filescomfs: Utimens: updating times remotely: path=%v, tmsp=%v, errc=%v", path, tmsp, errc)
		return errc
	}
	errc = fs.local.Utimens(path, tmsp)
	fs.log.Trace("Filescomfs: Utimens: updating times locally: path=%v, tmsp=%v, errc=%v", path, tmsp, errc)
	return errc
}

func (fs *Filescomfs) Create(path string, flags int, mode uint32) (errc int, fh uint64) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	fuseFlags := ff.NewFuseFlags(flags)
	defer func() {
		fs.logMountCallback("Create", path, storage, start, errc, "flags=%v mode=%o fh=%d", fuseFlags, mode, fh)
	}()
	if storage == "remote" {
		errc, fh = fs.remote.Create(path, flags, mode)
		fs.log.Trace("Filescomfs: Create: creating file remotely: path=%v, flags=%v, mode=%v, errc=%v, fh=%v", path, flags, mode, errc, fh)
		return errc, fh
	}
	errc, fh = fs.local.Create(path, flags, mode)
	fs.log.Trace("Filescomfs: Create: creating file locally: path=%v, flags=%v, mode=%v, errc=%v, fh=%v", path, flags, mode, errc, fh)
	return errc, fh
}

func (fs *Filescomfs) Open(path string, flags int) (errc int, fh uint64) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	fuseFlags := ff.NewFuseFlags(flags)
	defer func() {
		fs.logMountCallback("Open", path, storage, start, errc, "flags=%v fh=%d", fuseFlags, fh)
	}()
	if storage == "remote" {
		errc, fh = fs.remote.Open(path, flags)
		fs.log.Trace("Filescomfs: Open: opening file remotely: path=%v, flags=%v, errc=%v, fh=%v", path, flags, errc, fh)
		return errc, fh
	}
	errc, fh = fs.local.Open(path, flags)
	fs.log.Trace("Filescomfs: Open: opening file locally: path=%v, flags=%v, errc=%v, fh=%v", path, flags, errc, fh)
	return errc, fh
}

func (fs *Filescomfs) Getattr(path string, stat *fuse.Stat_t, fh uint64) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Getattr", path, storage, start, errc, "fh=%d", fh)
	}()
	if storage == "remote" {
		fs.log.Trace("Filescomfs: Getattr: calling remote getattr: path=%v, fh=%v", path, fh)
		errc = fs.remote.Getattr(path, stat, fh)
		fs.log.Trace("Filescomfs: Getattr: remote getattr returned: path=%v, fh=%v, errc=%v, stat=%s", path, fh, errc, formatFuseStat(stat))
		return errc
	}
	fs.log.Trace("Filescomfs: Getattr: calling local getattr: path=%v, fh=%v", path, fh)
	errc = fs.local.Getattr(path, stat, fh)
	fs.log.Trace("Filescomfs: Getattr: local getattr returned: path=%v, fh=%v, errc=%v, stat=%s", path, fh, errc, formatFuseStat(stat))
	return errc
}

func (fs *Filescomfs) Truncate(path string, size int64, fh uint64) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Truncate", path, storage, start, errc, "size=%d fh=%d", size, fh)
	}()
	if storage == "remote" {
		errc = fs.remote.Truncate(path, size, fh)
		fs.log.Trace("Filescomfs: Truncate: truncating file remotely: path=%v, size=%v, fh=%v, errc=%v", path, size, fh, errc)
		return errc
	}
	errc = fs.local.Truncate(path, size, fh)
	fs.log.Trace("Filescomfs: Truncate: truncating file locally: path=%v, size=%v, fh=%v, errc=%v", path, size, fh, errc)
	return errc
}

func (fs *Filescomfs) Read(path string, buff []byte, ofst int64, fh uint64) (n int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Read", path, storage, start, n, "offset=%d bytes_requested=%d fh=%d", ofst, len(buff), fh)
	}()
	if storage == "remote" {
		n = fs.remote.Read(path, buff, ofst, fh)
		fs.log.Trace("Filescomfs: Read: reading file remotely: path=%v, ofst=%v, fh=%v, len(buff)=%v, n=%d", path, ofst, fh, len(buff), n)
		return n
	}
	n = fs.local.Read(path, buff, ofst, fh)
	fs.log.Trace("Filescomfs: Read: reading file locally: path=%v, ofst=%v, fh=%v, len(buff)=%v, n=%v", path, ofst, fh, len(buff), n)
	return n
}

func (fs *Filescomfs) Write(path string, buff []byte, ofst int64, fh uint64) (n int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Write", path, storage, start, n, "offset=%d bytes_requested=%d fh=%d", ofst, len(buff), fh)
	}()
	if storage == "remote" {
		n = fs.remote.Write(path, buff, ofst, fh)
		fs.log.Trace("Filescomfs: Write: writing file remotely: path=%v, ofst=%v, fh=%v, len(buff)=%v, n=%v", path, ofst, fh, len(buff), n)
		return n
	}
	n = fs.local.Write(path, buff, ofst, fh)
	fs.log.Trace("Filescomfs: Write: writing file locally: path=%v, ofst=%v, fh=%v, len(buff)=%v, n=%v", path, ofst, fh, len(buff), n)
	return n
}

func (fs *Filescomfs) Release(path string, fh uint64) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Release", path, storage, start, errc, "fh=%d", fh)
	}()
	if deletedPath, ok := fs.hiddenPaths.Load(path); ok {
		errc = fs.remote.Release(deletedPath.(string), fh)
		fs.log.Trace("Filescomfs: Release: releasing deleted file remotely: path=%v, deleted_path=%v, fh=%v, errc=%v", path, deletedPath, fh, errc)
		return errc
	}
	if storage == "remote" {
		errc = fs.remote.Release(path, fh)
		fs.log.Trace("Filescomfs: Release: releasing file remotely: path=%v, fh=%v, errc=%v", path, fh, errc)
		return errc
	}
	errc = fs.local.Release(path, fh)
	fs.log.Trace("Filescomfs: Release: releasing file locally: path=%v, fh=%v, errc=%v", path, fh, errc)
	return errc
}

func (fs *Filescomfs) Opendir(path string) (errc int, fh uint64) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Opendir", path, storage, start, errc, "fh=%d", fh)
	}()
	if storage == "remote" {
		errc, fh = fs.remote.Opendir(path)
		fs.log.Trace("Filescomfs: Opendir: opening directory remotely: path=%v, errc=%v, fh=%v", path, errc, fh)
		return errc, fh
	}
	errc, fh = fs.local.Opendir(path)
	fs.log.Trace("Filescomfs: Opendir: opening directory locally: path=%v, errc=%v, fh=%v", path, errc, fh)
	return errc, fh
}

func (fs *Filescomfs) Readdir(path string,
	fill func(name string, stat *fuse.Stat_t, ofst int64) bool,
	ofst int64,
	fh uint64) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Readdir", path, storage, start, errc, "offset=%d fh=%d", ofst, fh)
	}()
	if storage == "remote" {
		errc = fs.remote.Readdir(path, fill, ofst, fh)
		fs.log.Trace("Filescomfs: Readdir: reading directory remotely: path=%v, ofst=%v, fh=%v, errc=%v", path, ofst, fh, errc)
		return errc
	}
	errc = fs.local.Readdir(path, fill, ofst, fh)
	fs.log.Trace("Filescomfs: Readdir: reading directory locally: path=%v, ofst=%v, fh=%v, errc=%v", path, ofst, fh, errc)
	return errc
}

func (fs *Filescomfs) Releasedir(path string, fh uint64) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Releasedir", path, storage, start, errc, "fh=%d", fh)
	}()
	if storage == "remote" {
		errc = fs.remote.Releasedir(path, fh)
		fs.log.Trace("Filescomfs: Releasedir: releasing directory remotely: path=%v, fh=%v, errc=%v", path, fh, errc)
		return errc
	}
	errc = fs.local.Releasedir(path, fh)
	fs.log.Trace("Filescomfs: Releasedir: releasing directory locally: path=%v, fh=%v, errc=%v", path, fh, errc)
	return errc
}

func (fs *Filescomfs) Chmod(path string, mode uint32) (errc int) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(path) {
		errc = fs.remote.Chmod(path, mode)
		fs.log.Trace("Filescomfs: Chmod: changing mode remotely: path=%v, mode=%v, errc=%v", path, mode, errc)
		return errc
	}
	errc = fs.local.Chmod(path, mode)
	fs.log.Trace("Filescomfs: Chmod: changing mode locally: path=%v, mode=%v, errc=%v", path, mode, errc)
	return errc
}

func (fs *Filescomfs) Fsync(path string, datasync bool, fh uint64) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Fsync", path, storage, start, errc, "datasync=%t fh=%d", datasync, fh)
	}()
	if storage == "remote" {
		errc = fs.remote.Fsync(path, datasync, fh)
		fs.log.Trace("Filescomfs: Fsync: syncing file remotely: path=%v, datasync=%v, fh=%v, errc=%v", path, datasync, fh, errc)
		return errc
	}
	errc = fs.local.Fsync(path, datasync, fh)
	fs.log.Trace("Filescomfs: Fsync: syncing file locally: path=%v, datasync=%v, fh=%v, errc=%v", path, datasync, fh, errc)
	return errc
}

func (fs *Filescomfs) isStoredRemotely(path string) bool {
	switch {
	case path == "/":
		return true
	case fs.isIgnoreFile(path), fs.isLockFile(path):
		return fs.isOnStorage(path)
	default:
		return true
	}
}

// isOnStorage reports whether the storage has path, a name whose new files
// stay on this computer: a storage listing showed it, or a rename put it there.
// A name this computer doesn't have is looked up in its folder's listing, so a
// file opened by its path is found before its folder is listed.
func (fs *Filescomfs) isOnStorage(path string) bool {
	if _, ok := fs.vfs.fetch(path); ok {
		return true
	}
	if fs.local.exists(path) {
		return false
	}
	if fs.remote.loadParent(path) != 0 {
		return false
	}
	_, ok := fs.vfs.fetch(path)
	return ok
}

func (fs *Filescomfs) isStoredLocally(path string) bool {
	return !fs.isStoredRemotely(path)
}

func (fs *Filescomfs) isIgnoreFile(path string) bool {
	if fs.ignore == nil {
		return false
	}
	return fs.ignore.MatchesPath(path)
}

func (fs *Filescomfs) isLockFile(path string) bool {
	return isMsOfficeOwnerFile(path) && !fs.disableLocking
}

func getStat(info fsNodeInfo, stat *fuse.Stat_t, uid uint32, gid uint32) *fuse.Stat_t {
	if stat == nil {
		stat = &fuse.Stat_t{}
	}

	if info.nodeType == nodeTypeDir {
		mode := uint32(0755)
		if info.hasKnownRemotePermissions() && !info.isWritable() {
			mode = 0555
		}
		stat.Mode = platformFileMode(fuse.S_IFDIR | mode)
	} else {
		mode := uint32(0644)
		if info.hasKnownRemotePermissions() && !info.isWritable() {
			mode = 0444
		}
		stat.Mode = platformFileMode(fuse.S_IFREG | mode)
	}

	stat.Size = info.size
	stat.Mtim = fuse.NewTimespec(info.modTime.UTC())
	if !info.creationTime.IsZero() {
		btime := fuse.NewTimespec(info.creationTime.UTC())
		stat.Birthtim = btime
	}
	stat.Ctim = stat.Mtim
	stat.Atim = stat.Mtim
	if info.uid != 0 {
		stat.Uid = info.uid
	} else {
		stat.Uid = uid
	}
	if info.gid != 0 {
		stat.Gid = info.gid
	} else {
		stat.Gid = gid
	}
	stat.Nlink = 1

	return stat
}

func formatFuseStat(stat *fuse.Stat_t) string {
	if stat == nil {
		return "<nil>"
	}
	return fmt.Sprintf(
		"{Mode:%#o Size:%d Uid:%d Gid:%d Atim:%v Mtim:%v Ctim:%v Birthtim:%v Nlink:%d Ino:%d}",
		stat.Mode,
		stat.Size,
		stat.Uid,
		stat.Gid,
		stat.Atim.Time(),
		stat.Mtim.Time(),
		stat.Ctim.Time(),
		stat.Birthtim.Time(),
		stat.Nlink,
		stat.Ino,
	)
}

func isFolderNotEmpty(err error) bool {
	return errors.Is(err, files_sdk.ErrFolderNotEmpty)
}

// Mknod creates a file node.
func (fs *Filescomfs) Mknod(path string, mode uint32, dev uint64) (errc int) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(path) {
		errc = fs.remote.Mknod(path, mode, dev)
		fs.log.Trace("Filescomfs: Mknod: creating node remotely: path=%v, mode=%v, dev=%v, errc=%v", path, mode, dev, errc)
		return errc
	}
	errc = fs.local.Mknod(path, mode, dev)
	fs.log.Trace("Filescomfs: Mknod: creating node locally: path=%v, mode=%v, dev=%v, errc=%v", path, mode, dev, errc)
	return errc
}

// Link creates a hard link to a file.
func (fs *Filescomfs) Link(oldpath string, newpath string) (errc int) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(newpath) {
		errc = fs.remote.Link(oldpath, newpath)
		fs.log.Trace("Filescomfs: Link: creating hard link remotely: oldpath=%v, newpath=%v, errc=%v", oldpath, newpath, errc)
		return errc
	}
	errc = fs.local.Link(oldpath, newpath)
	fs.log.Trace("Filescomfs: Link: creating hard link locally: oldpath=%v, newpath=%v, errc=%v", oldpath, newpath, errc)
	return errc
}

// Symlink creates a symbolic link.
func (fs *Filescomfs) Symlink(target string, newpath string) (errc int) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(newpath) {
		errc = fs.remote.Symlink(target, newpath)
		fs.log.Trace("Filescomfs: Symlink: creating symlink remotely: target=%v, newpath=%v, errc=%v", target, newpath, errc)
		return errc
	}
	errc = fs.local.Symlink(target, newpath)
	fs.log.Trace("Filescomfs: Symlink: creating symlink locally: target=%v, newpath=%v, errc=%v", target, newpath, errc)
	return errc
}

// Readlink reads the target of a symbolic link.
func (fs *Filescomfs) Readlink(path string) (errc int, target string) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(path) {
		errc, target = fs.remote.Readlink(path)
		fs.log.Trace("Filescomfs: Readlink: reading symlink remotely: path=%v, errc=%v, target=%v", path, errc, target)
		return errc, target
	}
	errc, target = fs.local.Readlink(path)
	fs.log.Trace("Filescomfs: Readlink: reading symlink locally: path=%v, errc=%v, target=%v", path, errc, target)
	return errc, target
}

// Chown changes the owner and group of a file.
func (fs *Filescomfs) Chown(path string, uid uint32, gid uint32) (errc int) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(path) {
		errc = fs.remote.Chown(path, uid, gid)
		fs.log.Trace("Filescomfs: Chown: changing owner/group remotely: path=%v, uid=%v, gid=%v, errc=%v", path, uid, gid, errc)
		return errc
	}
	errc = fs.local.Chown(path, uid, gid)
	fs.log.Trace("Filescomfs: Chown: changing owner/group locally: path=%v, uid=%v, gid=%v, errc=%v", path, uid, gid, errc)
	return errc
}

// Access checks file access permissions.
func (fs *Filescomfs) Access(path string, mask uint32) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Access", path, storage, start, errc, "mask=%d", mask)
	}()
	if storage == "remote" {
		errc = fs.remote.Access(path, mask)
		fs.log.Trace("Filescomfs: Access: checking access remotely: path=%v, mask=%v, errc=%v", path, mask, errc)
		return errc
	}
	errc = fs.local.Access(path, mask)
	fs.log.Trace("Filescomfs: Access: checking access locally: path=%v, mask=%v, errc=%v", path, mask, errc)
	return errc
}

// Flush flushes cached file data.
func (fs *Filescomfs) Flush(path string, fh uint64) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Flush", path, storage, start, errc, "fh=%d", fh)
	}()
	if storage == "remote" {
		errc = fs.remote.Flush(path, fh)
		fs.log.Trace("Filescomfs: Flush: flushing file remotely: path=%v, fh=%v, errc=%v", path, fh, errc)
		return errc
	}
	errc = fs.local.Flush(path, fh)
	fs.log.Trace("Filescomfs: Flush: flushing file locally: path=%v, fh=%v, errc=%v", path, fh, errc)
	return errc
}

// Fsyncdir synchronizes directory contents.
func (fs *Filescomfs) Fsyncdir(path string, datasync bool, fh uint64) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Fsyncdir", path, storage, start, errc, "datasync=%t fh=%d", datasync, fh)
	}()
	if storage == "remote" {
		errc = fs.remote.Fsyncdir(path, datasync, fh)
		fs.log.Trace("Filescomfs: Fsyncdir: syncing directory remotely: path=%v, datasync=%v, fh=%v, errc=%v", path, datasync, fh, errc)
		return errc
	}
	errc = fs.local.Fsyncdir(path, datasync, fh)
	fs.log.Trace("Filescomfs: Fsyncdir: syncing directory locally: path=%v, datasync=%v, fh=%v, errc=%v", path, datasync, fh, errc)
	return errc
}

// Getxattr gets extended attributes.
func (fs *Filescomfs) Getxattr(path string, name string) (errc int, value []byte) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Getxattr", path, storage, start, errc, "name=%q value_len=%d", name, len(value))
	}()
	if storage == "remote" {
		errc, value = fs.remote.Getxattr(path, name)
		fs.log.Trace("Filescomfs: Getxattr: getting xattr remotely: path=%v, name=%v, errc=%v, valueLen=%v", path, name, errc, len(value))
		return errc, value
	}
	errc, value = fs.local.Getxattr(path, name)
	fs.log.Trace("Filescomfs: Getxattr: getting xattr locally: path=%v, name=%v, errc=%v, valueLen=%v", path, name, errc, len(value))
	return errc, value
}

// Setxattr sets extended attributes.
func (fs *Filescomfs) Setxattr(path string, name string, value []byte, flags int) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Setxattr", path, storage, start, errc, "name=%q flags=%d value_len=%d", name, flags, len(value))
	}()
	if storage == "remote" {
		errc = fs.remote.Setxattr(path, name, value, flags)
		fs.log.Trace("Filescomfs: Setxattr: setting xattr remotely: path=%v, name=%v, flags=%v, valueLen=%v, errc=%v", path, name, flags, len(value), errc)
		return errc
	}
	errc = fs.local.Setxattr(path, name, value, flags)
	fs.log.Trace("Filescomfs: Setxattr: setting xattr locally: path=%v, name=%v, flags=%v, valueLen=%v, errc=%v", path, name, flags, len(value), errc)
	return errc
}

// Removexattr removes extended attributes.
func (fs *Filescomfs) Removexattr(path string, name string) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Removexattr", path, storage, start, errc, "name=%q", name)
	}()
	if storage == "remote" {
		errc = fs.remote.Removexattr(path, name)
		fs.log.Trace("Filescomfs: Removexattr: removing xattr remotely: path=%v, name=%v, errc=%v", path, name, errc)
		return errc
	}
	errc = fs.local.Removexattr(path, name)
	fs.log.Trace("Filescomfs: Removexattr: removing xattr locally: path=%v, name=%v, errc=%v", path, name, errc)
	return errc
}

// Listxattr lists extended attributes.
func (fs *Filescomfs) Listxattr(path string, fill func(name string) bool) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	defer func() {
		fs.logMountCallback("Listxattr", path, storage, start, errc, "")
	}()
	if storage == "remote" {
		errc = fs.remote.Listxattr(path, fill)
		fs.log.Trace("Filescomfs: Listxattr: listing xattr remotely: path=%v, errc=%v", path, errc)
		return errc
	}
	errc = fs.local.Listxattr(path, fill)
	fs.log.Trace("Filescomfs: Listxattr: listing xattr locally: path=%v, errc=%v", path, errc)
	return errc
}

// CreateEx is similar to Create except that it allows direct manipulation of the FileInfo_t struct.
func (fs *Filescomfs) CreateEx(path string, mode uint32, fi *fuse.FileInfo_t) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	fs.log.Trace("Filescomfs: CreateEx: path=%v, mode=%v, fi=%v", path, mode, fi)
	fuseFlags := ff.NewFuseFlags(fi.Flags)
	var fh uint64
	defer func() {
		fs.logMountCallback("CreateEx", path, storage, start, errc, "mode=%o flags=%v fh=%d", mode, fuseFlags, fh)
	}()
	if fuseFlags.IsCreate() {
		errc, fh = fs.Create(path, fi.Flags, mode)
		fs.log.Trace("Filescomfs: CreateEx: created file: path=%v, mode=%v, flags=%v, errc=%v, fh=%v", path, mode, fi.Flags, errc, fh)
	} else {
		errc, fh = fs.Open(path, fi.Flags)
		fs.log.Trace("Filescomfs: CreateEx: opened file: path=%v, mode=%v, flags=%v, errc=%v, fh=%v", path, mode, fi.Flags, errc, fh)
	}
	fi.Fh = uint64(fh)
	return errc
}

// OpenEx is similar to Open except that it allows direct manipulation of the FileInfo_t struct.
func (fs *Filescomfs) OpenEx(path string, fi *fuse.FileInfo_t) (errc int) {
	defer logPanics(fs.log)
	start := time.Now()
	storage := fs.storageForPath(path)
	fuseFlags := ff.NewFuseFlags(fi.Flags)
	var fh uint64
	defer func() {
		fs.logMountCallback("OpenEx", path, storage, start, errc, "flags=%v fh=%d", fuseFlags, fh)
	}()
	fs.log.Trace("Filescomfs: OpenEx: path=%v, fi=%v", path, fi)
	errc, fh = fs.Open(path, fi.Flags)
	fs.log.Trace("Filescomfs: OpenEx: opened file: path=%v, flags=%v, errc=%v, fh=%v", path, fi.Flags, errc, fh)
	fi.Fh = uint64(fh)
	return errc
}

// Getpath allows a case-insensitive file system to report the correct case of a file path.
func (fs *Filescomfs) Getpath(path string, fh uint64) (errc int, result string) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(path) {
		errc, result = fs.remote.Getpath(path, fh)
		fs.log.Trace("Filescomfs: Getpath: getting path remotely: path=%v, fh=%v, errc=%v, result=%v", path, fh, errc, result)
		return errc, result
	}
	errc, result = fs.local.Getpath(path, fh)
	fs.log.Trace("Filescomfs: Getpath: getting path locally: path=%v, fh=%v, errc=%v, result=%v", path, fh, errc, result)
	return errc, result
}

// Chflags changes the BSD file flags (Windows file attributes).
func (fs *Filescomfs) Chflags(path string, flags uint32) (errc int) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(path) {
		errc = fs.remote.Chflags(path, flags)
		fs.log.Trace("Filescomfs: Chflags: changing flags remotely: path=%v, flags=%v, errc=%v", path, flags, errc)
		return errc
	}
	errc = fs.local.Chflags(path, flags)
	fs.log.Trace("Filescomfs: Chflags: changing flags locally: path=%v, flags=%v, errc=%v", path, flags, errc)
	return errc
}

// Setcrtime changes the file creation (birth) time.
func (fs *Filescomfs) Setcrtime(path string, tmsp fuse.Timespec) (errc int) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(path) {
		errc = fs.remote.Setcrtime(path, tmsp)
		fs.log.Trace("Filescomfs: Setcrtime: setting creation time remotely: path=%v, tmsp=%v, errc=%v", path, tmsp, errc)
		return errc
	}
	errc = fs.local.Setcrtime(path, tmsp)
	fs.log.Trace("Filescomfs: Setcrtime: setting creation time locally: path=%v, tmsp=%v, errc=%v", path, tmsp, errc)
	return errc
}

// Setchgtime changes the file change (ctime) time.
func (fs *Filescomfs) Setchgtime(path string, tmsp fuse.Timespec) (errc int) {
	defer logPanics(fs.log)
	if fs.isStoredRemotely(path) {
		errc = fs.remote.Setchgtime(path, tmsp)
		fs.log.Trace("Filescomfs: Setchgtime: setting change time remotely: path=%v, tmsp=%v, errc=%v", path, tmsp, errc)
		return errc
	}
	errc = fs.local.Setchgtime(path, tmsp)
	fs.log.Trace("Filescomfs: Setchgtime: setting change time locally: path=%v, tmsp=%v, errc=%v", path, tmsp, errc)
	return errc
}
