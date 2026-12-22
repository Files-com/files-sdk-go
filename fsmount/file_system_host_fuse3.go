//go:build linux && fuse3

package fsmount

/*
#include <spawn.h>
#include <stdlib.h>

static int spawnFusermount(pid_t *pid, char **argv, char **envp, int errors, int socket)
{
	posix_spawn_file_actions_t actions;
	int err = posix_spawn_file_actions_init(&actions);
	if (0 != err)
		return err;
	err = posix_spawn_file_actions_adddup2(&actions, errors, 2);
	if (0 == err && 0 <= socket)
		err = posix_spawn_file_actions_adddup2(&actions, socket, 3);
	if (0 == err)
		err = posix_spawnp(pid, argv[0], &actions, 0, argv, envp);
	posix_spawn_file_actions_destroy(&actions);
	return err;
}
*/
import "C"

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/winfsp/cgofuse/fuse"
	"golang.org/x/sys/unix"
)

// fileSystemHost mounts through its own fusermount3 process and gives libfuse
// the open mount. With auto_unmount, fusermount3 runs until the socket it was
// started with closes. When libfuse starts it, libfuse never closes that socket
// or waits for the process, so every unmounted drive leaves one behind.
type fileSystemHost struct {
	*fuse.FileSystemHost
	fusermountOpts []string
	log            lib.LeveledLogger

	mountPointMutex sync.Mutex
	mountPoint      string // empty while nothing is mounted
}

func newFileSystemHost(fs *Filescomfs, params MountParams) *fileSystemHost {
	return &fileSystemHost{
		FileSystemHost: fuse.NewFileSystemHost(fs),
		fusermountOpts: fusermountOpts(params),
		log:            fs.log,
	}
}

// Mount serves the file system at mountPoint until it is unmounted.
func (h *fileSystemHost) Mount(mountPoint string, opts []string) bool {
	path, err := filepath.Abs(mountPoint)
	if err != nil {
		h.log.Error("could not mount %s: %v", mountPoint, err)
		return false
	}
	mount, device, err := openMount(path, h.fusermountOpts)
	if err != nil {
		h.log.Error("could not mount %s: %v", path, err)
		return false
	}
	defer mount.finish()
	h.setMountPoint(path)
	defer h.setMountPoint("")

	// cgofuse also unmounts on these signals, but it only knows the path of the
	// open mount.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer close(signals)
	defer signal.Stop(signals)
	go func() {
		if _, ok := <-signals; ok {
			h.Unmount()
		}
	}()

	// libfuse closes the device when it stops.
	mounted := h.FileSystemHost.Mount(devicePath(device), opts)
	if !mounted {
		h.Unmount()
	}
	return mounted
}

// Unmount detaches the mount, which makes Mount return once no program has a
// file open on it. The lock is held until fusermount3 exits, so when a signal and
// the program both unmount, the second finds nothing mounted and returns false.
func (h *fileSystemHost) Unmount() bool {
	h.mountPointMutex.Lock()
	defer h.mountPointMutex.Unlock()
	if h.mountPoint == "" {
		return false
	}
	process, err := startFusermount(nil, "-u", "-z", "--", h.mountPoint)
	if err == nil {
		err = process.wait()
	}
	if err != nil {
		h.log.Error("could not unmount %s: %v", h.mountPoint, err)
		return false
	}
	h.mountPoint = ""
	return true
}

func (h *fileSystemHost) setMountPoint(mountPoint string) {
	h.mountPointMutex.Lock()
	defer h.mountPointMutex.Unlock()
	h.mountPoint = mountPoint
}

// devicePath returns the mount point that makes libfuse serve the open device.
// cgofuse unmounts this path on SIGINT and SIGTERM. The leading zero, which
// libfuse ignores, keeps the path from leading to /dev/fuse. In a container where
// /dev/fuse is a mount of its own, root would otherwise remove it.
func devicePath(device int) string {
	return fmt.Sprintf("/dev/fd/0%d", device)
}

// openedMount is a mount whose fusermount3 waits to remove it in case this
// process dies.
type openedMount struct {
	process *fusermountProcess
	socket  net.Conn
}

// openMount mounts at mountPoint and returns the mount's /dev/fuse file
// descriptor, which fusermount3 sends over the socket it finds in _FUSE_COMMFD.
func openMount(mountPoint string, opts []string) (*openedMount, int, error) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, 0, err
	}
	ours, theirs := os.NewFile(uintptr(pair[0]), "fusermount3"), os.NewFile(uintptr(pair[1]), "fusermount3")
	defer ours.Close()
	defer theirs.Close()
	socket, err := net.FileConn(ours)
	if err != nil {
		return nil, 0, err
	}

	// libfuse passes the same first three options.
	opts = append([]string{"rw", "nosuid", "nodev"}, opts...)
	process, err := startFusermount(theirs, "-o", strings.Join(opts, ","), "--", mountPoint)
	if err != nil {
		socket.Close()
		return nil, 0, err
	}
	// Reading fails when fusermount3 exits only if no copy of its end is open here.
	theirs.Close()

	mount := &openedMount{process: process, socket: socket}
	device, err := receiveFileDescriptor(socket.(*net.UnixConn))
	if err != nil {
		if exitErr := mount.finish(); exitErr != nil {
			err = exitErr
		}
		return nil, 0, err
	}
	return mount, device, nil
}

// finish ends the process, which leaves a healthy mount at its mount point alone.
func (m *openedMount) finish() error {
	m.socket.Close()
	return m.process.wait()
}

type fusermountProcess struct {
	*os.Process
	stderr *os.File
}

// startFusermount starts fusermount3 with socket, if any, as its _FUSE_COMMFD.
//
// It uses posix_spawn, as cgofuse does, because os/exec can hang this process. A
// process that starts first closes its copies of the files open here. Closing one
// that is on a drive served here waits for the drive to answer, and with os/exec
// the garbage collector can stop the drive until the start is done.
func startFusermount(socket *os.File, args ...string) (*fusermountProcess, error) {
	stderr, theirStderr, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer theirStderr.Close()

	argv := cStrings(append([]string{"fusermount3"}, args...))
	defer freeCStrings(argv)
	envp := cStrings(append(os.Environ(), "_FUSE_COMMFD=3"))
	defer freeCStrings(envp)
	socketDescriptor := -1
	if socket != nil {
		socketDescriptor = int(socket.Fd())
	}
	var pid C.pid_t
	if errno := C.spawnFusermount(&pid, &argv[0], &envp[0], C.int(theirStderr.Fd()), C.int(socketDescriptor)); errno != 0 {
		stderr.Close()
		return nil, fmt.Errorf("fusermount3: %w", syscall.Errno(errno))
	}
	process, err := os.FindProcess(int(pid))
	if err != nil {
		stderr.Close()
		return nil, err
	}
	return &fusermountProcess{Process: process, stderr: stderr}, nil
}

// wait waits for the process to exit and returns what it printed if it failed.
func (p *fusermountProcess) wait() error {
	defer p.stderr.Close()
	state, err := p.Wait()
	if err != nil {
		return err
	}
	if !state.Success() {
		out, _ := io.ReadAll(p.stderr)
		return fmt.Errorf("fusermount3: %v: %s", state, bytes.TrimSpace(out))
	}
	return nil
}

// cStrings returns a C array of strings, which ends with a null pointer.
func cStrings(values []string) []*C.char {
	array := make([]*C.char, len(values)+1)
	for i, value := range values {
		array[i] = C.CString(value)
	}
	return array
}

func freeCStrings(array []*C.char) {
	for _, value := range array {
		C.free(unsafe.Pointer(value))
	}
}

func receiveFileDescriptor(socket *net.UnixConn) (int, error) {
	control := make([]byte, unix.CmsgSpace(4))
	_, n, _, _, err := socket.ReadMsgUnix(make([]byte, 1), control)
	if err != nil {
		return 0, err
	}
	messages, err := unix.ParseSocketControlMessage(control[:n])
	if err != nil {
		return 0, err
	}
	if len(messages) != 1 {
		return 0, errors.New("sent no file descriptor")
	}
	descriptors, err := unix.ParseUnixRights(&messages[0])
	if err != nil {
		return 0, err
	}
	return descriptors[0], nil
}
