//go:build linux && fuse3

package fsmount

import (
	"bytes"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/stretchr/testify/require"
)

func TestLinuxUnmountedDrivesLeaveNoFusermountProcess(t *testing.T) {
	if os.Getenv("FILESCOMFS_TEST_MOUNT") != "1" {
		t.Skip("set FILESCOMFS_TEST_MOUNT=1 with /dev/fuse available")
	}
	// The process of a drive that is mounted later must not keep earlier ones running.
	drive, laterDrive := t.TempDir(), t.TempDir()
	host := mountTestDirectory(t, drive)
	laterHost := mountTestDirectory(t, laterDrive)
	require.Len(t, fusermountProcesses(t), 2)

	require.True(t, host.Unmount())
	requireFusermountProcesses(t, 1)

	host = mountTestDirectory(t, drive)
	open, err := os.Open(filepath.Join(drive, "notes.txt"))
	require.NoError(t, err)
	require.True(t, host.Unmount())
	require.False(t, isMountPoint(t, drive))
	require.NoError(t, open.Close())
	requireFusermountProcesses(t, 1)

	mountTestDirectory(t, drive)
	// Without -z this fails while the desktop looks for a trash folder on the drive.
	require.NoError(t, exec.Command("fusermount3", "-u", "-z", drive).Run())
	requireFusermountProcesses(t, 1)

	require.FileExists(t, filepath.Join(laterDrive, "notes.txt"))
	require.True(t, laterHost.Unmount())
	requireFusermountProcesses(t, 0)
}

func TestLinuxUnmountingTwiceAtOnceLogsNoError(t *testing.T) {
	if os.Getenv("FILESCOMFS_TEST_MOUNT") != "1" {
		t.Skip("set FILESCOMFS_TEST_MOUNT=1 with /dev/fuse available")
	}
	drive := t.TempDir()
	host := mountTestDirectory(t, drive).fuseHost
	var logged bytes.Buffer
	host.log = lib.NewLeveledLogger(log.New(&logged, "", 0))

	results := make(chan bool, 2)
	for range 2 {
		go func() { results <- host.Unmount() }()
	}
	require.ElementsMatch(t, []bool{true, false}, []bool{<-results, <-results})
	require.False(t, isMountPoint(t, drive))
	require.Empty(t, logged.String())
	requireFusermountProcesses(t, 0)
}

func TestLinuxUnmountWhileThisProcessHasAFileOpen(t *testing.T) {
	if os.Getenv("FILESCOMFS_TEST_MOUNT") != "1" {
		t.Skip("set FILESCOMFS_TEST_MOUNT=1 with /dev/fuse available")
	}
	// With one processor, starting fusermount3 with os/exec always hangs here.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	drive := t.TempDir()
	host := mountTestDirectory(t, drive)
	open, err := os.Open(filepath.Join(drive, "notes.txt"))
	require.NoError(t, err)
	require.True(t, host.Unmount())
	require.NoError(t, open.Close())
	requireFusermountProcesses(t, 0)
}

func TestLinuxFailedMountLeavesNothingMounted(t *testing.T) {
	if os.Getenv("FILESCOMFS_TEST_MOUNT") != "1" {
		t.Skip("set FILESCOMFS_TEST_MOUNT=1 with /dev/fuse available")
	}
	params := MountParams{Config: &files_sdk.Config{Logger: lib.NullLogger{}}, ProviderBackend: directoryMountBackend{root: t.TempDir()}, MountPoint: t.TempDir(), TmpFsPath: privateTempDir(t)}
	fs, err := newFs(params, lib.NewLeveledLogger(lib.NullLogger{}))
	require.NoError(t, err)
	t.Cleanup(fs.Destroy)

	require.False(t, newFileSystemHost(fs, params).Mount(filepath.Join(params.MountPoint, "missing"), nil))
	require.False(t, newFileSystemHost(fs, params).Mount(params.MountPoint, []string{"-o", "unknown_to_libfuse"}))
	require.False(t, isMountPoint(t, params.MountPoint))
	requireFusermountProcesses(t, 0)
}

func TestLinuxMountIsRemovedOnSIGTERM(t *testing.T) {
	if os.Getenv("FILESCOMFS_TEST_MOUNT") != "1" {
		t.Skip("set FILESCOMFS_TEST_MOUNT=1 with /dev/fuse available")
	}
	mount := t.TempDir()
	child := startMountProcess(t, mount)
	// The mount answers once the process handles signals.
	_, err := os.ReadDir(mount)
	require.NoError(t, err)
	require.NoError(t, child.Signal(syscall.SIGTERM))
	require.Eventually(t, func() bool { return !isMountPoint(t, mount) }, 10*time.Second, 50*time.Millisecond)
}

func TestDevicePathLeadsToNoFile(t *testing.T) {
	device, err := os.Open("/dev/null")
	require.NoError(t, err)
	defer device.Close()
	_, err = os.Stat(devicePath(int(device.Fd())))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func mountTestDirectory(t *testing.T, mountPoint string) *Host {
	backend := directoryMountBackend{root: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(backend.root, "notes.txt"), []byte("notes"), 0600))
	host, err := Mount(MountParams{Config: &files_sdk.Config{Logger: lib.NullLogger{}}, ProviderBackend: backend, MountPoint: mountPoint, TmpFsPath: privateTempDir(t), DiskCachePath: privateTempDir(t)})
	require.NoError(t, err)
	t.Cleanup(func() { host.Unmount() })
	return host
}

func requireFusermountProcesses(t *testing.T, count int) {
	require.Eventually(t, func() bool { return len(fusermountProcesses(t)) == count }, 5*time.Second, 20*time.Millisecond)
}

// fusermountProcesses returns the fusermount3 children of this process,
// including the ones that exited and nothing waited for.
func fusermountProcesses(t *testing.T) (pids []string) {
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	require.NoError(t, err)
	for _, path := range stats {
		stat, err := os.ReadFile(path)
		if err != nil {
			continue // it exited since the listing
		}
		// pid (name) state ppid ...
		_, afterPid, _ := strings.Cut(string(stat), "(")
		name, rest, _ := strings.Cut(afterPid, ") ")
		if fields := strings.Fields(rest); name == "fusermount3" && len(fields) > 1 && fields[1] == strconv.Itoa(os.Getpid()) {
			pids = append(pids, filepath.Base(filepath.Dir(path)))
		}
	}
	return pids
}
