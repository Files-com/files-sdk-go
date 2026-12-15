//go:build linux || windows

// Package fsmount provides functionality to mount a Files.com file system using FUSE.
package fsmount

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	api_key "github.com/Files-com/files-sdk-go/v3/apikey"
	"github.com/Files-com/files-sdk-go/v3/fsmount/events"
	dc "github.com/Files-com/files-sdk-go/v3/fsmount/internal/cache/disk"
	mc "github.com/Files-com/files-sdk-go/v3/fsmount/internal/cache/mem"
	"github.com/Files-com/files-sdk-go/v3/fsmount/internal/preflight"
	"github.com/hashicorp/go-retryablehttp"

	"github.com/Files-com/files-sdk-go/v3/ignore"
	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/Files-com/files-sdk-go/v3/lib/privatefile"
	"github.com/winfsp/cgofuse/fuse"

	"github.com/Files-com/files-sdk-go/v3/fsmount/internal/log"
	gogitignore "github.com/sabhiram/go-gitignore"
)

const (
	// DefaultWriteConcurrency is the default number of concurrent file parts to upload.
	DefaultWriteConcurrency = 50

	// DefaultCacheTTL is the default cache TTL for the file system metadata.
	DefaultCacheTTL = 5 * time.Second

	// DefaultVolumeName is the default volume name for the file system.
	DefaultVolumeName = "Files.com"

	// DefaultFileSystemName is the default name of the file system.
	DefaultFileSystemName = "Files.com"

	// DefaultUNCServerName is the default server name of the UNC path. [Windows only]
	DefaultUNCServerName = "Files"

	// DefaultDebugFuseLog is the default path to the fuse debug log. [Windows only]
	DefaultDebugFuseLog = "fuse.log"

	// DefaultMountStartupTimeout is the default maximum time to wait for FUSE to initialize the file system.
	DefaultMountStartupTimeout = 30 * time.Second

	// mountAbortWaitTimeout is the maximum time to wait synchronously for cgofuse to exit after an abort.
	mountAbortWaitTimeout = 5 * time.Second
)

// MountParams contains the parameters for mounting a Files.com file system using FUSE.
type MountParams struct {
	// Optional when ProviderBackend is set. Files.com API mounts still require
	// a usable API configuration.
	Config *files_sdk.Config
	// CheckDownloadModificationTime overrides Config for this mount; nil inherits its default-enabled value.
	// The mount snapshots it before any read handles or download streams begin.
	CheckDownloadModificationTime *bool

	// Optional. When set, fsmount talks to this backend instead of the Files.com API.
	// This is intended for direct provider mounts implemented by the caller.
	ProviderBackend ProviderBackend

	// Path to mount the file system.
	//
	// Optional on Windows. If provided, this is expected to be a drive letter
	// followed by a colon (e.g. "Z:"). If not specified, the letter closest to
	// the end of the Latin alphabet that is not already in use will be chosen.
	//
	// Required on Linux, this is the path to the directory to mount (e.g. "/mnt/files").
	MountPoint string

	// UseDefaultMountPoint enables fallback behavior on Windows. If true and the specified
	// MountPoint is invalid or already in use, the system will automatically search for
	// an available drive letter from Z: to D:. Defaults to false.
	UseDefaultMountPoint bool

	// Optional. Path to a temporary directory for storing OS metadata and other files that
	// don't belong on Files.com. The full list of patterns is available in the ignore package:
	// https://github.com/Files-com/files-sdk-go/tree/master/ignore/data
	//
	// The mount stores its files in a private subdirectory it creates inside this directory
	// (or inside the OS-specific temporary directory if not specified) and removes that
	// subdirectory when it is unmounted. Only the current user can read the subdirectory;
	// the directory given here is left as it is. It must not be writable by other users,
	// because they could then replace the mount's private storage.
	TmpFsPath string

	// Optional. Volume name to display in the system file browser. On Windows, this is also
	// used as the share name for the UNC path. Defaults to "Files.com".
	VolumeName string

	// Optional. Name of the file system. It is the file system type on Windows and the
	// mount source on Linux, and it names the mount's temporary folder and log messages.
	// Defaults to "Files.com".
	FileSystemName string

	// Optional. On Windows, the server name of the UNC path, as in \\<UNCServerName>\<VolumeName>.
	// Defaults to "Files".
	UNCServerName string

	// Optional. On Windows, disables the volume prefix mount option. If set to true, the --VolumePrefix
	// option will not be used when starting the mount.
	// Defaults to false.
	DisableMountVolumePrefix bool

	// Optional. On Windows, the access control list of every file and folder, in SDDL format,
	// such as "D:P(A;;FA;;;WD)" for full access to everyone. When empty, only the user who
	// mounted the file system can open its files.
	FileSecurity string

	// Optional. On Linux, lets every user of the computer open the files (the allow_other
	// mount option), with the same access as the user who mounted the file system, who
	// owns every file. Only root can use it, unless /etc/fuse.conf has user_allow_other.
	AllowOther bool

	// Optional. Files.com path to mount as the root of the file system. Defaults to the site root.
	Root string

	// Optional. Number of concurrent file parts to upload. Defaults to 50.
	WriteConcurrency int

	// Optional. Cache TTL for the file system metadata. Defaults to 5 seconds.
	CacheTTL time.Duration

	// Optional. Disable use of Files.com locks when writing files. Defaults to false.
	DisableLocking bool

	// Optional. List of patterns to ignore when creating files and directories. Defaults to
	// OS-specific defaults. To ignore no patterns, pass an empty slice.
	IgnorePatterns []string

	// Optional. If set to true, will initialize fuse configured to provide extra debug information.
	// Defaults to false.
	DebugFuse bool

	// Optional. Maximum time to wait for FUSE to initialize the file system before Mount returns an error.
	// Defaults to 30 seconds when unset or non-positive.
	MountStartupTimeout time.Duration

	// Optional. The path to the fuse debug log. Only used if DebugFuse is set to true.
	// Defaults to fuse.log [Windows only]
	DebugFuseLog string

	// DiskCacheEnabled determines whether to use a disk-based cache for file data.
	// If false, an in-memory cache will be used instead.
	DiskCacheEnabled bool

	// DiskCachePath specifies the file system directory where disk cache data is stored.
	// The directory must be writable and have sufficient space for the cache.
	//
	// The directory itself is left as it is; the cache keeps everything it stores in
	// subdirectories that only the current user can read. The directory, and the
	// directories above it, must not be writable by other users, because they could
	// then replace the cache's private storage.
	//
	// The directory belongs to one storage and remote root. Files kept offline, and
	// saves that couldn't reach the storage, are kept there and uploaded when the
	// drive mounts again, so mounting other storage with the same directory would
	// upload them there. Without a directory, a default one named after the mount
	// point is used, and saves aren't kept across restarts.
	//
	// Ignored if DiskCacheEnabled is set to false
	DiskCachePath string

	// DiskCacheParams contains the configuration parameters for the disk cache.
	//
	// Ignored if DiskCacheEnabled is set to false
	DiskCacheParams CacheParams

	// MemoryCacheParams contains the configuration parameters for the in-memory cache.
	//
	// Ignored if DiskCacheEnabled is set to true
	MemoryCacheParams CacheParams

	EventPublisher events.EventPublisher
}

// CacheParams defines the configuration parameters for the file system cache.
// It controls cache behavior including capacity limits, timing settings, and storage location.
type CacheParams struct {
	// CapacityBytes specifies the maximum size of the cache in bytes.
	// When this limit is reached, older entries will be evicted to make room for new ones.
	CapacityBytes int64

	// MaintenanceInterval defines how frequently cache maintenance tasks run,
	// such as cleaning up expired entries and enforcing capacity limits.
	MaintenanceInterval time.Duration

	// MaxAge specifies the maximum duration a cache entry can exist
	// before it is considered stale and eligible for eviction.
	MaxAge time.Duration

	// MaxFileCount limits the total number of files that can be stored in the cache.
	// When this limit is reached, older files will be removed to accommodate new ones.
	MaxFileCount int64
}

var (
	// the registry of active mount hosts
	mntRegistry *mountRegistry

	// mutex to ensure only one mount operation is happening at a time
	mountMu sync.Mutex
)

// Mount initializes a Files.com file system and mounts it using FUSE.
func Mount(params MountParams) (*Host, error) {
	// only allow one mount operation at a time, to avoid multiple mounts
	// attempting to use the same mount point
	mountMu.Lock()
	defer mountMu.Unlock()

	if params.Config == nil {
		params.Config = &files_sdk.Config{}
	}
	logger := lib.NewLeveledLogger(params.Config.Logger)

	params.Config.Client = retriableClientWithHTTP2()

	if params.ProviderBackend != nil {
		params.DisableLocking = true
	} else {
		// make sure the API key is valid before attempting to mount
		apiKeyClient := &api_key.Client{Config: *params.Config}
		_, err := apiKeyClient.FindCurrent()
		if err != nil {
			return nil, err
		}
	}

	if mntRegistry == nil {
		mntRegistry = newRegistry(logger)

		// if the binary is built with the 'filescomfs_debug' tag
		//   start the debug server to allow for pprof profiling and other debug endpoints
		//   the listen address and port can be configured using the 'FILESCOMFS_DEBUG_PPROF_HOST'
		//   and 'FILESCOMFS_DEBUG_PPROF_PORT' environment variables, respectively. If not set, the
		//   default is 'localhost:6060'. If the debug server is already running, this is a no-op.
		// if the binary is not built with the 'filescomfs_debug' tag
		//   this is a no-op and the debug server will not be started
		mntRegistry.startPprof()
	}

	fs, err := newFs(params, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create file system: %w", err)
	}
	// test that the fs can list the root
	if err := fs.Validate(); err != nil {
		fs.Destroy()
		return nil, err
	}

	// get the platform specific mount options
	opts := mountOpts(params)

	// test that the fuse library can be loaded
	if err := preflight.LoadFuse(); err != nil {
		return nil, err
	}

	// Create the file system host and mount it
	fuseHost := fuse.NewFileSystemHost(fs)
	fuseHost.SetCapReaddirPlus(true)

	mountErr := make(chan error, 1)
	mountStarted := make(chan struct{})
	go func() {
		close(mountStarted)
		defer func() {
			if r := recover(); r != nil {
				err := fmt.Errorf("failed to mount file system at %s: %v", fs.mountPoint, r)
				fs.log.Error(err.Error())
				mntRegistry.remove(fs.mountPoint)
				mountErr <- err
			}
		}()

		mounted := fuseHost.Mount(fs.mountPoint, opts)
		if !mounted {
			err := fmt.Errorf("failed to mount file system at %s", fs.mountPoint)
			fs.log.Error(err.Error())
			mntRegistry.remove(fs.mountPoint)
			mountErr <- err
			return
		}
		mountErr <- nil
	}()

	<-mountStarted
	startupTimeout := mountStartupTimeout(params)
	startupTimer := time.NewTimer(startupTimeout)
	defer startupTimer.Stop()

	select {
	case <-fs.mountReady:
		select {
		case err := <-mountErr:
			if err != nil {
				fs.Destroy()
				return nil, err
			}
			fs.Destroy()
			return nil, fmt.Errorf("mount exited shortly after becoming ready at %s", fs.mountPoint)
		default:
		}
	case err := <-mountErr:
		if err != nil {
			fs.Destroy()
			return nil, err
		}
		fs.Destroy()
		return nil, fmt.Errorf("mount exited during startup at %s", fs.mountPoint)
	case <-startupTimer.C:
		abortMountStartup(fuseHost, fs, mountErr)
		return nil, fmt.Errorf("timed out waiting for file system mount at %s", fs.mountPoint)
	}

	host, err := mntRegistry.add(fs.mountPoint, &Host{
		fuseHost: fuseHost,
		fs:       fs,
	})
	if err != nil {
		abortMountStartup(fuseHost, fs, mountErr)
		return nil, err
	}

	return host, nil
}

func abortMountStartup(fuseHost *fuse.FileSystemHost, fs *Filescomfs, mountErr <-chan error) {
	fuseHost.Unmount()
	if waitForMountExit(mountErr, mountAbortWaitTimeout) {
		fs.log.Debug("Aborted file system mount startup at %s", fs.mountPoint)
		fs.Destroy()
		return
	}

	fs.log.Error("Timed out waiting for file system mount at %s to exit after abort", fs.mountPoint)
	go destroyAfterMountExit(fuseHost, fs, mountErr)
}

func waitForMountExit(mountErr <-chan error, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-mountErr:
		return true
	case <-timer.C:
		return false
	}
}

func destroyAfterMountExit(fuseHost *fuse.FileSystemHost, fs *Filescomfs, mountErr <-chan error) {
	select {
	case <-mountErr:
	case <-fs.mountReady:
		// Init may have raced with the first Unmount, so re-issue it and wait for cgofuse to exit.
		fuseHost.Unmount()
		<-mountErr
	}
	fs.Destroy()
}

func mountStartupTimeout(params MountParams) time.Duration {
	if params.MountStartupTimeout > 0 {
		return params.MountStartupTimeout
	}
	return DefaultMountStartupTimeout
}

// TODO: remove if/when the entire SDK has http2 configured by default
func retriableClientWithHTTP2() *retryablehttp.Client {
	retriableClient := lib.DefaultRetryableHttp(nil)
	pooledTransport := lib.DefaultPooledTransport()
	pooledTransport.Transport.ForceAttemptHTTP2 = true
	retriableClient.HTTPClient = &http.Client{Transport: pooledTransport}
	return retriableClient
}

func newFs(params MountParams, logger lib.LeveledLogger) (*Filescomfs, error) {
	// return early if config is nil or the mount point can't
	// be determined
	if params.Config == nil {
		return nil, fmt.Errorf("config is required")
	}
	// the mountPoint function is platform specific
	mountPoint, err := mountPoint(params.MountPoint, params.UseDefaultMountPoint)
	if err != nil {
		return nil, err
	}
	params.MountPoint = mountPoint

	if params.Root == "" {
		params.Root = "/"
	}

	tmpRoot, err := tmpFsPath(params.TmpFsPath)
	if err != nil {
		return nil, err
	}
	storage, err := newMountStorage(tmpRoot, params.fileSystemName())
	if err != nil {
		return nil, err
	}
	// Everything below is torn down with the file system; until it exists, remove the
	// storage here so a failed mount leaves nothing behind.
	fs, err := newFsWithStorage(params, storage, logger)
	if err != nil {
		storage.remove()
		return nil, err
	}
	return fs, nil
}

func newFsWithStorage(params MountParams, storage mountStorage, logger lib.LeveledLogger) (*Filescomfs, error) {
	params.TmpFsPath = storage.local

	// newCache creates either a disk or memory cache based on if the mount parameters
	// have disk caching enabled or disabled.
	cache, err := newCache(params, logger)
	if err != nil {
		return nil, err
	}

	// The Filescomfs, RemoteFs, and LocalFs all share a single virtualfs instance to manage the
	// in-memory representation of the file system. This allows for consistent state management and
	// caching across the different file system implementations.
	vfs := newVirtualfs(params, logger)

	remotefs, err := newRemoteFs(params, vfs, logger, cache)
	if err != nil {
		cache.Close()
		return nil, fmt.Errorf("failed to create remote file system: %w", err)
	}
	// Without the disk cache, working copies stay in the mount's private storage.
	if remotefs.writeSessionDir == "" {
		remotefs.writeSessionDir = storage.write
	}

	localfs := newLocalFs(params, vfs, logger)

	// create the Filescomfs instance
	fs := &Filescomfs{
		mountPoint:  params.MountPoint,
		remoteRoot:  params.Root,
		localFsRoot: params.TmpFsPath,
		storage:     storage,
		log:         logger,
		remote:      remotefs,
		local:       localfs,
		vfs:         vfs,
		events:      params.EventPublisher,
		mountReady:  make(chan struct{}),
	}
	if fs.events == nil {
		fs.events = &events.NoOpEventPublisher{}
	}

	ig, err := ignoreFromPatterns(params.IgnorePatterns)
	if err != nil {
		cache.Close()
		return nil, err
	}
	fs.ignore = ig

	logger.Info("Mounting %s file system at %s", params.fileSystemName(), params.MountPoint)
	return fs, nil
}

func newCache(params MountParams, log log.Logger) (cacheStore, error) {
	if params.DiskCacheEnabled {
		cachePath, err := diskCachePath(params)
		if err != nil {
			return nil, err
		}
		cachePath, err = canonicalDiskCacheRoot(cachePath)
		if err != nil {
			return nil, err
		}
		if err := ensureDiskCacheRootAvailable(cachePath); err != nil {
			return nil, err
		}
		opts := []dc.Option{
			dc.WithLogger(log),
		}
		if params.DiskCacheParams.CapacityBytes > 0 {
			opts = append(opts, dc.WithCapacityBytes(params.DiskCacheParams.CapacityBytes))
		}
		if params.DiskCacheParams.MaintenanceInterval > 0 {
			opts = append(opts, dc.WithMaintenanceInterval(params.DiskCacheParams.MaintenanceInterval))
		}
		if params.DiskCacheParams.MaxAge > 0 {
			opts = append(opts, dc.WithMaxAge(params.DiskCacheParams.MaxAge))
		}
		if params.DiskCacheParams.MaxFileCount > 0 {
			opts = append(opts, dc.WithMaxFileCount(params.DiskCacheParams.MaxFileCount))
		}
		cache, err := dc.NewDiskCache(cachePath, opts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create disk cache: %w", err)
		}
		return cache, nil
	}

	// if the disk cache has been disabled, use an in memory cache
	opts := []mc.Option{
		mc.WithLogger(log),
	}
	if params.MemoryCacheParams.CapacityBytes > 0 {
		opts = append(opts, mc.WithCapacityBytes(params.MemoryCacheParams.CapacityBytes))
	}
	if params.MemoryCacheParams.MaxAge > 0 {
		opts = append(opts, mc.WithMaxAge(params.MemoryCacheParams.MaxAge))
	}
	if params.MemoryCacheParams.MaxFileCount > 0 {
		opts = append(opts, mc.WithMaxFileCount(params.MemoryCacheParams.MaxFileCount))
	}
	if params.MemoryCacheParams.MaintenanceInterval > 0 {
		opts = append(opts, mc.WithMaintenanceInterval(params.MemoryCacheParams.MaintenanceInterval))
	}
	cache, err := mc.NewMemoryCache(opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create memory cache: %w", err)
	}
	return cache, nil
}

// tmpFsPath returns the directory the mount's private storage is created in.
// If the provided path is empty, it defaults to the OS-specific temporary directory.
// If the provided path does not exist, it is created.
// If the provided path exists but is not a directory, an error is returned.
func tmpFsPath(path string) (string, error) {
	if path == "" {
		return os.TempDir(), nil
	}
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			if err := os.MkdirAll(path, 0o700); err != nil {
				return "", fmt.Errorf("failed to create temporary file system path: %w", err)
			}
			return path, nil
		}
		return "", fmt.Errorf("failed to access temporary file system path: %w", err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("temporary file system path is not a directory")
	}
	return path, nil
}

// mountStorage is the private on-disk storage of one mount: a directory only the current
// user can read, created inside the caller-selected TmpFsPath (or the system temporary
// directory), holding the local file system root and the working copies of files being
// written. The mount owns it entirely, so it is the only thing removed when the mount ends.
type mountStorage struct {
	root  string
	local string
	write string
	// held keeps root open while the mount runs; see privatefile.MkdirTempHeld.
	held *os.File
}

const (
	mountStorageLocalDir = "local"
	mountStorageWriteDir = "write"
)

// newMountStorage creates the mount's private storage inside parent, in a folder named
// after the file system. A parent that other users could modify is refused: they could
// replace the private directory with their own. The storage stays open until it is removed.
func newMountStorage(parent string, name string) (mountStorage, error) {
	root, held, err := privatefile.MkdirTempHeld(parent, name+"-*")
	if err != nil {
		return mountStorage{}, fmt.Errorf("temporary file system path cannot hold the mount's private storage: %w", err)
	}
	storage := mountStorage{
		root:  root,
		local: filepath.Join(root, mountStorageLocalDir),
		write: filepath.Join(root, mountStorageWriteDir),
		held:  held,
	}
	for _, dir := range []string{storage.local, storage.write} {
		if err := privatefile.Mkdir(dir); err != nil {
			storage.remove()
			return mountStorage{}, fmt.Errorf("failed to create temporary local file system: %w", err)
		}
	}
	return storage, nil
}

// remove deletes the mount's private storage. Nothing outside it is touched.
func (s mountStorage) remove() error {
	if s.root == "" {
		return nil
	}
	if s.held != nil {
		s.held.Close()
	}
	return os.RemoveAll(s.root)
}

// diskCachePath returns the path to the directory for the disk cache.
// If the provided path is empty, it defaults to an application specific path appended to
// the OS-specific cache directory.
// If the provided path does not exist, it is created.
// If the provided path exists but is not a directory, an error is returned.
func diskCachePath(params MountParams) (string, error) {
	path := params.DiskCachePath
	if path != "" {
		st, err := os.Stat(path)
		if err != nil {
			return "", fmt.Errorf("failed to stat local cache path: %w", err)
		}
		if !st.IsDir() {
			return "", fmt.Errorf("local cache path is not a directory")
		}
		return path, nil
	}

	// the passed in path is empty, so use the OS-specific cache directory
	// e.g. /home/username/.cache on Linux
	//      C:\Users\username\AppData\Local on Windows
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("failed to locate user cache directory: %w", err)
	}

	// use a cache directory specific to this mount point
	// to avoid conflicts with multiple mounts
	// e.g. /home/username/.cache/Files.com/v6/files/cache
	var mountBase string
	switch runtime.GOOS {
	case "windows":
		// On Windows, the mount point is a drive letter like "X:",
		// so use the drive letter as the directory name
		mountBase = params.MountPoint[:1]
	default:
		// On Linux, the mount point is a path like "/mnt/files",
		// so use the base name of the path as the directory name
		mountBase = filepath.Base(params.MountPoint)
	}

	if mountBase == string(os.PathSeparator) || mountBase == "" {
		return "", fmt.Errorf("failed to locate cache directory: expected path or drive letter: got '%s'", mountBase)
	}
	path = filepath.Join(cacheDir, "Files.com", "v6", mountBase, "cache")
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", fmt.Errorf("failed to create mount specific cache directory: %w", err)
	}
	return path, nil
}

// commonIgnorePatterns returns ignore patterns shared across all platforms.
//
// Office scratch temp files: ~WR*.tmp, ~DF*.tmp, AD70B1.tmp, etc.
// Photoshop temp files: psAF90.tmp
// Adobe InDesign temp files: test4c4a9d1c-5b46.TMP
// AutoCAD temp files: save686566b0.tmp
// Illustrator temp files: A9R2gnwq7_ax8nkp_1944.tmp
func commonIgnorePatterns() []string {
	return []string{
		"*.[tT][mM][pP]",
	}
}

// uploadedIgnorePatterns returns default ignore patterns the mount doesn't use: they match
// real documents (report~.final.docx) and Windows shortcuts, which belong on the storage.
func uploadedIgnorePatterns() []string {
	return []string{
		"*~.*",
		"*.lnk",
	}
}

func ignoreFromPatterns(patterns []string) (*gogitignore.GitIgnore, error) {
	switch patterns {
	case nil:
		// use OS-specific defaults + additional common patterns
		combined := append(additionalIgnorePatterns(), commonIgnorePatterns()...)
		return ignore.NewWithLists(uploadedIgnorePatterns(), combined)
	default:
		// use provided override patterns
		return ignore.New(patterns...)
	}
}

func (params MountParams) fileSystemName() string {
	if params.FileSystemName != "" {
		return params.FileSystemName
	}
	return DefaultFileSystemName
}

func (params MountParams) uncServerName() string {
	if params.UNCServerName != "" {
		return params.UNCServerName
	}
	return DefaultUNCServerName
}

// Default mount options for all fuse implementations
func defaultMountOpts(params MountParams) []string {
	opts := []string{}
	opts = append(opts, "-o", "attr_timeout=1")
	opts = append(opts, "-o", "hard_remove") // avoids .fuse_hiddenXXXXXX files on delete
	if params.DebugFuse {
		// enables debug logging in the underlying fuse implementation
		opts = append(opts, "-o", "debug")
	}
	volname := DefaultVolumeName
	if params.VolumeName != "" {
		volname = params.VolumeName
	}
	// sets the volume name that is passed to the fuse implementation
	opts = append(opts, "-o", "volname="+volname)
	return opts
}
