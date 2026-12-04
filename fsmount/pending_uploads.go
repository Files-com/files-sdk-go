//go:build linux || windows

package fsmount

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	path_lib "path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/Files-com/files-sdk-go/v3/fsmount/internal/cache/disk"
	lim "github.com/Files-com/files-sdk-go/v3/fsmount/internal/limit"
)

const (
	// pendingUploadsDir is the folder of the disk cache's offline storage that
	// holds the working copies of files being saved, and a record next to the
	// working copy of each save that hasn't reached the storage yet.
	pendingUploadsDir = "uploads"
	// recoveredDir holds saves that can't be uploaded because their record
	// can't be read or doesn't match their working copy, as after a crash.
	// They are kept rather than deleted.
	recoveredDir = "recovered"
	// pendingRecordSuffix names the record of a save after its working copy.
	pendingRecordSuffix = ".json"
	// pendingDeleteSuffix names the record of a delete waiting for the storage.
	pendingDeleteSuffix = ".delete"

	pendingRetryFirstDelay = 30 * time.Second
	pendingRetryMaxDelay   = 5 * time.Minute
)

// pendingRecord is what a save needs to be uploaded after a restart. Size is
// the size of the working copy that was saved. New is set for a file that
// isn't on the storage yet. BaseSize and BaseMtime are the storage's version
// the save started from, when known, so a delete or an upload after a restart
// still checks that the storage has that version.
type pendingRecord struct {
	Path      string    `json:"path"`
	Size      int64     `json:"size"`
	Mtime     time.Time `json:"mtime"`
	New       bool      `json:"new,omitempty"`
	BaseSize  int64     `json:"base_size,omitempty"`
	BaseMtime time.Time `json:"base_mtime,omitzero"`
}

// pendingDelete is a delete of a file waiting for the storage. Size and Mtime
// are the version of the file this computer had: the storage's file is only
// deleted if it is still that version, so a newer one is kept. A Size of -1
// means the version isn't known, and the storage's file is then kept.
type pendingDelete struct {
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	Mtime time.Time `json:"mtime"`
}

// pendingUploads keeps the saves of a mount that haven't reached the storage,
// so they are uploaded once it can be reached again, also after a restart.
// Working copies are written in its folder, and a save records its working
// copy there before the upload starts. The record is removed when the upload
// succeeds, fails for a reason a retry wouldn't fix, or the file is deleted.
type pendingUploads struct {
	fs  *RemoteFs
	dir string

	// Serializes record writes.
	recordMu sync.Mutex

	deletesMu sync.Mutex
	deletes   map[string]pendingDelete

	// ctx ends retries when the mount stops, and wg waits for them.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	delay   time.Duration
	timer   *time.Timer
	running bool
	// again runs another pass right after the current one, later schedules one.
	again  bool
	later  bool
	closed bool
}

func newPendingUploads(fs *RemoteFs) (*pendingUploads, error) {
	dir, err := fs.cacheStore.OfflineDir()
	if err != nil {
		return nil, err
	}
	dir = filepath.Join(dir, pendingUploadsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &pendingUploads{
		fs:      fs,
		dir:     dir,
		delay:   pendingRetryFirstDelay,
		ctx:     ctx,
		cancel:  cancel,
		deletes: make(map[string]pendingDelete),
	}, nil
}

func pendingRecordPath(workingCopyPath string) string {
	return workingCopyPath + pendingRecordSuffix
}

func (p *pendingUploads) deleteRecordPath(path string) string {
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(p.dir, "delete-"+hex.EncodeToString(sum[:])+pendingDeleteSuffix)
}

// waitDelete records a delete waiting for the storage, and reports whether it
// did.
func (p *pendingUploads) waitDelete(d pendingDelete) bool {
	data, err := json.Marshal(d)
	if err == nil {
		p.recordMu.Lock()
		err = p.writeFileAtomic(p.deleteRecordPath(d.Path), data)
		p.recordMu.Unlock()
	}
	if err != nil {
		p.fs.log.Error("Failed to record the delete of %v: %v", d.Path, err)
		return false
	}
	p.deletesMu.Lock()
	p.deletes[d.Path] = d
	p.deletesMu.Unlock()
	return true
}

// deleteWaits reports whether path was deleted here and the delete waits for
// the storage. Listings leave it out meanwhile.
func (p *pendingUploads) deleteWaits(path string) bool {
	p.deletesMu.Lock()
	defer p.deletesMu.Unlock()
	_, ok := p.deletes[path]
	return ok
}

// dropDelete forgets the delete waiting for path: it ran, or a save made
// here since replaces the file.
func (p *pendingUploads) dropDelete(path string) {
	p.deletesMu.Lock()
	_, ok := p.deletes[path]
	delete(p.deletes, path)
	p.deletesMu.Unlock()
	if !ok {
		return
	}
	p.recordMu.Lock()
	defer p.recordMu.Unlock()
	if err := os.Remove(p.deleteRecordPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.fs.log.Debug("RemoteFs: pending uploads: failed removing the delete record of %v: %v", path, err)
	}
}

// moveDeletesUnder moves the deletes waiting under the folder from to the
// folder to, as the storage moved their files with it.
func (p *pendingUploads) moveDeletesUnder(from, to string) {
	prefix := strings.TrimSuffix(from, "/") + "/"
	for _, d := range p.waitingDeletes() {
		if !strings.HasPrefix(d.Path, prefix) {
			continue
		}
		moved := d
		moved.Path = strings.TrimSuffix(to, "/") + "/" + strings.TrimPrefix(d.Path, prefix)
		if p.waitDelete(moved) {
			p.dropDelete(d.Path)
		}
	}
}

// waitingDelete returns the delete waiting for path, if there is one.
func (p *pendingUploads) waitingDelete(path string) (pendingDelete, bool) {
	p.deletesMu.Lock()
	defer p.deletesMu.Unlock()
	d, ok := p.deletes[path]
	return d, ok
}

func (p *pendingUploads) waitingDeletes() []pendingDelete {
	p.deletesMu.Lock()
	defer p.deletesMu.Unlock()
	deletes := make([]pendingDelete, 0, len(p.deletes))
	for _, d := range p.deletes {
		deletes = append(deletes, d)
	}
	return deletes
}

// save records the save of the file at path from its working copy, and
// reports whether it did.
func (p *pendingUploads) save(workingCopyPath string, record pendingRecord) bool {
	if filepath.Dir(workingCopyPath) != p.dir {
		return false
	}
	path := record.Path
	data, err := json.Marshal(record)
	if err == nil {
		p.recordMu.Lock()
		err = p.writeFileAtomic(pendingRecordPath(workingCopyPath), data)
		p.recordMu.Unlock()
	}
	if err != nil {
		p.fs.log.Error("Failed to record the save of %v, it won't be retried after a restart: %v", path, err)
		return false
	}
	return true
}

// record records the save of session's file. The working copy is written to
// the disk first, so a record always names a complete save, also after a
// power loss. The working copy of an earlier save, kept while the file was
// edited again, is then no longer needed.
func (p *pendingUploads) record(session *writeSession, path string, mtime time.Time, newFile bool) {
	session.mu.Lock()
	workingCopyPath, workingCopy := session.workingCopyPath, session.workingCopy
	record := pendingRecord{Path: path, Size: session.currentSize, Mtime: mtime, New: newFile, BaseSize: session.baselineSize, BaseMtime: session.baselineMtime}
	session.mu.Unlock()
	if workingCopy == nil {
		return
	}
	if err := workingCopy.Sync(); err != nil {
		p.fs.log.Error("Failed to write the save of %v to the disk, it won't be retried after a restart: %v", path, err)
		return
	}
	if !p.save(workingCopyPath, record) {
		return
	}
	p.dropDelete(path)
	session.mu.Lock()
	session.recordedPath = workingCopyPath
	savedPath, saved := session.savedCopyPath, session.savedCopy
	session.savedCopyPath, session.savedCopy = "", nil
	session.mu.Unlock()
	if saved != nil {
		_ = saved.Close()
		p.forget(savedPath)
		_ = os.Remove(savedPath)
	}
}

// sync writes session's save to the disk with its record, if it waits for the
// storage.
func (p *pendingUploads) sync(session *writeSession) error {
	session.mu.Lock()
	workingCopy, recordedPath := session.workingCopy, session.recordedPath
	waiting := session.uploadDeferred && workingCopy != nil && recordedPath == session.workingCopyPath
	session.mu.Unlock()
	if !waiting {
		return nil
	}
	if err := workingCopy.Sync(); err != nil {
		return err
	}
	p.recordMu.Lock()
	defer p.recordMu.Unlock()
	// Windows writes a file to the disk only through a handle that can write.
	record, err := os.OpenFile(pendingRecordPath(recordedPath), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer record.Close()
	return record.Sync()
}

// forgetSession removes the record of session's save from workingCopyPath.
func (p *pendingUploads) forgetSession(session *writeSession, workingCopyPath string) {
	p.forget(workingCopyPath)
	session.mu.Lock()
	if session.recordedPath == workingCopyPath {
		session.recordedPath = ""
	}
	session.mu.Unlock()
}

// keepSavedCopy keeps a save waiting for upload intact while its file is
// edited again: the edit goes to a copy of the working copy, and the record
// keeps naming the saved one until the edit is saved. A restart in between
// then uploads the last save, never a half-done edit.
func (p *pendingUploads) keepSavedCopy(session *writeSession) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.workingCopy == nil || session.recordedPath != session.workingCopyPath {
		return nil
	}
	edit, err := os.CreateTemp(p.dir, "filescomfs-write-*")
	if err != nil {
		return err
	}
	if _, err := io.Copy(edit, io.NewSectionReader(session.workingCopy, 0, session.currentSize)); err != nil {
		_ = edit.Close()
		_ = os.Remove(edit.Name())
		return err
	}
	session.savedCopyPath, session.savedCopy = session.workingCopyPath, session.workingCopy
	session.workingCopyPath, session.workingCopy = edit.Name(), edit
	return nil
}

// moved records the new path of a save whose file was renamed before it was
// uploaded, and reports whether the record has it. A save without a record
// has nothing to update.
func (p *pendingUploads) moved(recordedPath, path string, mtime time.Time) bool {
	return p.rewrite(recordedPath, path, func(record *pendingRecord) {
		record.Path, record.Mtime = path, mtime
	})
}

// rewrite changes the record of the save from recordedPath, and reports
// whether the record has the change. A save without a record has nothing to
// change.
func (p *pendingUploads) rewrite(recordedPath, path string, change func(*pendingRecord)) bool {
	if recordedPath == "" {
		return true
	}
	data, err := os.ReadFile(pendingRecordPath(recordedPath))
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	var record pendingRecord
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	if err != nil {
		p.fs.log.Error("Failed to read the save of %v to change it: %v", path, err)
		return false
	}
	change(&record)
	return p.save(recordedPath, record)
}

// recorded reports whether the save from workingCopyPath has its record.
func (p *pendingUploads) recorded(workingCopyPath string) bool {
	_, err := os.Stat(pendingRecordPath(workingCopyPath))
	return err == nil
}

// forget removes the record of a save.
func (p *pendingUploads) forget(workingCopyPath string) {
	p.recordMu.Lock()
	defer p.recordMu.Unlock()
	if err := os.Remove(pendingRecordPath(workingCopyPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.fs.log.Debug("RemoteFs: pending uploads: failed removing the record of %v: %v", workingCopyPath, err)
	}
}

// writeFileAtomic replaces the file at path with data. The data is on the
// disk before the file takes the name, so a power loss leaves the old file or
// the new one, never a file with missing data, and the new name is on the disk
// before it returns. It fails only when the file isn't in place: a failure to
// write the new name to the disk is logged, as the file is in place anyway.
func (p *pendingUploads) writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := writeFileSynced(tmp, data); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncErr, err := replaceDurably(tmp, path)
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if syncErr != nil {
		p.fs.log.Error("Failed to write the new name of %v to the disk, a power loss now could lose it: %v", path, syncErr)
	}
	return nil
}

func writeFileSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// CountUnsentFiles reports how many files saved on a mount using the disk
// cache at diskCachePath haven't reached the storage, including those kept
// after a restore couldn't upload them. Deleting the disk cache deletes them.
// It fails when it can't read the folders that hold them, so the caller
// doesn't take an unreadable cache for one without them.
func CountUnsentFiles(diskCachePath string) (int, error) {
	offlineDir := disk.OfflineDirFor(diskCachePath)
	saves, err := countEntries(filepath.Join(offlineDir, pendingUploadsDir), func(name string) bool {
		return strings.HasSuffix(name, pendingRecordSuffix)
	})
	if err != nil {
		return 0, err
	}
	recovered, err := countEntries(filepath.Join(offlineDir, recoveredDir), func(name string) bool {
		return !strings.HasSuffix(name, pendingRecordSuffix)
	})
	if err != nil {
		return 0, err
	}
	return saves + recovered, nil
}

// countEntries counts the entries of dir whose names match. A missing dir has
// none.
func countEntries(dir string, match func(name string) bool) (int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		if match(entry.Name()) {
			count++
		}
	}
	return count, nil
}

// restore reattaches the saves the mount hadn't uploaded when it last stopped,
// so their files show what was saved and are uploaded once the mount starts.
// Working copies without a record were never saved and are removed. A save
// that can't be uploaded is moved to the recovered folder. It runs before the
// mount starts, while no file is being written.
func (p *pendingUploads) restore() {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		p.fs.log.Error("Failed to read the saves waiting for upload: %v", err)
		return
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), pendingDeleteSuffix) {
			p.restoreDelete(filepath.Join(p.dir, entry.Name()))
		}
	}
	recorded := make(map[string]struct{})
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, pendingRecordSuffix) {
			continue
		}
		recordPath := filepath.Join(p.dir, name)
		workingCopyPath := strings.TrimSuffix(recordPath, pendingRecordSuffix)
		if p.restoreOne(recordPath, workingCopyPath) {
			// Restored, or kept for the next mount after an error that may not
			// last.
			recorded[filepath.Base(workingCopyPath)] = struct{}{}
			continue
		}
		_ = os.Remove(recordPath)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(name, pendingRecordSuffix) || strings.HasSuffix(name, pendingDeleteSuffix) {
			continue
		}
		if _, ok := recorded[name]; !ok {
			_ = os.Remove(filepath.Join(p.dir, name))
		}
	}
}

// restoreDelete reloads a delete waiting for the storage.
func (p *pendingUploads) restoreDelete(recordPath string) {
	data, err := os.ReadFile(recordPath)
	if err != nil {
		p.fs.log.Error("Failed to read a delete waiting for the storage, it is kept for the next mount: %v", err)
		return
	}
	var d pendingDelete
	if err := json.Unmarshal(data, &d); err != nil || d.Path == "" {
		p.fs.log.Error("Dropping an unreadable delete waiting for the storage: %v", recordPath)
		_ = os.Remove(recordPath)
		return
	}
	p.deletesMu.Lock()
	p.deletes[d.Path] = d
	p.deletesMu.Unlock()
	p.fs.log.Info("Restored a delete waiting for the storage: %v", d.Path)
}

// restoreOne reattaches one save. It reports false for a save that can't be
// uploaded ever: its working copy is gone, or its record can't be read or
// doesn't match the working copy, and then the working copy is moved to the
// recovered folder. Any other error keeps the save for the next mount.
func (p *pendingUploads) restoreOne(recordPath, workingCopyPath string) bool {
	data, err := os.ReadFile(recordPath)
	if err != nil {
		p.fs.log.Error("Failed to read a save waiting for upload, it is kept for the next mount: %v", err)
		return true
	}
	var record pendingRecord
	if err := json.Unmarshal(data, &record); err != nil || record.Path == "" {
		p.fs.log.Error("Keeping an unreadable save waiting for upload aside: %v", recordPath)
		return !p.recover(recordPath, workingCopyPath)
	}
	session, err := restoreWriteSession(record.Path, workingCopyPath, record.Mtime, record.New)
	if errors.Is(err, os.ErrNotExist) {
		p.fs.log.Error("Dropping the save of %v, its working copy is gone", record.Path)
		return false
	}
	if err != nil {
		p.fs.log.Error("Failed to restore the save of %v, it is kept for the next mount: %v", record.Path, err)
		return true
	}
	if session.currentSize != record.Size {
		// The working copy changed after it was saved, by a write that wasn't
		// saved, so it isn't what the app saved.
		_ = session.workingCopy.Close()
		p.fs.log.Error("Keeping the save of %v aside, its working copy has %d bytes instead of %d", record.Path, session.currentSize, record.Size)
		return !p.recover(recordPath, workingCopyPath)
	}
	session.baselineSize, session.baselineMtime = record.BaseSize, record.BaseMtime
	node := p.fs.vfs.getOrCreate(record.Path, nodeTypeFile)
	node.writeMu.Lock()
	previous := node.writeSession
	node.writeSession = session
	node.writeMu.Unlock()
	if previous != nil {
		_ = previous.closeAndRemoveWorkingCopy()
	}
	node.updateInfo(fsNodeInfo{
		nodeType: nodeTypeFile,
		size:     session.currentSize,
		modTime:  record.Mtime,
	})
	node.setPendingVisible()
	if record.New {
		node.markUnmaterialized()
	}
	// The save replaces a delete of its path that was also waiting.
	p.dropDelete(record.Path)
	p.fs.log.Info("Restored a save waiting for upload: %v", record.Path)
	return true
}

// recover moves a save that can't be uploaded to the recovered folder, so it
// is kept instead of deleted, and reports whether it did. A save it couldn't
// move stays where it is for the next mount.
func (p *pendingUploads) recover(recordPath, workingCopyPath string) bool {
	dir := filepath.Join(filepath.Dir(p.dir), recoveredDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		p.fs.log.Error("Failed to keep a save aside, it stays where it is: %v", err)
		return false
	}
	name := filepath.Base(workingCopyPath)
	for i := 2; fileExists(filepath.Join(dir, name)); i++ {
		name = fmt.Sprintf("%v-%d", filepath.Base(workingCopyPath), i)
	}
	if err := os.Rename(workingCopyPath, filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.fs.log.Error("Failed to keep %v aside, it stays where it is: %v", workingCopyPath, err)
		return false
	}
	// The record goes with it, for whoever looks at it.
	_ = os.Rename(recordPath, filepath.Join(dir, name+pendingRecordSuffix))
	return true
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// start uploads what was restored.
func (p *pendingUploads) start() {
	p.kick()
}

// kick retries the saves now, as when the storage answers again.
func (p *pendingUploads) kick() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	if p.running {
		p.again = true
		return
	}
	p.running = true
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		p.retry()
	}()
}

// retryLater retries the saves after a delay that grows while they fail.
func (p *pendingUploads) retryLater() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.timer != nil {
		return
	}
	if p.running {
		// A save deferred while a pass runs may come after that pass looked.
		p.later = true
		return
	}
	delay := p.delay
	p.delay = min(p.delay*2, pendingRetryMaxDelay)
	p.timer = time.AfterFunc(delay, func() {
		p.mu.Lock()
		p.timer = nil
		p.mu.Unlock()
		p.kick()
	})
}

func (p *pendingUploads) retry() {
	for {
		failed, skipped := p.retryRound()
		p.mu.Lock()
		if p.again && !p.closed {
			p.again = false
			p.mu.Unlock()
			continue
		}
		p.running = false
		later := failed || skipped || p.later
		p.later = false
		if !failed {
			p.delay = pendingRetryFirstDelay
		}
		p.mu.Unlock()
		if later {
			p.retryLater()
		}
		return
	}
}

// retryRound uploads the saves that wait for the storage, one at a time. It
// stops at the first one that fails, and reports whether one did. Saves of
// files that are still open are left to the save that closes them, and it
// also reports whether it skipped a save for now, as one being renamed.
func (p *pendingUploads) retryRound() (failed bool, skipped bool) {
	for _, d := range p.waitingDeletes() {
		if p.ctx.Err() != nil {
			return false, false
		}
		if err := p.fs.replayDelete(p.ctx, d); err != nil {
			if errors.Is(err, lim.ErrNoSlotsAvailable) || uploadWaitsForStorage(err) {
				return true, false
			}
			p.fs.log.Error("Failed to delete %v from the storage: %v", d.Path, err)
		}
		p.dropDelete(d.Path)
	}
	for _, node := range p.fs.vfs.deferredUploadNodes() {
		session := node.getWriteSession()
		if session == nil {
			continue
		}
		session.mu.Lock()
		busy := session.uploading || session.finalizing || len(session.handles) > 0
		ready := session.uploadDeferred && !busy && !session.renaming && !session.retryHeld && session.mutationCount == 0
		if ready {
			session.uploading = true
			session.finalizing = true
			session.retrying = true
		}
		path := session.path
		session.mu.Unlock()
		if !ready {
			skipped = skipped || !busy
			continue
		}
		release := func() {
			session.mu.Lock()
			session.uploading = false
			session.finalizing = false
			session.retrying = false
			session.cond.Broadcast()
			session.mu.Unlock()
		}
		if p.ctx.Err() != nil {
			release()
			return false, skipped
		}
		copyPath, err := p.fs.keepBothIfChanged(p.ctx, node, session)
		if err != nil {
			release()
			p.fs.log.Info("Couldn't check %v on the storage before uploading it, it is retried later: %v", p.fs.remotePath(path), err)
			if uploadWaitsForStorage(err) || files_sdk.IsRateLimited(err) {
				return true, skipped
			}
			// An answer about this file only, so the other saves go on.
			skipped = true
			continue
		}
		if copyPath != "" {
			path = copyPath
		}

		p.fs.finalizeUploadFromWorkingCopy(p.ctx, path, node, session, ^uint64(0))

		session.mu.Lock()
		session.retrying = false
		session.cond.Broadcast()
		deferred := session.uploadDeferred
		refused := session.lastUploadErr != nil
		session.mu.Unlock()
		if deferred {
			return true, skipped
		}
		if !refused {
			// Unless something has the file open, its working copy is no longer
			// needed.
			if err := node.clearIdleWriteSession(session); err != nil {
				p.fs.log.Debug("RemoteFs: pending uploads: failed clearing the session of %v: %v", path, err)
			}
		}
	}
	return false, skipped
}

// keepBothIfChanged checks, before a waiting save uploads, whether the storage
// changed the file since the save started from it. Uploading would then
// replace someone else's version, so the save moves to a free numbered name
// next to it and uploads there, like the Files.com web app does with an upload
// whose name is taken: "Report.docx" stays, and this computer's version
// becomes "Report_2.docx". It returns the numbered path the save moved to, or
// "" when the save uploads to its own path.
func (fs *RemoteFs) keepBothIfChanged(ctx context.Context, node *fsNode, session *writeSession) (string, error) {
	session.mu.Lock()
	path := session.path
	size, mtime := session.currentSize, session.mtime
	baseSize, baseMtime := session.baselineSize, session.baselineMtime
	session.mu.Unlock()
	newFile := node.isUnmaterialized()

	stored, err := fs.backend.find(files_sdk.FileFindParams{Path: fs.remotePath(path)}, files_sdk.WithContext(ctx))
	if files_sdk.IsNotExist(err) {
		return "", nil
	}
	if files_sdk.IsAuthorizationError(err) || errors.Is(err, iofs.ErrPermission) {
		// The storage doesn't show this file, as in a folder that only takes
		// uploads, so the save uploads like a save made online.
		fs.log.Info("Can't check %v on the storage before uploading it: %v", fs.remotePath(path), err)
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !stored.IsDir() && stored.Size == size && stored.ModTime().Equal(mtime) {
		// An earlier upload of this save reached the storage, but its answer
		// didn't arrive. Only an exact match counts: another version with the
		// same size and a time close to this save's must not be replaced.
		return "", nil
	}
	if !stored.IsDir() && !newFile && !baseMtime.IsZero() && stored.Size == baseSize && stored.ModTime().Equal(baseMtime) {
		return "", nil
	}
	copyPath, err := fs.freeNumberedPath(ctx, path)
	if err != nil {
		return "", err
	}
	if !fs.moveWaitingSave(node, session, path, copyPath, stored) {
		return "", fmt.Errorf("the save of %v didn't move to %v, it was renamed meanwhile or its record couldn't change", path, copyPath)
	}
	fs.log.Info("%v changed on the storage while this computer's version waited, which uploads as %v", fs.remotePath(path), fs.remotePath(copyPath))
	return copyPath, nil
}

// freeNumberedPath returns the first of path_2, path_3, and so on, keeping the
// extension, that neither the storage nor this computer has, like the
// Files.com server names an upload whose name is taken.
func (fs *RemoteFs) freeNumberedPath(ctx context.Context, path string) (string, error) {
	dir, name := path_lib.Split(path)
	ext := path_lib.Ext(name)
	if ext == name {
		// A name like ".profile" has no extension.
		ext = ""
	}
	base := strings.TrimSuffix(name, ext)
	for i := 2; i < 1000; i++ {
		candidate := fmt.Sprintf("%v%v_%d%v", dir, base, i, ext)
		if _, ok := fs.vfs.fetch(candidate); ok {
			continue
		}
		_, err := fs.backend.find(files_sdk.FileFindParams{Path: fs.remotePath(candidate)}, files_sdk.WithContext(ctx))
		if files_sdk.IsNotExist(err) {
			return candidate, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("no free name for a copy of %v", path)
}

// moveWaitingSave moves the waiting save of the file at path to copyPath, as
// a new file, and shows the storage's file at path again. It reports whether
// the save's record has the new path. It moves nothing when the file was
// renamed while the storage was checked, or copyPath was taken meanwhile.
func (fs *RemoteFs) moveWaitingSave(node *fsNode, session *writeSession, path, copyPath string, stored files_sdk.File) bool {
	unlockRangeMutation := fs.lockRangeMutation(path, copyPath)
	node.writeMu.Lock()
	session.mu.Lock()
	current, _ := fs.vfs.fetch(path)
	_, taken := fs.vfs.fetch(copyPath)
	unchanged := session.path == path && current == node && node.writeSession == session && !taken
	moved := unchanged && fs.pending.rewrite(session.recordedPath, copyPath, func(record *pendingRecord) {
		record.Path = copyPath
		record.New = true
		record.BaseSize, record.BaseMtime = 0, time.Time{}
	})
	if moved {
		// Not fs.rename: the lock and the offline keeping of path stay with
		// the storage's file.
		fs.vfs.rename(path, copyPath)
		session.path = copyPath
		session.uploadPathFixed = false
		session.remoteCommitted = false
		session.baselineSize, session.baselineMtime = 0, time.Time{}
	}
	session.mu.Unlock()
	node.writeMu.Unlock()
	if !moved {
		unlockRangeMutation()
		return false
	}
	node.clearDownloadURI()
	node.markUnmaterialized()
	node.setPendingVisible()
	fs.cancelRangeDownloads(path, copyPath)
	// A file kept offline keeps its last version until the storage's is
	// downloaded, as createNode does when a listing finds a new version.
	if !fs.cacheStore.IsKept(path) {
		_ = fs.cacheStore.Delete(path)
	}
	_ = fs.cacheStore.Delete(copyPath)
	unlockRangeMutation()
	fs.createNode(path, stored)
	return true
}

// close stops retrying as the mount stops. A retry under way is canceled and
// waited for, and the working copies are closed: the next mount of the same
// storage uploads the saves still waiting and removes the rest.
func (p *pendingUploads) close() {
	p.mu.Lock()
	p.closed = true
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
	for _, node := range p.fs.vfs.writeSessionNodes() {
		if session := node.getWriteSession(); session != nil {
			session.mu.Lock()
			files := []*os.File{session.workingCopy, session.savedCopy}
			session.workingCopy, session.savedCopy = nil, nil
			session.mu.Unlock()
			for _, f := range files {
				if f != nil {
					_ = f.Close()
				}
			}
		}
	}
}
