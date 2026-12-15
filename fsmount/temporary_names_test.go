//go:build linux || windows

package fsmount

import (
	"os"
	"slices"
	"testing"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/winfsp/cgofuse/fuse"
)

// readThroughMount reads path the way an app on the drive does.
func readThroughMount(t *testing.T, fs *Filescomfs, path string) string {
	t.Helper()
	errc, fh := fs.Open(path, fuse.O_RDONLY)
	if errc != 0 {
		t.Fatalf("Open %s: errno %d", path, errc)
	}
	defer fs.Release(path, fh)
	buf := make([]byte, 64)
	n := fs.Read(path, buf, 0, fh)
	if n < 0 {
		t.Fatalf("Read %s: errno %d", path, n)
	}
	return string(buf[:n])
}

// writeThroughMount writes content to path, creating it when create is set.
func writeThroughMount(t *testing.T, fs *Filescomfs, path, content string, create bool) {
	t.Helper()
	var errc int
	var fh uint64
	if create {
		errc, fh = fs.Create(path, fuse.O_RDWR|fuse.O_CREAT, 0o644)
	} else {
		errc, fh = fs.Open(path, fuse.O_RDWR)
	}
	if errc != 0 {
		t.Fatalf("opening %s: errno %d", path, errc)
	}
	if n := fs.Write(path, []byte(content), 0, fh); n != len(content) {
		t.Fatalf("Write %s returned %d", path, n)
	}
	if errc := fs.Release(path, fh); errc != 0 {
		t.Fatalf("Release %s: errno %d", path, errc)
	}
}

func TestNewFileWithATemporaryNameStaysOnThisComputer(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/report.docx": "version 1"})
	remote, _ := newPendingTestFs(t, storage, privateTempDir(t))
	fs := newPendingTestFilescomfs(t, remote)
	writeThroughMount(t, fs, "/docs/scratch.tmp", "scratch", true)
	if got := readThroughMount(t, fs, "/docs/scratch.tmp"); got != "scratch" {
		t.Fatalf("scratch.tmp = %q", got)
	}
	if _, err := os.Stat(fs.local.fqPath("/docs/scratch.tmp")); err != nil {
		t.Fatalf("scratch.tmp isn't on this computer: %v", err)
	}
	if _, ok := storedContent(storage, "/docs/scratch.tmp"); ok {
		t.Fatal("scratch.tmp reached the storage")
	}
	if names := listedNames(t, fs, "/docs"); !slices.Equal(names, []string{"report.docx"}) {
		t.Fatalf("/docs lists %v, want only report.docx", names)
	}
}

func TestStoredFilesWithTemporaryNamesWorkLikeOthers(t *testing.T) {
	storage := newOfflineStorage(map[string]string{
		"/docs/old.tmp":    "old",
		"/docs/video.part": "video",
		"/docs/notes.txt~": "notes",
	})
	remote, _ := newPendingTestFs(t, storage, privateTempDir(t))
	fs := newPendingTestFilescomfs(t, remote)

	// Opened by its path before its folder is listed, as from a recent files list.
	if got := readThroughMount(t, fs, "/docs/video.part"); got != "video" {
		t.Fatalf("video.part = %q", got)
	}
	if names := listedNames(t, fs, "/docs"); !slices.Equal(names, []string{"notes.txt~", "old.tmp", "video.part"}) {
		t.Fatalf("/docs lists %v", names)
	}
	if got := readThroughMount(t, fs, "/docs/notes.txt~"); got != "notes" {
		t.Fatalf("notes.txt~ = %q", got)
	}
	writeThroughMount(t, fs, "/docs/old.tmp", "saved over", false)
	waitUntil(t, "the save reaches the storage", func() bool {
		got, _ := storedContent(storage, "/docs/old.tmp")
		return got == "saved over"
	})
	if errc := fs.Unlink("/docs/video.part"); errc != 0 {
		t.Fatalf("Unlink: errno %d", errc)
	}
	if _, ok := storedContent(storage, "/docs/video.part"); ok {
		t.Fatal("video.part is still on the storage")
	}
	var stat fuse.Stat_t
	if errc := fs.Getattr("/docs/video.part", &stat, ^uint64(0)); errc != -fuse.ENOENT {
		t.Fatalf("Getattr of the deleted file: errno %d, want ENOENT", errc)
	}
}

func TestRenamingAStoredFileToATemporaryNameKeepsItOnTheStorage(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/notes.txt": "notes"})
	remote, _ := newPendingTestFs(t, storage, privateTempDir(t))
	fs := newPendingTestFilescomfs(t, remote)
	fs.local.Init()
	t.Cleanup(fs.local.Destroy)
	// This computer has a temporary file under the new name.
	writeThroughMount(t, fs, "/docs/notes.tmp", "scratch", true)
	listedNames(t, fs, "/docs")
	if errc := fs.Rename("/docs/notes.txt", "/docs/notes.tmp"); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	waitUntil(t, "the replaced temporary file is deleted", func() bool {
		_, err := os.Stat(fs.local.fqPath("/docs/notes.tmp"))
		return os.IsNotExist(err)
	})
	if got := readThroughMount(t, fs, "/docs/notes.tmp"); got != "notes" {
		t.Fatalf("notes.tmp = %q, want the renamed file", got)
	}
	if got, _ := storedContent(storage, "/docs/notes.tmp"); got != "notes" {
		t.Fatalf("notes.tmp on the storage = %q", got)
	}
	if _, ok := storedContent(storage, "/docs/notes.txt"); ok {
		t.Fatal("notes.txt is still on the storage")
	}
	if names := listedNames(t, fs, "/docs"); !slices.Equal(names, []string{"notes.tmp"}) {
		t.Fatalf("/docs lists %v, want notes.tmp", names)
	}
	if errc := fs.Rename("/docs/notes.tmp", "/docs/notes.txt"); errc != 0 {
		t.Fatalf("renaming it back: errno %d", errc)
	}
	if got, _ := storedContent(storage, "/docs/notes.txt"); got != "notes" {
		t.Fatalf("notes.txt on the storage = %q", got)
	}
}

func TestOfficeSaveMovesTheOldDocumentOnTheStorage(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/report.docx": "version 1"})
	remote, _ := newPendingTestFs(t, storage, privateTempDir(t))
	fs := newPendingTestFilescomfs(t, remote)
	readThroughMount(t, fs, "/docs/report.docx")
	tmp, backup := "/docs/~WRD0000.tmp", "/docs/~WRL0001.tmp"
	writeThroughMount(t, fs, tmp, "version 2", true)
	if errc := fs.Rename("/docs/report.docx", backup); errc != 0 {
		t.Fatalf("moving report.docx to the backup name: errno %d", errc)
	}
	if got, _ := storedContent(storage, backup); got != "version 1" {
		t.Fatalf("the backup on the storage = %q, want the old version", got)
	}
	if errc := fs.Rename(tmp, "/docs/report.docx"); errc != 0 {
		t.Fatalf("moving the new version to report.docx: errno %d", errc)
	}
	if errc := fs.Unlink(backup); errc != 0 {
		t.Fatalf("deleting the backup: errno %d", errc)
	}
	if _, ok := storedContent(storage, backup); ok {
		t.Fatal("the backup is still on the storage")
	}
}

func TestOfficeSaveOfALockedDocumentDeletesTheLockWhereTheStorageKeepsIt(t *testing.T) {
	// Windows closes a renamed file under the name it was opened with, Linux
	// under its new name.
	for _, closedAs := range []string{"/docs/report.docx", "/docs/~WRL0001.tmp"} {
		t.Run(closedAs, func(t *testing.T) {
			storage := newOfflineStorage(map[string]string{"/docs/report.docx": "version 1"})
			remote, _ := newPendingTestFs(t, storage, privateTempDir(t))
			locks := withTestLocks(remote, storage)
			var unlocked []string
			backend := remote.backend.(*fakeRemoteBackend)
			deleteLock := backend.deleteLockFunc
			backend.deleteLockFunc = func(params files_sdk.LockDeleteParams, opts ...files_sdk.RequestResponseOption) error {
				unlocked = append(unlocked, params.Path)
				return deleteLock(params, opts...)
			}
			fs := newPendingTestFilescomfs(t, remote)
			errc, fh := fs.Open("/docs/report.docx", fuse.O_RDWR)
			if errc != 0 {
				t.Fatalf("Open: errno %d", errc)
			}
			writeThroughMount(t, fs, "/docs/~WRD0000.tmp", "version 2", true)
			if errc := fs.Rename("/docs/report.docx", "/docs/~WRL0001.tmp"); errc != 0 {
				t.Fatalf("moving report.docx to the backup name: errno %d", errc)
			}
			if errc := fs.Rename("/docs/~WRD0000.tmp", "/docs/report.docx"); errc != 0 {
				t.Fatalf("moving the new version to report.docx: errno %d", errc)
			}
			if errc := fs.Release(closedAs, fh); errc != 0 {
				t.Fatalf("Release: errno %d", errc)
			}
			if errc := fs.Unlink("/docs/~WRL0001.tmp"); errc != 0 {
				t.Fatalf("deleting the backup: errno %d", errc)
			}
			if created, deleted := locks.counts(); created != 1 || deleted != 1 {
				t.Fatalf("locks created %d, deleted %d, want 1 and 1", created, deleted)
			}
			if want := remote.remotePath("/docs/report.docx"); !slices.Equal(unlocked, []string{want}) {
				t.Fatalf("unlocked %v, want %v", unlocked, want)
			}
		})
	}
}
