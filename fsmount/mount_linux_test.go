package fsmount

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/stretchr/testify/require"
)

type directoryMountBackend struct{ root string }

func (b directoryMountBackend) path(path string) string {
	return filepath.Join(b.root, filepath.FromSlash(path))
}

func (b directoryMountBackend) Stat(_ context.Context, path string) (ProviderEntry, error) {
	info, err := os.Stat(b.path(path))
	if err != nil {
		return ProviderEntry{}, err
	}
	kind := ProviderTypeFile
	if info.IsDir() {
		kind = ProviderTypeDirectory
	}
	return ProviderEntry{Path: path, DisplayName: info.Name(), Type: kind, Size: info.Size(), ModTime: info.ModTime(), Permissions: "read,write,delete"}, nil
}

func (b directoryMountBackend) List(ctx context.Context, path string) ([]ProviderEntry, error) {
	entries, err := os.ReadDir(b.path(path))
	if err != nil {
		return nil, err
	}
	result := make([]ProviderEntry, 0, len(entries))
	for _, entry := range entries {
		item, err := b.Stat(ctx, filepath.ToSlash(filepath.Join(path, entry.Name())))
		if err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, nil
}

func (b directoryMountBackend) Read(ctx context.Context, path string) (io.ReadCloser, int64, error) {
	entry, err := b.Stat(ctx, path)
	if err != nil {
		return nil, 0, err
	}
	file, err := os.Open(b.path(path))
	return file, entry.Size, err
}

func (b directoryMountBackend) Write(ctx context.Context, path string, reader io.Reader, _ int64, _ time.Time) (ProviderEntry, error) {
	file, err := os.Create(b.path(path))
	if err != nil {
		return ProviderEntry{}, err
	}
	_, err = io.Copy(file, reader)
	closeErr := file.Close()
	if err != nil {
		return ProviderEntry{}, err
	}
	if closeErr != nil {
		return ProviderEntry{}, closeErr
	}
	return b.Stat(ctx, path)
}

func (b directoryMountBackend) Mkdir(_ context.Context, path string) error {
	return os.Mkdir(b.path(path), 0700)
}

func (b directoryMountBackend) Delete(_ context.Context, path string, recursive bool) error {
	if recursive {
		return os.RemoveAll(b.path(path))
	}
	return os.Remove(b.path(path))
}

func (b directoryMountBackend) Rename(_ context.Context, source, destination string) error {
	return os.Rename(b.path(source), b.path(destination))
}

func TestLinuxMountedFileOperations(t *testing.T) {
	if os.Getenv("FILESCOMFS_TEST_MOUNT") != "1" {
		t.Skip("set FILESCOMFS_TEST_MOUNT=1 with /dev/fuse available")
	}
	for _, disk := range []bool{false, true} {
		name := "memory"
		if disk {
			name = "disk"
		}
		t.Run(name, func(t *testing.T) {
			backend := directoryMountBackend{root: t.TempDir()}
			mount := t.TempDir()
			host, err := Mount(MountParams{Config: &files_sdk.Config{Logger: lib.NullLogger{}}, ProviderBackend: backend, MountPoint: mount, TmpFsPath: privateTempDir(t), DiskCacheEnabled: disk, DiskCachePath: privateTempDir(t)})
			require.NoError(t, err)
			t.Cleanup(func() { require.True(t, host.Unmount()) })
			require.NoError(t, os.Mkdir(filepath.Join(mount, "documents"), 0700))
			file := filepath.Join(mount, "documents", "test.txt")
			for _, content := range []string{"first version", "edited version"} {
				require.NoError(t, os.WriteFile(file, []byte(content), 0600))
				data, err := os.ReadFile(file)
				require.NoError(t, err)
				require.Equal(t, content, string(data))
				require.Eventually(t, func() bool {
					data, err := os.ReadFile(filepath.Join(backend.root, "documents", "test.txt"))
					return err == nil && string(data) == content
				}, 5*time.Second, 10*time.Millisecond)
			}
			renamed := filepath.Join(mount, "documents", "renamed.txt")
			require.NoError(t, os.Rename(file, renamed))
			require.FileExists(t, filepath.Join(backend.root, "documents", "renamed.txt"))
			open, err := os.Open(renamed)
			require.NoError(t, err)
			require.NoError(t, os.Remove(renamed))
			require.NoFileExists(t, filepath.Join(backend.root, "documents", "renamed.txt"))
			require.NoError(t, open.Close())
			require.NoError(t, os.Remove(filepath.Join(mount, "documents")))
			require.NoDirExists(t, filepath.Join(backend.root, "documents"))
			lock := filepath.Join(mount, ".~lock.document#")
			require.NoError(t, os.WriteFile(lock, []byte("owner"), 0600))
			data, err := os.ReadFile(lock)
			require.NoError(t, err)
			require.Equal(t, "owner", string(data))
			require.NoFileExists(t, filepath.Join(backend.root, ".~lock.document#"))
			require.NoError(t, os.Remove(lock))
		})
	}
}

func TestLinuxMountKeepsTemporaryNamesOnTheStorageWhenTheyAreThere(t *testing.T) {
	if os.Getenv("FILESCOMFS_TEST_MOUNT") != "1" {
		t.Skip("set FILESCOMFS_TEST_MOUNT=1 with /dev/fuse available")
	}
	backend := directoryMountBackend{root: t.TempDir()}
	stored := func(name string) string { return filepath.Join(backend.root, name) }
	require.NoError(t, os.WriteFile(stored("old.tmp"), []byte("stored"), 0600))
	mount := t.TempDir()
	host, err := Mount(MountParams{Config: &files_sdk.Config{Logger: lib.NullLogger{}}, ProviderBackend: backend, MountPoint: mount, TmpFsPath: privateTempDir(t), DiskCacheEnabled: true, DiskCachePath: privateTempDir(t)})
	require.NoError(t, err)
	t.Cleanup(func() { require.True(t, host.Unmount()) })
	onMount := func(name string) string { return filepath.Join(mount, name) }

	// A file on the storage with a temporary name opens and deletes like any other.
	data, err := os.ReadFile(onMount("old.tmp"))
	require.NoError(t, err)
	require.Equal(t, "stored", string(data))
	require.NoError(t, os.Remove(onMount("old.tmp")))
	require.NoFileExists(t, stored("old.tmp"))

	// A new file with a temporary name stays on this computer.
	require.NoError(t, os.WriteFile(onMount("scratch.tmp"), []byte("scratch"), 0600))
	require.NoFileExists(t, stored("scratch.tmp"))

	// Renaming a file to a temporary name keeps it on the storage.
	require.NoError(t, os.WriteFile(onMount("notes.txt"), []byte("notes"), 0600))
	require.Eventually(t, func() bool { _, err := os.Stat(stored("notes.txt")); return err == nil }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, os.Rename(onMount("notes.txt"), onMount("notes.txt~")))
	require.FileExists(t, stored("notes.txt~"))
	require.NoFileExists(t, stored("notes.txt"))
	data, err = os.ReadFile(onMount("notes.txt~"))
	require.NoError(t, err)
	require.Equal(t, "notes", string(data))

	// A document the default ignore list would skip is uploaded.
	require.NoError(t, os.WriteFile(onMount("report~.final.docx"), []byte("report"), 0600))
	require.Eventually(t, func() bool { _, err := os.Stat(stored("report~.final.docx")); return err == nil }, 5*time.Second, 10*time.Millisecond)

	entries, err := os.ReadDir(mount)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	require.ElementsMatch(t, []string{"notes.txt~", "report~.final.docx"}, names)
}

func TestLinuxMountedFilesAreNotExecutable(t *testing.T) {
	if os.Getenv("FILESCOMFS_TEST_MOUNT") != "1" {
		t.Skip("set FILESCOMFS_TEST_MOUNT=1 with /dev/fuse available")
	}
	backend := directoryMountBackend{root: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(backend.root, "notes.txt"), []byte("notes"), 0600))
	mount := t.TempDir()
	host, err := Mount(MountParams{Config: &files_sdk.Config{Logger: lib.NullLogger{}}, ProviderBackend: backend, MountPoint: mount, TmpFsPath: privateTempDir(t), DiskCachePath: privateTempDir(t)})
	require.NoError(t, err)
	t.Cleanup(func() { require.True(t, host.Unmount()) })
	notes := filepath.Join(mount, "notes.txt")
	require.ErrorIs(t, syscall.Access(notes, accessMaskExecute), syscall.EACCES)
	require.NoError(t, syscall.Access(notes, accessMaskRead|accessMaskWrite))
	require.NoError(t, syscall.Access(mount, accessMaskExecute))

	// Checking a file kept on this computer doesn't turn off the checks for the
	// files on the storage.
	lock := filepath.Join(mount, ".~lock.notes.txt#")
	require.NoError(t, os.WriteFile(lock, []byte("owner"), 0600))
	require.NoError(t, syscall.Access(lock, accessMaskRead|accessMaskWrite))
	require.ErrorIs(t, syscall.Access(lock, accessMaskExecute), syscall.EACCES)
	require.ErrorIs(t, syscall.Access(notes, accessMaskExecute), syscall.EACCES)
}

// TestLinuxMountHelperProcess is the child process of
// TestLinuxMountIsRemovedWhenProcessIsKilled. It mounts and waits to be killed.
func TestLinuxMountHelperProcess(t *testing.T) {
	mountPoint := os.Getenv("FILESCOMFS_TEST_MOUNT_HELPER")
	if mountPoint == "" {
		t.Skip("runs only as the child process of TestLinuxMountIsRemovedWhenProcessIsKilled")
	}
	backend := directoryMountBackend{root: t.TempDir()}
	_, err := Mount(MountParams{Config: &files_sdk.Config{Logger: lib.NullLogger{}}, ProviderBackend: backend, MountPoint: mountPoint, TmpFsPath: privateTempDir(t), DiskCachePath: privateTempDir(t)})
	require.NoError(t, err)
	time.Sleep(time.Hour)
}

func TestLinuxMountIsRemovedWhenProcessIsKilled(t *testing.T) {
	if os.Getenv("FILESCOMFS_TEST_MOUNT") != "1" {
		t.Skip("set FILESCOMFS_TEST_MOUNT=1 with /dev/fuse available")
	}
	skipWithoutAutoUnmount(t)
	mount := t.TempDir()
	child := startMountProcess(t, mount)

	// SIGKILL gives the process no chance to unmount.
	require.NoError(t, child.Kill())

	require.Eventually(t, func() bool { return !isMountPoint(t, mount) }, 10*time.Second, 50*time.Millisecond)
	_, err := os.ReadDir(mount)
	require.NoError(t, err)
}

// startMountProcess starts a process that mounts at mount, and waits for the mount.
func startMountProcess(t *testing.T, mount string) *os.Process {
	testBinary, err := os.Executable()
	require.NoError(t, err)
	child := exec.Command(testBinary, "-test.run=^TestLinuxMountHelperProcess$")
	child.Env = append(os.Environ(), "FILESCOMFS_TEST_MOUNT_HELPER="+mount)
	require.NoError(t, child.Start())
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	require.Eventually(t, func() bool { return isMountPoint(t, mount) }, 10*time.Second, 50*time.Millisecond)
	return child.Process
}

// fusermount3 before 3.15 checks a dead mount point as root, which FUSE denies
// without allow_root, so auto_unmount leaves the mount in place.
func skipWithoutAutoUnmount(t *testing.T) {
	output, err := exec.Command("fusermount3", "--version").CombinedOutput()
	require.NoError(t, err)
	var major, minor int
	_, err = fmt.Sscanf(strings.TrimSpace(string(output)), "fusermount3 version: %d.%d", &major, &minor)
	require.NoError(t, err)
	if major == 3 && minor < 15 {
		t.Skipf("fusermount3 %d.%d leaves the mount of a killed process; auto_unmount needs 3.15 or later", major, minor)
	}
}

func isMountPoint(t *testing.T, path string) bool {
	mountInfo, err := os.Open("/proc/self/mountinfo")
	require.NoError(t, err)
	defer mountInfo.Close()
	scanner := bufio.NewScanner(mountInfo)
	for scanner.Scan() {
		// The fifth field is the mount point.
		if fields := strings.Fields(scanner.Text()); len(fields) > 4 && fields[4] == path {
			return true
		}
	}
	require.NoError(t, scanner.Err())
	return false
}

func TestAllowOtherLetsOtherUsersIn(t *testing.T) {
	require.Contains(t, strings.Join(mountOpts(MountParams{AllowOther: true}), " "), "-o allow_other")
	require.NotContains(t, strings.Join(mountOpts(MountParams{}), " "), "allow_other")
}

func TestAllowOtherFilesBelongToTheMountingUser(t *testing.T) {
	vfs := newVirtualfs(MountParams{AllowOther: true}, lib.NewLeveledLogger(lib.NullLogger{}))
	require.Equal(t, uint32(os.Getuid()), vfs.uid)
	require.Equal(t, uint32(os.Getgid()), vfs.gid)
	// Without it, the first user to look at the files owns them.
	require.Equal(t, ^uint32(0), newVirtualfs(MountParams{}, lib.NewLeveledLogger(lib.NullLogger{})).uid)
}
