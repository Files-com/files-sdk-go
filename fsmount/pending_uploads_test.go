//go:build linux || windows

package fsmount

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	path_lib "path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/Files-com/files-sdk-go/v3/file"
	"github.com/Files-com/files-sdk-go/v3/fsmount/events"
	"github.com/Files-com/files-sdk-go/v3/fsmount/internal/cache/disk"
	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/winfsp/cgofuse/fuse"
)

// newPendingTestFs builds a mount over storage with its disk cache in
// cacheDir. Uploads go to storage and fail while it is down. Building a second
// one on the same cacheDir is a restart. The returned stop is the unmount.
func newPendingTestFs(t *testing.T, storage *offlineStorage, cacheDir string) (*RemoteFs, func()) {
	t.Helper()
	return newPendingTestFsWithEvents(t, storage, cacheDir, nil)
}

// newPendingTestFsWithEvents is newPendingTestFs with publisher getting the
// mount's events from the start, also those of the saves it restores.
func newPendingTestFsWithEvents(t *testing.T, storage *offlineStorage, cacheDir string, publisher events.EventPublisher) (*RemoteFs, func()) {
	t.Helper()
	fs, vfs, _ := newTestRemoteFs(t)
	if publisher != nil {
		fs.events = publisher
	}
	cacheStore, err := disk.NewDiskCache(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	fs.cacheStore = cacheStore
	fs.backend = storage.backend()
	fs.uploadWorkingCopy = func(_ context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, _ uint64) (uploadedFileMetadata, error) {
		if captured, _ := node.captureUploadPathAndRef(); captured != "" {
			path = captured
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			return uploadedFileMetadata{}, err
		}
		storage.mu.Lock()
		defer storage.mu.Unlock()
		if storage.down {
			return uploadedFileMetadata{}, errOfflineTestUnreachable
		}
		storage.upload(path, data, mtime)
		return testUploadedMetadata(int64(len(data)), mtime), nil
	}
	if storage.provider != nil {
		fs.providerBackend = storage.provider
		fs.backend = &providerRemoteBackend{provider: storage.provider}
		fs.uploadWorkingCopy = fs.uploadWorkingCopyToProvider
	}
	keeper, err := newOfflineKeeper(fs)
	if err != nil {
		t.Fatal(err)
	}
	fs.offline = keeper
	pending, err := newPendingUploads(fs)
	if err != nil {
		t.Fatal(err)
	}
	fs.pending = pending
	fs.writeSessionDir = pending.dir
	pending.restore()
	keeper.start()
	pending.start()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			fs.stopWebSync()
			pending.close()
			keeper.close()
			fs.closeRangeDownloads()
			vfs.destroy()
			cacheStore.StopMaintenance()
			_ = cacheStore.Close()
		})
	}
	t.Cleanup(stop)
	return fs, stop
}

func saveMountFile(t *testing.T, fs *RemoteFs, path string, ofst int64, content string, create bool) int {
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
	if n := fs.Write(path, []byte(content), ofst, fh); n != len(content) {
		t.Fatalf("Write %s returned %d", path, n)
	}
	return fs.Release(path, fh)
}

func storedContent(storage *offlineStorage, path string) (string, bool) {
	storage.mu.Lock()
	defer storage.mu.Unlock()
	content, ok := storage.files[path]
	return string(content), ok
}

func pendingRecords(t *testing.T, fs *RemoteFs) []pendingRecord {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(fs.pending.dir, "*"+pendingRecordSuffix))
	if err != nil {
		t.Fatal(err)
	}
	records := make([]pendingRecord, 0, len(matches))
	for _, match := range matches {
		data, err := os.ReadFile(match)
		if err != nil {
			t.Fatal(err)
		}
		var record pendingRecord
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

// pendingRecordCount counts the records without reading them, so a retry can
// remove them meanwhile.
func pendingRecordCount(t *testing.T, fs *RemoteFs) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(fs.pending.dir, "*"+pendingRecordSuffix))
	if err != nil {
		t.Fatal(err)
	}
	return len(matches)
}

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// storageAnswersAgain brings the storage back the way the mount notices it.
func storageAnswersAgain(fs *RemoteFs, storage *offlineStorage) {
	storage.setDown(false)
	fs.offline.markUnreachable()
	fs.offline.markReachable()
}

func TestPendingSavesAreUploadedWhenTheStorageAnswersAgain(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	if got := readMountFile(t, fs, "/docs/a.txt"); got != "alpha" {
		t.Fatalf("a.txt = %q", got)
	}

	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	if got := readMountFile(t, fs, "/docs/a.txt"); got != "alpha edited" {
		t.Fatalf("a.txt offline = %q", got)
	}
	// A file whose save waits can be saved again.
	if errc := saveMountFile(t, fs, "/docs/new.txt", 12, " twice", false); errc != 0 {
		t.Fatalf("saving new.txt again offline: errno %d", errc)
	}
	if got := readMountFile(t, fs, "/docs/new.txt"); got != "made offline twice" {
		t.Fatalf("new.txt offline = %q", got)
	}
	if records := pendingRecords(t, fs); len(records) != 2 {
		t.Fatalf("records = %+v, want 2", records)
	}
	if got, _ := storedContent(storage, "/docs/a.txt"); got != "alpha" {
		t.Fatalf("storage got a.txt = %q while down", got)
	}

	storageAnswersAgain(fs, storage)
	waitUntil(t, "both saves are uploaded", func() bool {
		a, _ := storedContent(storage, "/docs/a.txt")
		n, _ := storedContent(storage, "/docs/new.txt")
		return a == "alpha edited" && n == "made offline twice"
	})
	waitUntil(t, "the saves' records and working copies are removed", func() bool {
		entries, err := os.ReadDir(fs.pending.dir)
		return err == nil && len(entries) == 0
	})
}

func TestWaitingSaveOpensAfterItsInfoExpires(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	// Later in the outage, what the drive knows of the file and its folder is
	// out of date.
	for _, path := range []string{"/docs/new.txt", "/docs"} {
		node, _ := fs.vfs.fetch(path)
		node.expireInfo()
	}
	if got := readMountFile(t, fs, "/docs/new.txt"); got != "made offline" {
		t.Fatalf("new.txt = %q", got)
	}
}

// stalledSaveFs returns a mount whose first upload answers, then sends
// nothing until release is closed and ends with result. Later uploads go to
// storage.
func stalledSaveFs(t *testing.T, result error) (fs *RemoteFs, storage *offlineStorage, release chan struct{}, attempts *atomic.Int32) {
	t.Helper()
	timeout := fsyncTimeout
	fsyncTimeout = 300 * time.Millisecond
	t.Cleanup(func() { fsyncTimeout = timeout })
	storage = newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ = newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	upload := fs.uploadWorkingCopy
	release = make(chan struct{})
	attempts = &atomic.Int32{}
	fs.uploadWorkingCopy = func(ctx context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, fh uint64) (uploadedFileMetadata, error) {
		if attempts.Add(1) == 1 {
			storageAnswered(ctx)
			<-release
			if result != nil {
				return uploadedFileMetadata{}, result
			}
		}
		return upload(ctx, node, path, reader, mtime, fh)
	}
	return fs, storage, release, attempts
}

// A close doesn't fail when its upload stops sending, as when the network
// drops in the middle of a big save. The save waits for the storage, and the
// upload goes on: stopping it would leave part of the file on storage that
// writes in place, such as SFTP.
func TestStalledSaveSucceedsAndItsUploadGoesOn(t *testing.T) {
	fs, storage, release, attempts := stalledSaveFs(t, nil)

	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "saved while the network dropped", true); errc != 0 {
		t.Fatalf("saving new.txt: errno %d", errc)
	}
	if _, ok := storedContent(storage, "/docs/new.txt"); ok {
		t.Fatal("the storage has new.txt before its upload finished")
	}
	if got := readMountFile(t, fs, "/docs/new.txt"); got != "saved while the network dropped" {
		t.Fatalf("new.txt = %q", got)
	}

	close(release)
	waitUntil(t, "the save is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/new.txt")
		return got == "saved while the network dropped"
	})
	waitUntilNoWaitingSaves(t, fs)
	if n := attempts.Load(); n != 1 {
		t.Fatalf("%d uploads, want 1", n)
	}
}

// The stalled save's upload fails because the storage can't be reached, so the
// save is uploaded again once it answers.
func TestStalledSaveIsRetriedWhenItsUploadFails(t *testing.T) {
	fs, storage, release, _ := stalledSaveFs(t, errOfflineTestUnreachable)

	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "saved while the network dropped", true); errc != 0 {
		t.Fatalf("saving new.txt: errno %d", errc)
	}
	close(release)
	node, _ := fs.vfs.fetch("/docs/new.txt")
	waitUntil(t, "the failed upload waits for the storage", func() bool {
		session := node.getWriteSession()
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.uploadDeferred && !session.uploading
	})

	storageAnswersAgain(fs, storage)
	waitUntil(t, "the save is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/new.txt")
		return got == "saved while the network dropped"
	})
	waitUntilNoWaitingSaves(t, fs)
}

// Two closes that wait for the same stalled upload both succeed.
func TestOverlappingClosesOfAStalledSaveBothSucceed(t *testing.T) {
	fs, storage, release, _ := stalledSaveFs(t, nil)

	path := "/docs/new.txt"
	errc, first := fs.Create(path, fuse.O_RDWR|fuse.O_CREAT, 0o644)
	if errc != 0 {
		t.Fatalf("creating new.txt: errno %d", errc)
	}
	content := "saved from two handles"
	if n := fs.Write(path, []byte(content), 0, first); n != len(content) {
		t.Fatalf("Write returned %d", n)
	}
	errc, second := fs.Open(path, fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("opening new.txt again: errno %d", errc)
	}
	results := make(chan int, 2)
	for _, fh := range []uint64{first, second} {
		go func() { results <- fs.Flush(path, fh) }()
	}
	for range 2 {
		if errc := <-results; errc != 0 {
			t.Fatalf("Flush returned errno %d, want 0 for both closes", errc)
		}
	}

	close(release)
	fs.Release(path, first)
	fs.Release(path, second)
	waitUntil(t, "the save is uploaded", func() bool {
		got, _ := storedContent(storage, path)
		return got == content
	})
	waitUntilNoWaitingSaves(t, fs)
}

// The delete doesn't wait for the canceled upload, which still reads the
// working copy.
func TestDeletingAFileDuringItsUploadRemovesItsWorkingCopy(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	started, release := make(chan struct{}), make(chan struct{})
	fs.uploadWorkingCopy = func(ctx context.Context, _ *fsNode, _ string, _ uploadWorkingCopyReader, _ time.Time, _ uint64) (uploadedFileMetadata, error) {
		storageAnswered(ctx)
		close(started)
		<-release
		return uploadedFileMetadata{}, ctx.Err()
	}

	saved := make(chan int, 1)
	go func() { saved <- saveMountFile(t, fs, "/docs/new.txt", 0, "deleted while it uploads", true) }()
	<-started
	errc := fs.Unlink("/docs/new.txt")
	close(release)
	<-saved
	if errc != 0 {
		t.Fatalf("deleting new.txt: errno %d", errc)
	}
	waitUntilNoWaitingSaves(t, fs)
}

// waitUntilNoWaitingSaves waits until the uploads of the saves are done with
// their records and working copies.
func waitUntilNoWaitingSaves(t *testing.T, fs *RemoteFs) {
	t.Helper()
	waitUntil(t, "the saves' records and working copies are removed", func() bool {
		entries, err := os.ReadDir(fs.pending.dir)
		return err == nil && len(entries) == 0
	})
}

func TestSaveTheStorageDoesNotAnswerWaitsRightAway(t *testing.T) {
	timeout := offlineRemoteTimeout
	offlineRemoteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { offlineRemoteTimeout = timeout })
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	// The storage never answers.
	var attempts atomic.Int32
	fs.uploadWorkingCopy = func(ctx context.Context, _ *fsNode, _ string, _ uploadWorkingCopyReader, _ time.Time, _ uint64) (uploadedFileMetadata, error) {
		attempts.Add(1)
		<-ctx.Done()
		return uploadedFileMetadata{}, ctx.Err()
	}

	started := time.Now()
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt: errno %d", errc)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the save took %v", took)
	}
	if got := readMountFile(t, fs, "/docs/new.txt"); got != "made offline" {
		t.Fatalf("new.txt = %q", got)
	}
	// While the storage hasn't answered, the next save waits without trying.
	if errc := saveMountFile(t, fs, "/docs/other.txt", 0, "also offline", true); errc != 0 {
		t.Fatalf("saving other.txt: errno %d", errc)
	}
	if n := attempts.Load(); n != 1 {
		t.Fatalf("the storage was asked %d times, want once", n)
	}
	if n := pendingRecordCount(t, fs); n != 2 {
		t.Fatalf("%d records, want 2", n)
	}
}

func TestPendingSaveIsUploadedAfterARestart(t *testing.T) {
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	// Keeping the folder offline lets the drive mount without the storage.
	if err := first.KeepOffline("/docs", true); err != nil {
		t.Fatal(err)
	}
	waitForStates(t, first, map[string]OfflineState{"/docs": OfflineKept})
	storage.setDown(true)
	if errc := saveMountFile(t, first, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	stopFirst()

	second, _ := newPendingTestFs(t, storage, cacheDir)
	if err := second.Validate(); err != nil {
		t.Fatalf("mounting without the storage after the restart: %v", err)
	}
	if got := readMountFile(t, second, "/docs/new.txt"); got != "made offline" {
		t.Fatalf("new.txt after the restart = %q", got)
	}
	if _, ok := storedContent(storage, "/docs/new.txt"); ok {
		t.Fatal("new.txt was uploaded while the storage was down")
	}

	storageAnswersAgain(second, storage)
	waitUntil(t, "the save is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/new.txt")
		return got == "made offline"
	})
	waitUntil(t, "the save's record is removed", func() bool {
		return pendingRecordCount(t, second) == 0
	})
}

func TestRestartDuringAnEditUploadsTheLastSave(t *testing.T) {
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, first, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, first, "/docs/new.txt", 0, "first save", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	// The file is edited again, and the mount stops before the edit is saved.
	errc, fh := first.Open("/docs/new.txt", fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("Open: errno %d", errc)
	}
	if n := first.Write("/docs/new.txt", []byte("XX"), 0, fh); n != 2 {
		t.Fatalf("Write returned %d", n)
	}
	stopFirst()

	second, _ := newPendingTestFs(t, storage, cacheDir)
	if got := readMountFile(t, second, "/docs/new.txt"); got != "first save" {
		t.Fatalf("new.txt after the restart = %q, want the last save", got)
	}
	storageAnswersAgain(second, storage)
	waitUntil(t, "the last save is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/new.txt")
		return got == "first save"
	})
}

func TestRenamedPendingSaveIsUploadedUnderItsNewName(t *testing.T) {
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, first, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, first, "/docs/draft.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving draft.txt offline: errno %d", errc)
	}
	if errc := first.Rename("/docs/draft.txt", "/docs/final.txt"); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	if records := pendingRecords(t, first); len(records) != 1 || records[0].Path != "/docs/final.txt" {
		t.Fatalf("records = %+v, want final.txt", records)
	}
	stopFirst()

	second, _ := newPendingTestFs(t, storage, cacheDir)
	storageAnswersAgain(second, storage)
	waitUntil(t, "the save is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/final.txt")
		return got == "made offline"
	})
	if _, ok := storedContent(storage, "/docs/draft.txt"); ok {
		t.Fatal("the save was uploaded under its old name")
	}
}

func TestRenameOverAPendingSaveReplacesIt(t *testing.T) {
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, first, "/docs/a.txt")
	storage.setDown(true)
	// An app saves a file twice offline, the second time to a temporary file
	// that it renames over the first.
	if errc := saveMountFile(t, first, "/docs/report.txt", 0, "first version", true); errc != 0 {
		t.Fatalf("first save: errno %d", errc)
	}
	if errc := saveMountFile(t, first, "/docs/report.tmp", 0, "second version", true); errc != 0 {
		t.Fatalf("second save: errno %d", errc)
	}
	if errc := first.Rename("/docs/report.tmp", "/docs/report.txt"); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	if records := pendingRecords(t, first); len(records) != 1 || records[0].Path != "/docs/report.txt" {
		t.Fatalf("records = %+v, want only the renamed save", records)
	}
	stopFirst()

	second, _ := newPendingTestFs(t, storage, cacheDir)
	storageAnswersAgain(second, storage)
	waitUntil(t, "the second version is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/report.txt")
		return got == "second version"
	})
}

func TestRenamedPendingSaveOfAStoredFileMovesItOnTheStorage(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	// The file is on the storage, so renaming it needs the storage.
	if errc := fs.Rename("/docs/a.txt", "/docs/b.txt"); errc == 0 {
		t.Fatal("a stored file was renamed while the storage was down")
	}

	storage.setDown(false)
	if errc := fs.Rename("/docs/a.txt", "/docs/b.txt"); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	if records := pendingRecords(t, fs); len(records) != 1 || records[0].Path != "/docs/b.txt" {
		t.Fatalf("records = %+v, want b.txt", records)
	}
	fs.pending.kick()
	waitUntil(t, "the save is uploaded under the new name", func() bool {
		got, _ := storedContent(storage, "/docs/b.txt")
		return got == "alpha edited"
	})
	if _, ok := storedContent(storage, "/docs/a.txt"); ok {
		t.Fatal("the old name is still on the storage")
	}
}

func TestPendingSavesMoveWithTheirFolder(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}

	// The storage answers again, and the folder is renamed before the saves
	// are retried.
	storage.setDown(false)
	if errc := fs.Rename("/docs", "/papers"); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	fs.pending.kick()
	waitUntil(t, "the saves are uploaded under the new folder", func() bool {
		a, _ := storedContent(storage, "/papers/a.txt")
		n, _ := storedContent(storage, "/papers/new.txt")
		return a == "alpha edited" && n == "made offline"
	})
	for _, path := range []string{"/docs/a.txt", "/docs/new.txt"} {
		if _, ok := storedContent(storage, path); ok {
			t.Fatalf("%s is on the storage under the old folder", path)
		}
	}
}

func TestEditDuringARetryIsUploaded(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "first", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}

	// The storage answers again, and an app edits the file while its save is
	// being retried.
	storage.setDown(false)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	upload := fs.uploadWorkingCopy
	fs.uploadWorkingCopy = func(ctx context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, fh uint64) (uploadedFileMetadata, error) {
		once.Do(func() {
			close(started)
			<-release
		})
		return upload(ctx, node, path, reader, mtime, fh)
	}
	fs.pending.kick()
	<-started
	saved := make(chan int, 1)
	go func() { saved <- saveMountFile(t, fs, "/docs/new.txt", 0, "second", false) }()
	time.Sleep(100 * time.Millisecond)
	close(release)
	if errc := <-saved; errc != 0 {
		t.Fatalf("saving the edit: errno %d", errc)
	}
	waitUntil(t, "the edit is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/new.txt")
		return got == "second"
	})
}

func TestRenameDuringARetryOfAStoredFileMovesItOnTheStorage(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}

	// The storage answers again, and the file is renamed while its save is
	// being retried.
	storage.setDown(false)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	upload := fs.uploadWorkingCopy
	fs.uploadWorkingCopy = func(ctx context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, fh uint64) (uploadedFileMetadata, error) {
		once.Do(func() {
			close(started)
			<-release
		})
		return upload(ctx, node, path, reader, mtime, fh)
	}
	fs.pending.kick()
	<-started
	renamed := make(chan int, 1)
	go func() { renamed <- fs.Rename("/docs/a.txt", "/docs/b.txt") }()
	time.Sleep(100 * time.Millisecond)
	close(release)
	if errc := <-renamed; errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	waitUntil(t, "the edit is on the storage under the new name", func() bool {
		got, _ := storedContent(storage, "/docs/b.txt")
		return got == "alpha edited"
	})
	if _, ok := storedContent(storage, "/docs/a.txt"); ok {
		t.Fatal("the old name is still on the storage")
	}
}

func TestDeletingAnEditedFileOfflineDeletesItFromTheStorage(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	if errc := fs.Unlink("/docs/a.txt"); errc != 0 {
		t.Fatalf("Unlink while the storage is down: errno %d", errc)
	}
	if n := pendingRecordCount(t, fs); n != 0 {
		t.Fatalf("%d save records after the delete, want none", n)
	}

	// The storage still has the version a.txt was before the edit.
	storageAnswersAgain(fs, storage)
	waitUntil(t, "a.txt is deleted from the storage", func() bool {
		_, ok := storedContent(storage, "/docs/a.txt")
		return !ok
	})
}

func TestFolderRenameDuringARetryMovesTheSaveWithIt(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}

	// The storage answers again, and the folder is renamed while the save is
	// being retried.
	storage.setDown(false)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	upload := fs.uploadWorkingCopy
	fs.uploadWorkingCopy = func(ctx context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, fh uint64) (uploadedFileMetadata, error) {
		once.Do(func() {
			close(started)
			<-release
		})
		return upload(ctx, node, path, reader, mtime, fh)
	}
	fs.pending.kick()
	<-started
	renamed := make(chan int, 1)
	go func() { renamed <- fs.Rename("/docs", "/papers") }()
	time.Sleep(100 * time.Millisecond)
	close(release)
	if errc := <-renamed; errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	waitUntil(t, "the edit is on the storage under the new folder", func() bool {
		got, _ := storedContent(storage, "/papers/a.txt")
		return got == "alpha edited"
	})
	if _, ok := storedContent(storage, "/docs/a.txt"); ok {
		t.Fatal("the old folder is back on the storage")
	}
}

func shortOfflineTimeout(t *testing.T) {
	timeout := offlineRemoteTimeout
	offlineRemoteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { offlineRemoteTimeout = timeout })
}

func waitingDeleteCount(t *testing.T, fs *RemoteFs) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(fs.pending.dir, "*"+pendingDeleteSuffix))
	if err != nil {
		t.Fatal(err)
	}
	return len(matches)
}

func TestDeleteWhileTheStorageIsDownWaitsForIt(t *testing.T) {
	shortOfflineTimeout(t)
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha", "/docs/b.txt": "bravo"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, first, "/docs/a.txt")
	storage.setDown(true)
	started := time.Now()
	if errc := first.Unlink("/docs/b.txt"); errc != 0 {
		t.Fatalf("Unlink while the storage is down: errno %d", errc)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the delete took %v", took)
	}
	if _, ok := first.vfs.fetch("/docs/b.txt"); ok {
		t.Fatal("b.txt still shows after it was deleted")
	}
	stopFirst()

	second, _ := newPendingTestFs(t, storage, cacheDir)
	storageAnswersAgain(second, storage)
	waitUntil(t, "b.txt is deleted from the storage", func() bool {
		_, ok := storedContent(storage, "/docs/b.txt")
		return !ok
	})
	waitUntil(t, "the delete's record is removed", func() bool { return waitingDeleteCount(t, second) == 0 })
	if got, _ := storedContent(storage, "/docs/a.txt"); got != "alpha" {
		t.Fatalf("a.txt = %q", got)
	}
}

func TestDeletedFileStaysHiddenUntilItsDeleteRuns(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha", "/docs/b.txt": "bravo"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := fs.Unlink("/docs/b.txt"); errc != 0 {
		t.Fatalf("Unlink: errno %d", errc)
	}
	// The storage answers again before the delete is retried.
	storage.setDown(false)
	childPaths, err := fs.listDirContext(context.Background(), "/docs")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(childNames(childPaths), ","); got != "a.txt" {
		t.Fatalf("/docs lists %q, want a.txt", got)
	}
	fs.pending.kick()
	waitUntil(t, "b.txt is deleted from the storage", func() bool {
		_, ok := storedContent(storage, "/docs/b.txt")
		return !ok
	})
}

func TestWaitingDeleteKeepsAFileChangedOnTheStorage(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha", "/docs/b.txt": "bravo"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := fs.Unlink("/docs/b.txt"); errc != 0 {
		t.Fatalf("Unlink: errno %d", errc)
	}
	// Someone else changes b.txt on the storage meanwhile.
	storage.set("/docs/b.txt", "changed elsewhere")
	storageAnswersAgain(fs, storage)
	waitUntil(t, "the delete's record is removed", func() bool { return waitingDeleteCount(t, fs) == 0 })
	if got, _ := storedContent(storage, "/docs/b.txt"); got != "changed elsewhere" {
		t.Fatalf("b.txt on the storage = %q, want the newer version kept", got)
	}
}

func newPendingTestFilescomfs(t *testing.T, remote *RemoteFs) *Filescomfs {
	t.Helper()
	ignore, err := ignoreFromPatterns(nil)
	if err != nil {
		t.Fatal(err)
	}
	logger := lib.NewLeveledLogger(lib.NullLogger{})
	return &Filescomfs{remote: remote, local: newLocalFs(MountParams{TmpFsPath: t.TempDir()}, remote.vfs, logger), vfs: remote.vfs, log: logger, ignore: ignore}
}

// officeSave saves path the way Office does: it writes the new version to a
// temporary file, moves the file to a backup name, puts the temporary file in
// its place, and deletes the backup. The drive keeps both temporary names on
// this computer.
func officeSave(t *testing.T, fs *Filescomfs, path, content string) {
	t.Helper()
	dir := path_lib.Dir(path)
	tmp, backup := dir+"/~WRD0000.tmp", dir+"/~WRL0001.tmp"
	errc, fh := fs.Create(tmp, fuse.O_RDWR|fuse.O_CREAT, 0o644)
	if errc != 0 {
		t.Fatalf("Create %s: errno %d", tmp, errc)
	}
	if n := fs.Write(tmp, []byte(content), 0, fh); n != len(content) {
		t.Fatalf("Write %s returned %d", tmp, n)
	}
	if errc := fs.Release(tmp, fh); errc != 0 {
		t.Fatalf("Release %s: errno %d", tmp, errc)
	}
	if errc := fs.Rename(path, backup); errc != 0 {
		t.Fatalf("moving %s to the backup name: errno %d", path, errc)
	}
	if errc := fs.Rename(tmp, path); errc != 0 {
		t.Fatalf("moving the new version to %s: errno %d", path, errc)
	}
	if errc := fs.Unlink(backup); errc != 0 {
		t.Fatalf("deleting the backup: errno %d", errc)
	}
}

// listedNames returns the names the mount lists in dir.
func listedNames(t *testing.T, fs *Filescomfs, dir string) []string {
	t.Helper()
	var names []string
	if errc := fs.Readdir(dir, func(name string, _ *fuse.Stat_t, _ int64) bool {
		if name != "." && name != ".." {
			names = append(names, name)
		}
		return true
	}, 0, ^uint64(0)); errc != 0 {
		t.Fatalf("Readdir(%q): errno %d", dir, errc)
	}
	return names
}

func TestOfficeSavesWhileTheStorageIsDownAreUploadedLater(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/report.docx": "version 1"})
	remote, _ := newPendingTestFs(t, storage, privateTempDir(t))
	if got := readMountFile(t, remote, "/docs/report.docx"); got != "version 1" {
		t.Fatalf("report.docx = %q", got)
	}
	fs := newPendingTestFilescomfs(t, remote)
	storage.setDown(true)
	for _, version := range []string{"version 2", "version 3"} {
		officeSave(t, fs, "/docs/report.docx", version)
		if got := readMountFile(t, remote, "/docs/report.docx"); got != version {
			t.Fatalf("report.docx after saving %q offline = %q", version, got)
		}
	}
	if names := listedNames(t, fs, "/docs"); !slices.Equal(names, []string{"report.docx"}) {
		t.Fatalf("/docs lists %v after the saves, want only report.docx", names)
	}

	storageAnswersAgain(remote, storage)
	waitUntil(t, "the last version is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/report.docx")
		return got == "version 3"
	})
	waitUntil(t, "nothing waits for the storage", func() bool {
		return pendingRecordCount(t, remote) == 0 && waitingDeleteCount(t, remote) == 0
	})
	storage.mu.Lock()
	defer storage.mu.Unlock()
	for name := range storage.files {
		if strings.Contains(name, "~W") {
			t.Fatalf("a temporary file reached the storage: %s", name)
		}
	}
}

func TestMovingAWaitingSaveToATemporaryNameKeepsItOnTheStorage(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/report.docx": "version 1"})
	remote, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, remote, "/docs/report.docx")
	fs := newPendingTestFilescomfs(t, remote)
	storage.setDown(true)
	if errc := saveMountFile(t, remote, "/docs/report.docx", 0, "version 2", false); errc != 0 {
		t.Fatalf("saving report.docx offline: errno %d", errc)
	}
	// The storage answers again, and the file is moved to a temporary name
	// before its save is retried.
	node, _ := remote.vfs.fetch("/docs/report.docx")
	release := remote.holdRetries(node)
	storage.setDown(false)
	remote.offline.markReachable()
	backup := "/docs/~WRL0001.tmp"
	if errc := fs.Rename("/docs/report.docx", backup); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	if got := readMountFile(t, remote, backup); got != "version 2" {
		t.Fatalf("the moved file has %q, want the waiting save", got)
	}
	release()
	remote.pending.kick()
	waitUntil(t, "the save is uploaded under the temporary name", func() bool {
		got, _ := storedContent(storage, backup)
		return got == "version 2"
	})
	if _, ok := storedContent(storage, "/docs/report.docx"); ok {
		t.Fatal("the old name is still on the storage")
	}
}

func TestMovingANewEmptyFileToATemporaryNameTransfersNothing(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/report.docx": "version 1"})
	remote, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, remote, "/docs/report.docx")
	fs := newPendingTestFilescomfs(t, remote)
	publisher := &captureEventPublisher{}
	remote.events = publisher
	// Word saves a new document by making it empty first, then moving it to a
	// backup name and putting the document in its place.
	errc, fh := fs.Create("/docs/new.docx", fuse.O_RDWR|fuse.O_CREAT, 0o644)
	if errc != 0 {
		t.Fatalf("Create: errno %d", errc)
	}
	if errc := fs.Release("/docs/new.docx", fh); errc != 0 {
		t.Fatalf("Release: errno %d", errc)
	}
	backup := "/docs/~WRL0001.tmp"
	if errc := fs.Rename("/docs/new.docx", backup); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	var stat fuse.Stat_t
	if errc := fs.Getattr(backup, &stat, ^uint64(0)); errc != 0 || stat.Size != 0 {
		t.Fatalf("Getattr of the moved file: errno %d, size %d, want an empty file", errc, stat.Size)
	}
	if errc := fs.Unlink(backup); errc != 0 {
		t.Fatalf("Unlink: errno %d", errc)
	}
	if transfers := publisher.transferEvents(); len(transfers) != 0 {
		t.Fatalf("the rename reported %d transfers, want none: %+v", len(transfers), transfers)
	}
	for _, path := range []string{"/docs/new.docx", backup} {
		if _, ok := storedContent(storage, path); ok {
			t.Fatalf("%s reached the storage", path)
		}
	}
}

func TestDeletedPendingSaveIsNotUploaded(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	// It never reached the storage, so it can be deleted offline.
	if errc := fs.Unlink("/docs/new.txt"); errc != 0 {
		t.Fatalf("Unlink: errno %d", errc)
	}
	storage.setDown(false)
	if entries, err := os.ReadDir(fs.pending.dir); err != nil || len(entries) != 0 {
		t.Fatalf("pending folder after the delete: %v %v", entries, err)
	}

	fs.pending.kick()
	time.Sleep(200 * time.Millisecond)
	if _, ok := storedContent(storage, "/docs/new.txt"); ok {
		t.Fatal("a deleted file was uploaded")
	}
}

func TestStoppingTheMountEndsARetryUnderWay(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, stop := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}

	started := make(chan struct{})
	var ended atomic.Bool
	fs.uploadWorkingCopy = func(ctx context.Context, _ *fsNode, _ string, _ uploadWorkingCopyReader, _ time.Time, _ uint64) (uploadedFileMetadata, error) {
		close(started)
		<-ctx.Done()
		// An upload takes a moment to stop.
		time.Sleep(100 * time.Millisecond)
		ended.Store(true)
		return uploadedFileMetadata{}, ctx.Err()
	}
	// The storage answers the retry's check, and the upload hangs.
	storage.setDown(false)
	fs.pending.kick()
	<-started
	stop()
	if !ended.Load() {
		t.Fatal("the retry was still uploading after the mount stopped")
	}
	if records := pendingRecords(t, fs); len(records) != 1 {
		t.Fatalf("records = %+v, want the save for the next mount", records)
	}
}

func TestClosingAnUnchangedWaitingSaveDoesNotUploadItAgain(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	var attempts atomic.Int32
	upload := fs.uploadWorkingCopy
	fs.uploadWorkingCopy = func(ctx context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, fh uint64) (uploadedFileMetadata, error) {
		attempts.Add(1)
		return upload(ctx, node, path, reader, mtime, fh)
	}

	// A close flushes and then releases the file.
	errc, fh := fs.Create("/docs/new.txt", fuse.O_RDWR|fuse.O_CREAT, 0o644)
	if errc != 0 {
		t.Fatalf("Create: errno %d", errc)
	}
	if n := fs.Write("/docs/new.txt", []byte("made offline"), 0, fh); n != 12 {
		t.Fatalf("Write returned %d", n)
	}
	if errc := fs.Flush("/docs/new.txt", fh); errc != 0 {
		t.Fatalf("Flush: errno %d", errc)
	}
	if errc := fs.Release("/docs/new.txt", fh); errc != 0 {
		t.Fatalf("Release: errno %d", errc)
	}
	if n := attempts.Load(); n != 1 {
		t.Fatalf("the save was uploaded %d times, want once", n)
	}
}

func TestSaveRefusedOnRetryStaysOnThisComputer(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}

	// The storage answers again but refuses the save, which the app was told
	// worked.
	var attempts atomic.Int32
	fs.uploadWorkingCopy = func(context.Context, *fsNode, string, uploadWorkingCopyReader, time.Time, uint64) (uploadedFileMetadata, error) {
		attempts.Add(1)
		return uploadedFileMetadata{}, iofs.ErrPermission
	}
	storage.setDown(false)
	fs.pending.kick()
	node, _ := fs.vfs.fetch("/docs/new.txt")
	waitUntil(t, "the retry is refused", func() bool { return node.poisonedWriteSessionErr() != nil })

	if got := readMountFile(t, fs, "/docs/new.txt"); got != "made offline" {
		t.Fatalf("new.txt after the refusal = %q", got)
	}
	if records := pendingRecords(t, fs); len(records) != 1 {
		t.Fatalf("records = %+v, want the refused save", records)
	}
	fs.pending.kick()
	time.Sleep(200 * time.Millisecond)
	if n := attempts.Load(); n != 1 {
		t.Fatalf("a refused save was retried %d times in the same run", n)
	}
}

func TestSaveRefusedByS3IsNotKeptForRetry(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	fs.uploadWorkingCopy = func(context.Context, *fsNode, string, uploadWorkingCopyReader, time.Time, uint64) (uploadedFileMetadata, error) {
		return uploadedFileMetadata{}, lib.S3Error{Code: "AccessDenied", Message: "Access Denied"}
	}
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "refused", true); errc == 0 {
		t.Fatal("a save S3 refused reported success")
	}
	if n := pendingRecordCount(t, fs); n != 0 {
		t.Fatalf("%d records, want none", n)
	}
}

func TestSaveThatARetryCantFixIsNotKept(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	var attempts atomic.Int32
	fs.uploadWorkingCopy = func(context.Context, *fsNode, string, uploadWorkingCopyReader, time.Time, uint64) (uploadedFileMetadata, error) {
		attempts.Add(1)
		return uploadedFileMetadata{}, iofs.ErrPermission
	}
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "refused", true); errc == 0 {
		t.Fatal("a refused save reported success")
	}
	if records := pendingRecords(t, fs); len(records) != 0 {
		t.Fatalf("records = %+v, want none", records)
	}
	fs.pending.kick()
	time.Sleep(200 * time.Millisecond)
	if n := attempts.Load(); n != 1 {
		t.Fatalf("a refused save was uploaded %d times", n)
	}
}

func TestAChangeDuringAnUploadIsUploadedNext(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	started, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	upload := fs.uploadWorkingCopy
	fs.uploadWorkingCopy = func(ctx context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, fh uint64) (uploadedFileMetadata, error) {
		once.Do(func() {
			close(started)
			<-finish
		})
		return upload(ctx, node, path, reader, mtime, fh)
	}
	errc, fh := fs.Open("/docs/a.txt", fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("Open: errno %d", errc)
	}
	if n := fs.Write("/docs/a.txt", []byte("bravo"), 0, fh); n != 5 {
		t.Fatalf("Write returned %d", n)
	}
	flushed := make(chan int, 1)
	go func() { flushed <- fs.Flush("/docs/a.txt", fh) }()
	<-started

	// The app writes again while its first save uploads.
	if n := fs.Write("/docs/a.txt", []byte("charlie"), 0, fh); n != 7 {
		t.Fatalf("Write returned %d", n)
	}
	close(finish)
	if errc := <-flushed; errc != 0 {
		t.Fatalf("Flush: errno %d", errc)
	}
	if errc := fs.Release("/docs/a.txt", fh); errc != 0 {
		t.Fatalf("Release: errno %d", errc)
	}
	waitUntil(t, "the change is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/a.txt")
		return got == "charlie"
	})
}

func TestAFileOpenedAgainDuringItsUploadKeepsItsChanges(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	started, finish := make(chan struct{}), make(chan struct{})
	var once sync.Once
	upload := fs.uploadWorkingCopy
	fs.uploadWorkingCopy = func(ctx context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, fh uint64) (uploadedFileMetadata, error) {
		once.Do(func() {
			close(started)
			<-finish
		})
		return upload(ctx, node, path, reader, mtime, fh)
	}
	errc, first := fs.Open("/docs/a.txt", fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("Open: errno %d", errc)
	}
	if n := fs.Write("/docs/a.txt", []byte("bravo"), 0, first); n != 5 {
		t.Fatalf("Write returned %d", n)
	}
	closed := make(chan int, 1)
	go func() { closed <- fs.Release("/docs/a.txt", first) }()
	<-started

	// Another app opens the file and changes it while the first close uploads.
	errc, second := fs.Open("/docs/a.txt", fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("Open: errno %d", errc)
	}
	if n := fs.Write("/docs/a.txt", []byte("charlie"), 0, second); n != 7 {
		t.Fatalf("Write returned %d", n)
	}
	close(finish)
	if errc := <-closed; errc != 0 {
		t.Fatalf("Release: errno %d", errc)
	}
	if errc := fs.Release("/docs/a.txt", second); errc != 0 {
		t.Fatalf("Release: errno %d", errc)
	}
	waitUntil(t, "the second app's change is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/a.txt")
		return got == "charlie"
	})
}

func TestRenameOverAFileWhoseSaveIsRetriedKeepsTheRenamedFile(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha", "/docs/b.txt": "bravo"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	readMountFile(t, fs, "/docs/b.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/b.txt", 0, "bravo two", false); errc != 0 {
		t.Fatalf("saving b.txt offline: errno %d", errc)
	}

	// The storage answers again, and a.txt is renamed over b.txt while b.txt's
	// save is retried. The storage already has the whole upload when the
	// rename would cancel it.
	started, finish := make(chan struct{}), make(chan struct{})
	upload := fs.uploadWorkingCopy
	fs.uploadWorkingCopy = func(ctx context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, fh uint64) (uploadedFileMetadata, error) {
		if path == "/docs/b.txt" {
			close(started)
			<-finish
			ctx = context.WithoutCancel(ctx)
		}
		return upload(ctx, node, path, reader, mtime, fh)
	}
	storage.setDown(false)
	fs.pending.kick()
	<-started
	renamed := make(chan int, 1)
	go func() { renamed <- fs.Rename("/docs/a.txt", "/docs/b.txt") }()
	time.Sleep(100 * time.Millisecond)
	close(finish)
	if errc := <-renamed; errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	waitUntil(t, "nothing waits for the storage", func() bool { return pendingRecordCount(t, fs) == 0 })
	if got, _ := storedContent(storage, "/docs/b.txt"); got != "alpha" {
		t.Fatalf("b.txt on the storage = %q, want the renamed a.txt", got)
	}
}

func TestAFailedSaveOverAWaitingSaveKeepsIt(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/b.txt": "bravo"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/b.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/b.txt", 0, "bravo two", false); errc != 0 {
		t.Fatalf("saving b.txt offline: errno %d", errc)
	}
	// Moving a file over b.txt fails, here because the file can't be read.
	replaced, _ := fs.vfs.fetch("/docs/b.txt")
	if _, err := fs.uploadForRename(filepath.Join(t.TempDir(), "gone.txt"), "/docs/b.txt", replaced); err == nil {
		t.Fatal("moving a missing file over b.txt worked")
	}
	if n := pendingRecordCount(t, fs); n != 1 {
		t.Fatalf("records = %d, want b.txt's save kept", n)
	}
	if got := readMountFile(t, fs, "/docs/b.txt"); got != "bravo two" {
		t.Fatalf("b.txt = %q, want its waiting save", got)
	}
}

func TestClosingAWaitingSaveAfterTheStorageAnswersUploadsIt(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	errc, fh := fs.Open("/docs/a.txt", fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("Open: errno %d", errc)
	}
	if n := fs.Write("/docs/a.txt", []byte("bravo"), 0, fh); n != 5 {
		t.Fatalf("Write returned %d", n)
	}
	if errc := fs.Flush("/docs/a.txt", fh); errc != 0 {
		t.Fatalf("Flush: errno %d", errc)
	}

	// The storage answers again while the app still has the file open, so the
	// retries leave its save for later.
	storageAnswersAgain(fs, storage)
	waitUntil(t, "the retries pass", func() bool {
		fs.pending.mu.Lock()
		defer fs.pending.mu.Unlock()
		return !fs.pending.running
	})
	if errc := fs.Release("/docs/a.txt", fh); errc != 0 {
		t.Fatalf("Release: errno %d", errc)
	}
	waitUntil(t, "the save is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/a.txt")
		return got == "bravo"
	})
}

func TestDeletingAnEditedFileAfterARestartOfflineDeletesItFromTheStorage(t *testing.T) {
	shortOfflineTimeout(t)
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, first, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, first, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	stopFirst()

	second, _ := newPendingTestFs(t, storage, cacheDir)
	if errc := second.Unlink("/docs/a.txt"); errc != 0 {
		t.Fatalf("Unlink while the storage is down: errno %d", errc)
	}
	// The storage still has the version a.txt was before the edit.
	storageAnswersAgain(second, storage)
	waitUntil(t, "a.txt is deleted from the storage", func() bool {
		_, ok := storedContent(storage, "/docs/a.txt")
		return !ok
	})
}

func TestDeletingAFileWhileItsSaveIsRetriedDeletesItFromTheStorage(t *testing.T) {
	shortOfflineTimeout(t)
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, first, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, first, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	stopFirst()

	// After a restart a.txt shows the waiting save, and a retry of the save is
	// uploading when the file is deleted.
	second, _ := newPendingTestFs(t, storage, cacheDir)
	waitUntil(t, "the retry at mount start ends", func() bool {
		second.pending.mu.Lock()
		defer second.pending.mu.Unlock()
		return !second.pending.running
	})
	node, _ := second.vfs.fetch("/docs/a.txt")
	session := node.getWriteSession()
	session.mu.Lock()
	session.uploading, session.finalizing = true, true
	session.mu.Unlock()
	if errc := second.Unlink("/docs/a.txt"); errc != 0 {
		t.Fatalf("Unlink while the storage is down: errno %d", errc)
	}
	// The storage still has the version a.txt was before the edit.
	storageAnswersAgain(second, storage)
	waitUntil(t, "a.txt is deleted from the storage", func() bool {
		_, ok := storedContent(storage, "/docs/a.txt")
		return !ok
	})
}

func TestRenameOverAFileDeletedOfflineShowsTheRenamedFile(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha", "/docs/b.txt": "bravo"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	readMountFile(t, fs, "/docs/b.txt")
	storage.setDown(true)
	if errc := fs.Unlink("/docs/b.txt"); errc != 0 {
		t.Fatalf("Unlink while the storage is down: errno %d", errc)
	}

	// The storage answers again, and a.txt is renamed to b.txt before the
	// delete runs.
	storage.setDown(false)
	if errc := fs.Rename("/docs/a.txt", "/docs/b.txt"); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	if names := refreshDirectory(t, fs, "/docs"); !slices.Equal(names, []string{"b.txt"}) {
		t.Fatalf("/docs lists %v, want b.txt", names)
	}
	if n := waitingDeleteCount(t, fs); n != 0 {
		t.Fatalf("%d deletes wait, want none", n)
	}
}

func TestFileDeletedOfflineStaysDeletedWhenItsFolderIsRenamed(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/sub/a.txt": "alpha", "/docs/sub/b.txt": "bravo"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/sub/a.txt")
	storage.setDown(true)
	if errc := fs.Unlink("/docs/sub/a.txt"); errc != 0 {
		t.Fatalf("Unlink while the storage is down: errno %d", errc)
	}

	// The storage answers again, and the folder is renamed before the delete
	// runs.
	storage.setDown(false)
	if errc := fs.Rename("/docs/sub", "/docs/moved"); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	storageAnswersAgain(fs, storage)
	waitUntil(t, "the delete runs", func() bool { return waitingDeleteCount(t, fs) == 0 })
	if _, ok := storedContent(storage, "/docs/moved/a.txt"); ok {
		t.Fatal("a.txt came back in the renamed folder")
	}
	if got, _ := storedContent(storage, "/docs/moved/b.txt"); got != "bravo" {
		t.Fatalf("b.txt in the renamed folder = %q", got)
	}
}

func TestFsyncOfASaveWaitingForTheStorageSucceeds(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	errc, fh := fs.Open("/docs/a.txt", fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("Open: errno %d", errc)
	}
	if n := fs.Write("/docs/a.txt", []byte("bravo"), 0, fh); n != 5 {
		t.Fatalf("Write returned %d", n)
	}
	if errc := fs.Fsync("/docs/a.txt", false, fh); errc != 0 {
		t.Fatalf("Fsync while the storage is down: errno %d", errc)
	}
	if errc := fs.Release("/docs/a.txt", fh); errc != 0 {
		t.Fatalf("Release: errno %d", errc)
	}
	if n := pendingRecordCount(t, fs); n != 1 {
		t.Fatalf("records = %d, want the save", n)
	}
}

// testLocks counts the Files.com locks a mount takes and deletes.
type testLocks struct {
	mu      sync.Mutex
	created int
	deleted int
}

func (l *testLocks) counts() (int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.created, l.deleted
}

// withTestLocks turns on Files.com locks for fs. The storage refuses lock
// calls while it is down.
func withTestLocks(fs *RemoteFs, storage *offlineStorage) *testLocks {
	locks := &testLocks{}
	down := func() bool {
		storage.mu.Lock()
		defer storage.mu.Unlock()
		return storage.down
	}
	backend := storage.backend()
	backend.createLockFunc = func(params files_sdk.LockCreateParams, _ ...files_sdk.RequestResponseOption) (files_sdk.Lock, error) {
		if down() {
			return files_sdk.Lock{}, errOfflineTestUnreachable
		}
		locks.mu.Lock()
		defer locks.mu.Unlock()
		locks.created++
		return files_sdk.Lock{Path: params.Path, Token: "token"}, nil
	}
	backend.deleteLockFunc = func(files_sdk.LockDeleteParams, ...files_sdk.RequestResponseOption) error {
		if down() {
			return errOfflineTestUnreachable
		}
		locks.mu.Lock()
		defer locks.mu.Unlock()
		locks.deleted++
		return nil
	}
	backend.listLocksForFunc = func(files_sdk.LockListForParams, ...files_sdk.RequestResponseOption) (remoteLockIter, error) {
		return noLocks{}, nil
	}
	fs.backend = backend
	fs.disableLocking = false
	return locks
}

// noLocks lists no locks.
type noLocks struct{}

func (noLocks) Next() bool { return false }

func (noLocks) Lock() files_sdk.Lock { return files_sdk.Lock{} }

func (noLocks) Err() error { return nil }

func TestSavingWhileTheStorageIsDownTakesNoLock(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	locks := withTestLocks(fs, storage)
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	if created, _ := locks.counts(); created != 0 {
		t.Fatalf("%d locks taken while the storage is down", created)
	}

	storageAnswersAgain(fs, storage)
	waitUntil(t, "the save is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/a.txt")
		return got == "alpha edited"
	})
	if created, deleted := locks.counts(); created != 0 || deleted != 0 {
		t.Fatalf("locks created %d, deleted %d, want none", created, deleted)
	}
}

func TestClosingAFileWhileTheStorageIsDownUnlocksItLater(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	locks := withTestLocks(fs, storage)
	readMountFile(t, fs, "/docs/a.txt")
	errc, fh := fs.Open("/docs/a.txt", fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("Open: errno %d", errc)
	}
	if created, _ := locks.counts(); created != 1 {
		t.Fatalf("%d locks taken when opening a.txt, want 1", created)
	}

	// The storage stops answering before the file is saved and closed.
	storage.setDown(true)
	if n := fs.Write("/docs/a.txt", []byte(" edited"), 5, fh); n != 7 {
		t.Fatalf("Write returned %d", n)
	}
	if errc := fs.Release("/docs/a.txt", fh); errc != 0 {
		t.Fatalf("Release: errno %d", errc)
	}
	// Opening it again takes the lock over: the storage still has it.
	if errc := saveMountFile(t, fs, "/docs/a.txt", 0, "ALPHA", false); errc != 0 {
		t.Fatalf("saving a.txt again offline: errno %d", errc)
	}
	if created, deleted := locks.counts(); created != 1 || deleted != 0 {
		t.Fatalf("locks created %d, deleted %d while the storage is down, want 1 and 0", created, deleted)
	}

	storageAnswersAgain(fs, storage)
	waitUntil(t, "the lock is deleted", func() bool {
		_, deleted := locks.counts()
		fs.lockMapMutex.Lock()
		defer fs.lockMapMutex.Unlock()
		return deleted == 1 && len(fs.lockMap) == 0
	})
	waitUntil(t, "the save is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/a.txt")
		return got == "ALPHA edited"
	})
}

func TestListingShowsTheSizeOfSavesWaitingForTheStorage(t *testing.T) {
	shortOfflineTimeout(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	sizes := make(map[string]int64)
	if errc := fs.Readdir("/docs", func(name string, stat *fuse.Stat_t, _ int64) bool {
		if stat != nil {
			sizes[name] = stat.Size
		}
		return true
	}, 0, ^uint64(0)); errc != 0 {
		t.Fatalf("Readdir: errno %d", errc)
	}
	if sizes["a.txt"] != int64(len("alpha edited")) || sizes["new.txt"] != int64(len("made offline")) {
		t.Fatalf("/docs lists sizes %v, want the saved sizes 12 and 12", sizes)
	}
}

func TestWaitingSaveOfAFileChangedOnTheStorageUploadsNextToIt(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	// Someone else saves a.txt on the storage meanwhile.
	storage.set("/docs/a.txt", "changed elsewhere")

	storageAnswersAgain(fs, storage)
	waitUntil(t, "this computer's version is uploaded next to theirs", func() bool {
		got, _ := storedContent(storage, "/docs/a_2.txt")
		return got == "alpha edited"
	})
	if got, _ := storedContent(storage, "/docs/a.txt"); got != "changed elsewhere" {
		t.Fatalf("a.txt on the storage = %q, want their version kept", got)
	}
	waitUntil(t, "the save's record is removed", func() bool { return pendingRecordCount(t, fs) == 0 })
	if got := readMountFile(t, fs, "/docs/a.txt"); got != "changed elsewhere" {
		t.Fatalf("a.txt on the drive = %q, want their version", got)
	}
	if got := readMountFile(t, fs, "/docs/a_2.txt"); got != "alpha edited" {
		t.Fatalf("a_2.txt on the drive = %q", got)
	}
}

func TestNewFileSavedOfflineWhoseNameIsTakenUploadsNextToIt(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha", "/docs/new_2.txt": "taken too"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "mine", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	storage.set("/docs/new.txt", "theirs")

	storageAnswersAgain(fs, storage)
	waitUntil(t, "the new file is uploaded under the next free name", func() bool {
		got, _ := storedContent(storage, "/docs/new_3.txt")
		return got == "mine"
	})
	for path, want := range map[string]string{"/docs/new.txt": "theirs", "/docs/new_2.txt": "taken too"} {
		if got, _ := storedContent(storage, path); got != want {
			t.Fatalf("%v on the storage = %q, want %q", path, got, want)
		}
	}
}

func TestWaitingSaveOfAFileChangedOnTheStorageUploadsNextToItAfterARestart(t *testing.T) {
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, first, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, first, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	stopFirst()
	storage.set("/docs/a.txt", "changed elsewhere")

	second, _ := newPendingTestFs(t, storage, cacheDir)
	storageAnswersAgain(second, storage)
	waitUntil(t, "this computer's version is uploaded next to theirs", func() bool {
		got, _ := storedContent(storage, "/docs/a_2.txt")
		return got == "alpha edited"
	})
	if got, _ := storedContent(storage, "/docs/a.txt"); got != "changed elsewhere" {
		t.Fatalf("a.txt on the storage = %q, want their version kept", got)
	}
}

func TestSaveWaitingAfterAnUploadOfTheSameOpenFileReplacesIt(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	errc, fh := fs.Open("/docs/a.txt", fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("Open: errno %d", errc)
	}
	fs.Write("/docs/a.txt", []byte(" one"), 5, fh)
	if errc := fs.Flush("/docs/a.txt", fh); errc != 0 {
		t.Fatalf("first save: errno %d", errc)
	}
	if got, _ := storedContent(storage, "/docs/a.txt"); got != "alpha one" {
		t.Fatalf("a.txt on the storage = %q after the first save", got)
	}
	storage.setDown(true)
	fs.Write("/docs/a.txt", []byte(" two"), 9, fh)
	if errc := fs.Release("/docs/a.txt", fh); errc != 0 {
		t.Fatalf("second save offline: errno %d", errc)
	}

	// The storage still has this computer's first save, so the second one
	// replaces it.
	storageAnswersAgain(fs, storage)
	waitUntil(t, "the second save is uploaded", func() bool {
		got, _ := storedContent(storage, "/docs/a.txt")
		return got == "alpha one two"
	})
	if _, ok := storedContent(storage, "/docs/a_2.txt"); ok {
		t.Fatal("the second save was uploaded as a_2.txt")
	}
}

// waitingWorkingCopy returns the path of the only working copy waiting for
// the storage in fs's disk cache.
func waitingWorkingCopy(t *testing.T, fs *RemoteFs) string {
	t.Helper()
	records, err := filepath.Glob(filepath.Join(fs.pending.dir, "*"+pendingRecordSuffix))
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %v, %v, want 1", records, err)
	}
	return strings.TrimSuffix(records[0], pendingRecordSuffix)
}

func TestSaveWhoseWorkingCopyChangedAfterItIsKeptAside(t *testing.T) {
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, first, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, first, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	workingCopy := waitingWorkingCopy(t, first)
	stopFirst()
	// A write after the save that was never saved, as a crash leaves.
	f, err := os.OpenFile(workingCopy, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(" half"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	storage.setDown(false)
	second, _ := newPendingTestFs(t, storage, cacheDir)
	if n := pendingRecordCount(t, second); n != 0 {
		t.Fatalf("%d records left, want the save kept aside", n)
	}
	recovered := filepath.Join(filepath.Dir(second.pending.dir), recoveredDir, filepath.Base(workingCopy))
	if data, err := os.ReadFile(recovered); err != nil || string(data) != "alpha edited half" {
		t.Fatalf("kept aside = %q, %v", data, err)
	}
	if n, err := CountUnsentFiles(cacheDir); err != nil || n != 1 {
		t.Fatalf("CountUnsentFiles = %d, %v, want 1", n, err)
	}
	second.pending.kick()
	time.Sleep(100 * time.Millisecond)
	if got, _ := storedContent(storage, "/docs/a.txt"); got != "alpha" {
		t.Fatalf("a.txt on the storage = %q, want it untouched", got)
	}
}

func TestSaveWithAnUnreadableRecordIsKeptAside(t *testing.T) {
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	first, stopFirst := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, first, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, first, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	workingCopy := waitingWorkingCopy(t, first)
	stopFirst()
	if err := os.WriteFile(workingCopy+pendingRecordSuffix, []byte("{\"pa"), 0o600); err != nil {
		t.Fatal(err)
	}

	second, _ := newPendingTestFs(t, storage, cacheDir)
	recovered := filepath.Join(filepath.Dir(second.pending.dir), recoveredDir, filepath.Base(workingCopy))
	if data, err := os.ReadFile(recovered); err != nil || string(data) != "made offline" {
		t.Fatalf("kept aside = %q, %v", data, err)
	}
	if n, err := CountUnsentFiles(cacheDir); err != nil || n != 1 {
		t.Fatalf("CountUnsentFiles = %d, %v, want 1", n, err)
	}
}

func TestCountUnsentFilesCountsWaitingSaves(t *testing.T) {
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, cacheDir)
	readMountFile(t, fs, "/docs/a.txt")
	if n, err := CountUnsentFiles(cacheDir); err != nil || n != 0 {
		t.Fatalf("CountUnsentFiles = %d, %v before any save", n, err)
	}
	storage.setDown(true)
	for _, name := range []string{"/docs/one.txt", "/docs/two.txt"} {
		if errc := saveMountFile(t, fs, name, 0, "offline", true); errc != 0 {
			t.Fatalf("saving %v offline: errno %d", name, errc)
		}
	}
	// A delete waiting for the storage loses no file.
	if errc := fs.Unlink("/docs/a.txt"); errc != 0 {
		t.Fatalf("Unlink: errno %d", errc)
	}
	if n, err := CountUnsentFiles(cacheDir); err != nil || n != 2 {
		t.Fatalf("CountUnsentFiles = %d, %v, want 2", n, err)
	}
	if n, err := CountUnsentFiles(privateTempDir(t)); err != nil || n != 0 {
		t.Fatalf("CountUnsentFiles of an empty cache = %d, %v", n, err)
	}
}

func TestFreeNumberedPathKeepsTheExtension(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha", "/docs/a_2.txt": "x", "/docs/.profile": "p"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	for path, want := range map[string]string{
		"/docs/a.txt":         "/docs/a_3.txt",
		"/docs/.profile":      "/docs/.profile_2",
		"/docs/notes":         "/docs/notes_2",
		"/docs/backup.tar.gz": "/docs/backup.tar_2.gz",
	} {
		got, err := fs.freeNumberedPath(context.Background(), path)
		if err != nil || got != want {
			t.Fatalf("freeNumberedPath(%v) = %v, %v, want %v", path, got, err, want)
		}
	}
}

func TestAFileTheStorageWontCheckDoesNotHoldBackOtherSaves(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	backend := fs.backend.(*fakeRemoteBackend)
	backend.findFunc = func(params files_sdk.FileFindParams, _ ...files_sdk.RequestResponseOption) (files_sdk.File, error) {
		switch params.Path {
		case "/docs/drop.txt":
			// Like a folder that only takes uploads.
			return files_sdk.File{}, files_sdk.ResponseError{Type: "not-authorized/folder-read-permission-required"}
		case "/docs/odd.txt":
			return files_sdk.File{}, files_sdk.ResponseError{Type: "bad-request/invalid-path"}
		}
		return storage.find(params.Path)
	}
	storage.setDown(true)
	for _, name := range []string{"/docs/odd.txt", "/docs/drop.txt", "/docs/ok.txt"} {
		if errc := saveMountFile(t, fs, name, 0, "offline", true); errc != 0 {
			t.Fatalf("saving %v offline: errno %d", name, errc)
		}
	}

	storageAnswersAgain(fs, storage)
	waitUntil(t, "the saves the storage answers for are uploaded", func() bool {
		drop, _ := storedContent(storage, "/docs/drop.txt")
		ok, _ := storedContent(storage, "/docs/ok.txt")
		return drop == "offline" && ok == "offline"
	})
	waitUntil(t, "the uploaded saves' records are removed", func() bool {
		return pendingRecordCount(t, fs) <= 1
	})
	if _, ok := storedContent(storage, "/docs/odd.txt"); ok {
		t.Fatal("odd.txt was uploaded without its check")
	}
	if records := pendingRecords(t, fs); len(records) != 1 || records[0].Path != "/docs/odd.txt" {
		t.Fatalf("records = %+v, want odd.txt still waiting", records)
	}
}

func TestSavingAWaitingSaveAgainAfterTheStorageAnswersKeepsTheirVersion(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	storage.set("/docs/a.txt", "changed elsewhere")

	// The file is open again when the storage answers, so the retry skips it,
	// and the next save comes once the storage answers.
	errc, fh := fs.Open("/docs/a.txt", fuse.O_RDWR)
	if errc != 0 {
		t.Fatalf("Open: errno %d", errc)
	}
	storageAnswersAgain(fs, storage)
	if n := fs.Write("/docs/a.txt", []byte(" again"), 12, fh); n != 6 {
		t.Fatalf("Write returned %d", n)
	}
	if errc := fs.Release("/docs/a.txt", fh); errc != 0 {
		t.Fatalf("saving a.txt again: errno %d", errc)
	}

	waitUntil(t, "this computer's version is uploaded next to theirs", func() bool {
		got, _ := storedContent(storage, "/docs/a_2.txt")
		return got == "alpha edited again"
	})
	if got, _ := storedContent(storage, "/docs/a.txt"); got != "changed elsewhere" {
		t.Fatalf("a.txt on the storage = %q, want their version kept", got)
	}
}

func TestRenamingAWaitingSaveDuringItsCheckUploadsItUnderTheNewName(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "mine", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	storage.set("/docs/new.txt", "theirs")
	// The user renames the file while the retry checks its old name.
	var renamed sync.Once
	backend := fs.backend.(*fakeRemoteBackend)
	backend.findFunc = func(params files_sdk.FileFindParams, _ ...files_sdk.RequestResponseOption) (files_sdk.File, error) {
		if params.Path == "/docs/new.txt" {
			renamed.Do(func() {
				if errc := fs.Rename("/docs/new.txt", "/docs/renamed.txt"); errc != 0 {
					t.Errorf("Rename: errno %d", errc)
				}
			})
		}
		return storage.find(params.Path)
	}

	storageAnswersAgain(fs, storage)
	waitUntil(t, "the save is uploaded under its new name", func() bool {
		fs.pending.kick()
		got, _ := storedContent(storage, "/docs/renamed.txt")
		return got == "mine"
	})
	if _, ok := storedContent(storage, "/docs/new_2.txt"); ok {
		t.Fatal("the renamed save was also uploaded as new_2.txt")
	}
	if got, _ := storedContent(storage, "/docs/new.txt"); got != "theirs" {
		t.Fatalf("new.txt on the storage = %q, want theirs kept", got)
	}
}

func TestAKeptFileSplitByAConflictStillOpensWithoutTheStorage(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	if err := fs.KeepOffline("/docs", true); err != nil {
		t.Fatal(err)
	}
	waitForStates(t, fs, map[string]OfflineState{"/docs/a.txt": OfflineKept})
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	// Someone else saves a.txt, and its download waits.
	gate := newOfflineGate()
	defer close(gate.open)
	storage.with(func() {
		storage.files["/docs/a.txt"] = []byte("changed elsewhere")
		storage.mtimes["/docs/a.txt"] = time.Now()
		storage.downloadGate["/docs/a.txt"] = gate
	})

	storageAnswersAgain(fs, storage)
	waitUntil(t, "this computer's version is uploaded next to theirs", func() bool {
		got, _ := storedContent(storage, "/docs/a_2.txt")
		return got == "alpha edited"
	})
	storage.setDown(true)
	if _, err := fs.listDirOrSaved("/docs"); err != nil {
		t.Fatal(err)
	}
	if got := readMountFile(t, fs, "/docs/a.txt"); got != "alpha" {
		t.Fatalf("a.txt reads %q without the storage before their version is in, want the kept alpha", got)
	}
}

func TestASaveWhoseUploadAnswerWasLostIsNotUploadedTwice(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	upload := fs.uploadWorkingCopy
	// The upload reaches the storage, and its answer is lost.
	fs.uploadWorkingCopy = func(_ context.Context, _ *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, _ uint64) (uploadedFileMetadata, error) {
		data, err := io.ReadAll(reader)
		if err != nil {
			return uploadedFileMetadata{}, err
		}
		storage.mu.Lock()
		storage.upload(path, data, mtime)
		storage.mu.Unlock()
		return uploadedFileMetadata{}, errOfflineTestUnreachable
	}
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "mine", true); errc != 0 {
		t.Fatalf("saving new.txt: errno %d", errc)
	}
	if n := pendingRecordCount(t, fs); n != 1 {
		t.Fatalf("%d records, want the save waiting", n)
	}

	fs.uploadWorkingCopy = upload
	storageAnswersAgain(fs, storage)
	waitUntil(t, "the save's record is removed", func() bool { return pendingRecordCount(t, fs) == 0 })
	if _, ok := storedContent(storage, "/docs/new_2.txt"); ok {
		t.Fatal("the save was uploaded again as new_2.txt")
	}
	if got, _ := storedContent(storage, "/docs/new.txt"); got != "mine" {
		t.Fatalf("new.txt on the storage = %q", got)
	}
}

// inPlaceUpload is what an inPlaceStorage does with an upload after each piece
// of it is stored. An error cuts the upload off there.
type inPlaceUpload func(path string, stored int) error

// newInPlaceStorage returns storage that writes an upload under the file's own
// name while it arrives, like FTP and SFTP, so an upload that is cut off
// leaves part of the file. Like FTP, it only notices that an upload was
// canceled when reading more of it fails.
func newInPlaceStorage(files map[string]string, upload inPlaceUpload) *offlineStorage {
	storage := newOfflineStorage(files)
	entry := func(f files_sdk.File) ProviderEntry {
		return ProviderEntry{Path: f.Path, Type: f.Type, Size: f.Size, ModTime: f.ModTime()}
	}
	stat := func(_ context.Context, path string) (ProviderEntry, error) {
		f, err := storage.find(path)
		if files_sdk.IsNotExist(err) {
			err = os.ErrNotExist
		}
		return entry(f), err
	}
	storage.provider = &testProviderBackend{
		statFunc: stat,
		listFunc: func(ctx context.Context, path string) ([]ProviderEntry, error) {
			it, err := storage.list(ctx, path)
			if err != nil {
				return nil, err
			}
			var entries []ProviderEntry
			for it.Next() {
				entries = append(entries, entry(it.File()))
			}
			return entries, it.Err()
		},
		readFunc: func(_ context.Context, path string) (io.ReadCloser, int64, error) {
			content, err := storage.content(files_sdk.FileDownloadParams{File: files_sdk.File{Path: path}})
			return io.NopCloser(strings.NewReader(string(content))), int64(len(content)), err
		},
		writeFunc: func(ctx context.Context, path string, reader io.Reader, _ int64, modTime time.Time) (ProviderEntry, error) {
			var stored []byte
			piece := make([]byte, 4)
			for {
				storage.mu.Lock()
				down := storage.down
				if !down {
					storage.upload(path, slices.Clone(stored), time.Now())
				}
				storage.mu.Unlock()
				if down {
					return ProviderEntry{}, errOfflineTestUnreachable
				}
				if err := upload(path, len(stored)); err != nil {
					return ProviderEntry{}, err
				}
				n, err := reader.Read(piece)
				stored = append(stored, piece[:n]...)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return ProviderEntry{}, err
				}
			}
			storage.with(func() { storage.upload(path, stored, modTime) })
			return stat(ctx, path)
		},
	}
	return storage
}

// cutOffSave saves content to path on storage that writes in place and goes
// away in the middle of the upload.
func cutOffSave(t *testing.T, path, content string, cacheDir string, publisher events.EventPublisher) (*RemoteFs, *offlineStorage, func()) {
	t.Helper()
	var storage *offlineStorage
	var cut sync.Once
	storage = newInPlaceStorage(map[string]string{"/docs/a.txt": "alpha"}, func(_ string, stored int) error {
		var err error
		if stored >= len(content)/2 {
			cut.Do(func() {
				storage.setDown(true)
				err = errOfflineTestUnreachable
			})
		}
		return err
	})
	fs, stop := newPendingTestFsWithEvents(t, storage, cacheDir, publisher)
	readMountFile(t, fs, "/docs/a.txt")
	_, exists := storedContent(storage, path)
	if errc := saveMountFile(t, fs, path, 0, content, !exists); errc != 0 {
		t.Fatalf("saving %s: errno %d", path, errc)
	}
	if got, _ := storedContent(storage, path); got == "" || got == content || !strings.HasPrefix(content, got) {
		t.Fatalf("%s on the storage = %q, want the beginning of the save", path, got)
	}
	return fs, storage, stop
}

func TestACutOffSaveIsCompletedUnderItsOwnName(t *testing.T) {
	const content = "saved while the server went away"
	for name, path := range map[string]string{"new file": "/docs/new.txt", "stored file": "/docs/a.txt"} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v restart=%v", name, restart), func(t *testing.T) {
				cacheDir := privateTempDir(t)
				publisher := &captureEventPublisher{}
				fs, storage, stop := cutOffSave(t, path, content, cacheDir, publisher)
				if restart {
					stop()
					publisher = &captureEventPublisher{}
					fs, _ = newPendingTestFsWithEvents(t, storage, cacheDir, publisher)
				}
				storageAnswersAgain(fs, storage)
				waitUntilNoWaitingSaves(t, fs)
				if got, _ := storedContent(storage, path); got != content {
					t.Fatalf("%s on the storage = %q, want the whole save", path, got)
				}
				copyPath := strings.TrimSuffix(path, ".txt") + "_2.txt"
				if got, ok := storedContent(storage, copyPath); ok {
					t.Fatalf("the save was also uploaded as %s: %q", copyPath, got)
				}
				if rows := uploadRows(publisher, path); len(rows) != 1 || lastStatus(rows[0]) != events.TransferStatusComplete {
					t.Fatalf("rows = %+v, want the save on one completed row", rows)
				}
			})
		}
	}
}

// Azure Files grows the file before it takes the next piece, so the piece that
// was on its way when the storage went away is zeros.
func TestACutOffSaveThatEndsInZerosIsCompletedUnderItsOwnName(t *testing.T) {
	const content = "saved while the server went away"
	for name, left := range map[string]string{
		"part of the size": content[:16] + strings.Repeat("\x00", 8),
		"the full size":    content[:16] + strings.Repeat("\x00", len(content)-16),
		"nothing arrived":  strings.Repeat("\x00", 8),
	} {
		t.Run(name, func(t *testing.T) {
			fs, storage, _ := cutOffSave(t, "/docs/new.txt", content, privateTempDir(t), nil)
			storage.set("/docs/new.txt", left)

			storageAnswersAgain(fs, storage)
			waitUntilNoWaitingSaves(t, fs)
			if got, _ := storedContent(storage, "/docs/new.txt"); got != content {
				t.Fatalf("new.txt on the storage = %q, want the whole save", got)
			}
			if got, ok := storedContent(storage, "/docs/new_2.txt"); ok {
				t.Fatalf("the save was also uploaded as new_2.txt: %q", got)
			}
		})
	}
}

func TestOnlyOnePieceOfZerosCountsAsACutOffUpload(t *testing.T) {
	const start = 200_000
	saved := bytes.Repeat([]byte("saved"), (start+maxCutOffZeros+10)/5)
	leftWith := func(zeros int, end string) string {
		return string(saved[:start]) + strings.Repeat("\x00", zeros) + end
	}
	for name, tt := range map[string]struct {
		stored string
		want   bool
	}{
		"no zeros":                  {stored: leftWith(0, ""), want: true},
		"one piece":                 {stored: leftWith(maxCutOffZeros, ""), want: true},
		"more than one piece":       {stored: leftWith(maxCutOffZeros+1, ""), want: false},
		"content after the zeros":   {stored: leftWith(300_000, "x"), want: false},
		"their content, then zeros": {stored: string(saved[:start]) + "x" + strings.Repeat("\x00", 300_000), want: false},
	} {
		t.Run(name, func(t *testing.T) {
			storage := newInPlaceStorage(map[string]string{"/docs/a.txt": tt.stored}, func(string, int) error { return nil })
			fs, _ := newPendingTestFs(t, storage, privateTempDir(t))

			got, _, err := fs.storageHasCutOff(t.Context(), "/docs/a.txt", io.NewSectionReader(bytes.NewReader(saved), 0, int64(len(saved))))
			if err != nil || got != tt.want {
				t.Fatalf("storageHasCutOff = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

// The storage can still be writing what it received when the save is checked.
func TestACutOffSaveTheStorageIsStillWritingIsCompletedUnderItsOwnName(t *testing.T) {
	const content = "saved while the server went away"
	const path = "/docs/new.txt"
	for name, tt := range map[string]struct {
		// How much of the save the storage has when it is read, and after that.
		read, after int
		retried     bool
	}{
		"until it is read":     {read: 24, after: 24},
		"after it is read too": {read: 24, after: 28, retried: true},
	} {
		t.Run(name, func(t *testing.T) {
			fs, storage, _ := cutOffSave(t, path, content, privateTempDir(t), nil)
			var reads atomic.Int32
			read := storage.provider.(*testProviderBackend).readFunc
			storage.provider.(*testProviderBackend).readFunc = func(ctx context.Context, path string) (io.ReadCloser, int64, error) {
				if reads.Add(1) > 1 {
					return read(ctx, path)
				}
				storage.set(path, content[:tt.read])
				defer storage.set(path, content[:tt.after])
				return read(ctx, path)
			}

			storageAnswersAgain(fs, storage)
			if tt.retried {
				waitUntil(t, "the save waits for the storage to finish", func() bool {
					fs.pending.mu.Lock()
					defer fs.pending.mu.Unlock()
					return reads.Load() == 1 && fs.pending.timer != nil
				})
				if got, _ := storedContent(storage, path); got != content[:tt.after] {
					t.Fatalf("new.txt on the storage = %q, want it left alone while the storage writes it", got)
				}
				fs.pending.kick()
			}
			waitUntilNoWaitingSaves(t, fs)
			if got, _ := storedContent(storage, path); got != content {
				t.Fatalf("new.txt on the storage = %q, want the whole save", got)
			}
			if got, ok := storedContent(storage, "/docs/new_2.txt"); ok {
				t.Fatalf("the save was also uploaded as new_2.txt: %q", got)
			}
		})
	}
}

func TestAFileChangedElsewhereAfterACutOffSaveIsKept(t *testing.T) {
	const content = "saved while the server went away"
	for name, theirs := range map[string]string{
		"other content":            "theirs",
		"same beginning":           "saved while the others worked",
		"longer than this save":    content + ", then added to",
		"same size, last byte off": content[:len(content)-1] + "!",
		"zeros, then their own":    content[:16] + "\x00\x00\x00\x00theirs",
		"their own, then zeros":    content[:16] + "theirs\x00\x00\x00\x00",
		"zeros after this save":    content + "\x00\x00\x00\x00",
	} {
		t.Run(name, func(t *testing.T) {
			fs, storage, _ := cutOffSave(t, "/docs/new.txt", content, privateTempDir(t), nil)
			storage.set("/docs/new.txt", theirs)

			storageAnswersAgain(fs, storage)
			waitUntilNoWaitingSaves(t, fs)
			if got, _ := storedContent(storage, "/docs/new.txt"); got != theirs {
				t.Fatalf("new.txt on the storage = %q, want theirs kept", got)
			}
			if got, _ := storedContent(storage, "/docs/new_2.txt"); got != content {
				t.Fatalf("new_2.txt on the storage = %q, want this computer's save", got)
			}
		})
	}
}

// Without an upload of the save, whatever the storage has is someone else's,
// also when the save starts with it.
func TestAFileShortenedElsewhereBeforeTheSaveUploadsIsKept(t *testing.T) {
	storage := newInPlaceStorage(map[string]string{"/docs/a.txt": "alpha"}, func(string, int) error { return nil })
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	// The storage is known not to answer, so the save waits without trying.
	fs.offline.markUnreachable()
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	storage.set("/docs/a.txt", "alp")

	storageAnswersAgain(fs, storage)
	waitUntilNoWaitingSaves(t, fs)
	if got, _ := storedContent(storage, "/docs/a.txt"); got != "alp" {
		t.Fatalf("a.txt on the storage = %q, want their version kept", got)
	}
	if got, _ := storedContent(storage, "/docs/a_2.txt"); got != "alpha edited" {
		t.Fatalf("a_2.txt on the storage = %q, want this computer's save", got)
	}
}

func TestMountingAgainDuringAnUploadLeavesOneFile(t *testing.T) {
	cacheDir := privateTempDir(t)
	content := strings.Repeat("uploaded slowly ", 64)
	var once sync.Once
	halfway := make(chan struct{})
	storage := newInPlaceStorage(map[string]string{"/docs/a.txt": "alpha"}, func(_ string, stored int) error {
		if stored >= len(content)/2 {
			once.Do(func() { close(halfway) })
		}
		time.Sleep(2 * time.Millisecond)
		return nil
	})
	firstEvents, secondEvents := &captureEventPublisher{}, &captureEventPublisher{}
	first, stopFirst := newPendingTestFsWithEvents(t, storage, cacheDir, firstEvents)
	readMountFile(t, first, "/docs/a.txt")
	errc, fh := first.Create("/docs/one.txt", fuse.O_RDWR|fuse.O_CREAT, 0o644)
	if errc != 0 {
		t.Fatalf("creating one.txt: errno %d", errc)
	}
	if n := first.Write("/docs/one.txt", []byte(content), 0, fh); n != len(content) {
		t.Fatalf("Write returned %d", n)
	}
	closed := make(chan int, 1)
	go func() { closed <- first.Release("/docs/one.txt", fh) }()
	<-halfway
	stopFirst()

	second, _ := newPendingTestFsWithEvents(t, storage, cacheDir, secondEvents)
	if errc := <-closed; errc != 0 {
		t.Fatalf("closing one.txt: errno %d, want 0 for a save the new mount uploads", errc)
	}
	waitUntilNoWaitingSaves(t, second)
	if got, _ := storedContent(storage, "/docs/one.txt"); got != content {
		t.Fatalf("one.txt on the storage has %d bytes, want %d", len(got), len(content))
	}
	if _, ok := storedContent(storage, "/docs/one_2.txt"); ok {
		t.Fatal("the save was also uploaded as one_2.txt")
	}
	// The first mount's row ends, and the save goes on with one of the second.
	if rows := uploadRows(firstEvents, "/docs/one.txt"); len(rows) != 1 || lastStatus(rows[0]) != events.TransferStatusCanceled {
		t.Fatalf("rows of the first mount = %+v, want one canceled row", rows)
	}
	if rows := uploadRows(secondEvents, "/docs/one.txt"); len(rows) != 1 || rows[0][0].Status != events.TransferStatusWaiting || lastStatus(rows[0]) != events.TransferStatusComplete {
		t.Fatalf("rows of the second mount = %+v, want one row from waiting to complete", rows)
	}
}

// Disconnecting a drive doesn't stop the upload of a file saved on it.
func TestAnUploadGoesOnAfterItsMountStops(t *testing.T) {
	content := strings.Repeat("uploaded slowly ", 16)
	var once sync.Once
	halfway := make(chan struct{})
	storage := newInPlaceStorage(map[string]string{"/docs/a.txt": "alpha"}, func(_ string, stored int) error {
		if stored >= len(content)/2 {
			once.Do(func() { close(halfway) })
		}
		time.Sleep(2 * time.Millisecond)
		return nil
	})
	fs, stop := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	errc, fh := fs.Create("/docs/one.txt", fuse.O_RDWR|fuse.O_CREAT, 0o644)
	if errc != 0 {
		t.Fatalf("creating one.txt: errno %d", errc)
	}
	if n := fs.Write("/docs/one.txt", []byte(content), 0, fh); n != len(content) {
		t.Fatalf("Write returned %d", n)
	}
	closed := make(chan int, 1)
	go func() { closed <- fs.Release("/docs/one.txt", fh) }()
	<-halfway
	stop()

	if errc := <-closed; errc != 0 {
		t.Fatalf("closing one.txt: errno %d", errc)
	}
	if got, _ := storedContent(storage, "/docs/one.txt"); got != content {
		t.Fatalf("one.txt on the storage has %d bytes, want %d", len(got), len(content))
	}
}

// Nothing on the stopped mount tries the save again, so its row must not wait.
func TestAnUploadCutOffAfterItsMountStopsLeavesNoWaitingRow(t *testing.T) {
	cacheDir := privateTempDir(t)
	content := strings.Repeat("uploaded slowly ", 16)
	var once sync.Once
	halfway, stopped := make(chan struct{}), make(chan struct{})
	storage := newInPlaceStorage(map[string]string{"/docs/a.txt": "alpha"}, func(_ string, stored int) error {
		if stored >= len(content)/2 {
			once.Do(func() { close(halfway) })
			<-stopped
		}
		return nil
	})
	firstEvents, secondEvents := &captureEventPublisher{}, &captureEventPublisher{}
	first, stopFirst := newPendingTestFsWithEvents(t, storage, cacheDir, firstEvents)
	readMountFile(t, first, "/docs/a.txt")
	errc, fh := first.Create("/docs/one.txt", fuse.O_RDWR|fuse.O_CREAT, 0o644)
	if errc != 0 {
		t.Fatalf("creating one.txt: errno %d", errc)
	}
	if n := first.Write("/docs/one.txt", []byte(content), 0, fh); n != len(content) {
		t.Fatalf("Write returned %d", n)
	}
	closed := make(chan int, 1)
	go func() { closed <- first.Release("/docs/one.txt", fh) }()
	<-halfway
	stopFirst()
	storage.setDown(true)
	close(stopped)
	if errc := <-closed; errc != 0 {
		t.Fatalf("closing one.txt: errno %d, want 0 for a save the next mount uploads", errc)
	}
	if rows := uploadRows(firstEvents, "/docs/one.txt"); len(rows) != 1 || lastStatus(rows[0]) != events.TransferStatusCanceled {
		t.Fatalf("rows of the stopped mount = %+v, want one canceled row", rows)
	}

	second, _ := newPendingTestFsWithEvents(t, storage, cacheDir, secondEvents)
	storageAnswersAgain(second, storage)
	waitUntilNoWaitingSaves(t, second)
	if got, _ := storedContent(storage, "/docs/one.txt"); got != content {
		t.Fatalf("one.txt on the storage has %d bytes, want %d", len(got), len(content))
	}
	if _, ok := storedContent(storage, "/docs/one_2.txt"); ok {
		t.Fatal("the save was also uploaded as one_2.txt")
	}
	if rows := uploadRows(secondEvents, "/docs/one.txt"); len(rows) != 1 || lastStatus(rows[0]) != events.TransferStatusComplete {
		t.Fatalf("rows of the next mount = %+v, want one completed row", rows)
	}
}

func TestAVersionSavedElsewhereInTheSameSecondIsNotTakenForThisOne(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "mine", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	records := pendingRecords(t, fs)
	if len(records) != 1 {
		t.Fatalf("records = %+v", records)
	}
	// Someone else saves a file of the same size half a second later.
	storage.with(func() {
		storage.files["/docs/new.txt"] = []byte("them")
		storage.mtimes["/docs/new.txt"] = records[0].Mtime.Add(500 * time.Millisecond)
	})

	storageAnswersAgain(fs, storage)
	waitUntil(t, "this computer's version is uploaded next to theirs", func() bool {
		got, _ := storedContent(storage, "/docs/new_2.txt")
		return got == "mine"
	})
	if got, _ := storedContent(storage, "/docs/new.txt"); got != "them" {
		t.Fatalf("new.txt on the storage = %q, want theirs kept", got)
	}
}

func TestWriteFileAtomicReplacesTheFile(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	fs, _ := newPendingTestFs(t, storage, privateTempDir(t))
	path := filepath.Join(fs.pending.dir, "x.json")
	for _, content := range []string{"one", "two"} {
		if err := fs.pending.writeFileAtomic(path, []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "two" {
		t.Fatalf("x.json = %q, %v", data, err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("x.json.tmp is left: %v", err)
	}
}

func TestCountUnsentFilesFailsWhenItCantReadTheSaves(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows lists a file in a folder's place as missing, so this can't be set up there")
	}
	cacheDir := privateTempDir(t)
	uploads := filepath.Join(disk.OfflineDirFor(cacheDir), pendingUploadsDir)
	if err := os.MkdirAll(filepath.Dir(uploads), 0o700); err != nil {
		t.Fatal(err)
	}
	// Something that can't be read as a folder.
	if err := os.WriteFile(uploads, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := CountUnsentFiles(cacheDir); err == nil {
		t.Fatalf("CountUnsentFiles = %d, want an error", n)
	}
}

// uploadRows returns the upload events of the file whose remote path ends in
// name, grouped by row in the order the rows started.
func uploadRows(publisher *captureEventPublisher, name string) [][]events.TransferEvent {
	var ids []string
	rows := map[string][]events.TransferEvent{}
	for _, event := range publisher.transferEvents() {
		if event.Direction != events.TransferDirectionUpload || !strings.HasSuffix(event.RemotePath, name) {
			continue
		}
		if _, ok := rows[event.ID]; !ok {
			ids = append(ids, event.ID)
		}
		rows[event.ID] = append(rows[event.ID], event)
	}
	grouped := make([][]events.TransferEvent, 0, len(ids))
	for _, id := range ids {
		grouped = append(grouped, rows[id])
	}
	return grouped
}

func lastStatus(row []events.TransferEvent) events.TransferStatus {
	return row[len(row)-1].Status
}

func TestWaitingSaveKeepsOneRowUntilItUploads(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	publisher := &captureEventPublisher{}
	fs, _ := newPendingTestFsWithEvents(t, storage, privateTempDir(t), publisher)
	readMountFile(t, fs, "/docs/a.txt")
	// The storage goes away after it took part of the first upload.
	upload := fs.uploadWorkingCopy
	fs.uploadWorkingCopy = func(ctx context.Context, node *fsNode, path string, reader uploadWorkingCopyReader, mtime time.Time, fh uint64) (uploadedFileMetadata, error) {
		fs.uploadProgressFunc(node)(3)
		return upload(ctx, node, path, reader, mtime, fh)
	}
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/a.txt", 5, " edited", false); errc != 0 {
		t.Fatalf("saving a.txt offline: errno %d", errc)
	}
	// Saved again while the first save still waits.
	if errc := saveMountFile(t, fs, "/docs/a.txt", 12, " twice", false); errc != 0 {
		t.Fatalf("saving a.txt again offline: errno %d", errc)
	}
	rows := uploadRows(publisher, "/docs/a.txt")
	if len(rows) != 1 || lastStatus(rows[0]) != events.TransferStatusWaiting {
		t.Fatalf("rows offline = %+v, want one waiting row", rows)
	}
	waiting := rows[0][len(rows[0])-1]
	if waiting.Size != int64(len("alpha edited twice")) || waiting.TransferredBytes != 0 || waiting.Error != "" {
		t.Fatalf("waiting row = %+v, want the size of the last save, nothing sent and no error", waiting)
	}

	storageAnswersAgain(fs, storage)
	waitUntil(t, "the save is uploaded", func() bool {
		rows := uploadRows(publisher, "/docs/a.txt")
		return len(rows) > 0 && lastStatus(rows[len(rows)-1]) == events.TransferStatusComplete
	})
	rows = uploadRows(publisher, "/docs/a.txt")
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want the save on one row", rows)
	}
	for _, event := range rows[0] {
		if event.Status == events.TransferStatusErrored {
			t.Fatalf("the waiting save was reported failed: %+v", rows[0])
		}
	}
}

func TestFileMovedOntoTheDriveWaitsOnTheRowOfItsUpload(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	publisher := &captureEventPublisher{}
	fs, _ := newPendingTestFsWithEvents(t, storage, privateTempDir(t), publisher)
	readMountFile(t, fs, "/docs/a.txt")
	backend := storage.backend()
	backend.uploadWithResumeFunc = func(...file.UploadOption) (file.UploadResumable, error) {
		return file.UploadResumable{}, errOfflineTestUnreachable
	}
	fs.backend = backend
	storage.setDown(true)
	src := filepath.Join(t.TempDir(), "saved.tmp")
	if err := os.WriteFile(src, []byte("moved here"), 0o600); err != nil {
		t.Fatal(err)
	}

	waiting, err := fs.uploadForRename(src, "/docs/new.txt", nil)
	if !waiting || err != nil {
		t.Fatalf("uploadForRename = %t, %v, want the save to wait", waiting, err)
	}
	rows := uploadRows(publisher, "/docs/new.txt")
	if len(rows) != 1 || lastStatus(rows[0]) != events.TransferStatusWaiting {
		t.Fatalf("rows = %+v, want one waiting row", rows)
	}
}

func TestSaveThatIsNotKeptIsReportedFailed(t *testing.T) {
	fs, vfs, _ := newTestRemoteFs(t)
	defer vfs.destroy()
	publisher := &captureEventPublisher{}
	fs.events = publisher
	fs.uploadWorkingCopy = func(context.Context, *fsNode, string, uploadWorkingCopyReader, time.Time, uint64) (uploadedFileMetadata, error) {
		return uploadedFileMetadata{}, errOfflineTestUnreachable
	}

	// Without the disk cache nothing keeps the save.
	saveMountFile(t, fs, "/lost.txt", 0, "lost", true)

	rows := uploadRows(publisher, "/lost.txt")
	if len(rows) != 1 || lastStatus(rows[0]) != events.TransferStatusErrored {
		t.Fatalf("rows = %+v, want one failed row", rows)
	}
}

func TestWaitingSaveIsShownAgainAfterARestart(t *testing.T) {
	cacheDir := privateTempDir(t)
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	firstEvents := &captureEventPublisher{}
	first, stopFirst := newPendingTestFsWithEvents(t, storage, cacheDir, firstEvents)
	if err := first.KeepOffline("/docs", true); err != nil {
		t.Fatal(err)
	}
	waitForStates(t, first, map[string]OfflineState{"/docs": OfflineKept})
	storage.setDown(true)
	if errc := saveMountFile(t, first, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	stopFirst()
	// The mount stopped, so its row ends instead of waiting forever.
	if rows := uploadRows(firstEvents, "/docs/new.txt"); len(rows) != 1 || lastStatus(rows[0]) != events.TransferStatusCanceled {
		t.Fatalf("rows after the mount stopped = %+v", rows)
	}

	secondEvents := &captureEventPublisher{}
	second, _ := newPendingTestFsWithEvents(t, storage, cacheDir, secondEvents)
	rows := uploadRows(secondEvents, "/docs/new.txt")
	if len(rows) != 1 || rows[0][0].Status != events.TransferStatusWaiting {
		t.Fatalf("rows after the restart = %+v, want the restored save waiting", rows)
	}

	storageAnswersAgain(second, storage)
	waitUntil(t, "the save is uploaded", func() bool {
		rows := uploadRows(secondEvents, "/docs/new.txt")
		return len(rows) == 1 && lastStatus(rows[0]) == events.TransferStatusComplete
	})
}

func TestDeletedWaitingSaveEndsItsRow(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	publisher := &captureEventPublisher{}
	fs, _ := newPendingTestFsWithEvents(t, storage, privateTempDir(t), publisher)
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	if errc := fs.Unlink("/docs/new.txt"); errc != 0 {
		t.Fatalf("Unlink: errno %d", errc)
	}
	if rows := uploadRows(publisher, "/docs/new.txt"); len(rows) != 1 || lastStatus(rows[0]) != events.TransferStatusCanceled {
		t.Fatalf("rows = %+v, want the row ended", rows)
	}
}

func TestRenamedWaitingSaveShowsItsNewName(t *testing.T) {
	storage := newOfflineStorage(map[string]string{"/docs/a.txt": "alpha"})
	publisher := &captureEventPublisher{}
	fs, _ := newPendingTestFsWithEvents(t, storage, privateTempDir(t), publisher)
	readMountFile(t, fs, "/docs/a.txt")
	storage.setDown(true)
	if errc := saveMountFile(t, fs, "/docs/new.txt", 0, "made offline", true); errc != 0 {
		t.Fatalf("saving new.txt offline: errno %d", errc)
	}
	if errc := fs.Rename("/docs/new.txt", "/docs/renamed.txt"); errc != 0 {
		t.Fatalf("Rename: errno %d", errc)
	}
	rows := uploadRows(publisher, "/docs/new.txt")
	renamed := uploadRows(publisher, "/docs/renamed.txt")
	if len(rows) != 1 || len(renamed) != 1 || renamed[0][0].ID != rows[0][0].ID {
		t.Fatalf("rows = %+v, renamed = %+v, want the row moved", rows, renamed)
	}
	if lastStatus(renamed[0]) != events.TransferStatusWaiting {
		t.Fatalf("renamed row = %+v, want it waiting", renamed[0])
	}
}
