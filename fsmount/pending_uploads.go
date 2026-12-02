//go:build linux || windows

package fsmount

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	lim "github.com/Files-com/files-sdk-go/v3/fsmount/internal/limit"
)

const (
	// pendingUploadsDir is the folder of the disk cache's offline storage that
	// holds the working copies of files being saved, and a record next to the
	// working copy of each save that hasn't reached the storage yet.
	pendingUploadsDir = "uploads"
	// pendingRecordSuffix names the record of a save after its working copy.
	pendingRecordSuffix = ".json"
	// pendingDeleteSuffix names the record of a delete waiting for the storage.
	pendingDeleteSuffix = ".delete"

	pendingRetryFirstDelay = 30 * time.Second
	pendingRetryMaxDelay   = 5 * time.Minute
)

// pendingRecord is what a save needs to be uploaded after a restart. New is
// set for a file that isn't on the storage yet. BaseSize and BaseMtime are the
// storage's version the save started from, when known, so a delete after a
// restart still deletes only that version.
type pendingRecord struct {
	Path      string    `json:"path"`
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
		err = writeFileAtomic(p.deleteRecordPath(d.Path), data)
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
		err = writeFileAtomic(pendingRecordPath(workingCopyPath), data)
		p.recordMu.Unlock()
	}
	if err != nil {
		p.fs.log.Error("Failed to record the save of %v, it won't be retried after a restart: %v", path, err)
		return false
	}
	return true
}

// record records the save of session's file. The working copy of an earlier
// save, kept while the file was edited again, is then no longer needed.
func (p *pendingUploads) record(session *writeSession, path string, mtime time.Time, newFile bool) {
	session.mu.Lock()
	workingCopyPath := session.workingCopyPath
	record := pendingRecord{Path: path, Mtime: mtime, New: newFile, BaseSize: session.baselineSize, BaseMtime: session.baselineMtime}
	session.mu.Unlock()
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
		p.fs.log.Error("Failed to read the save of %v to rename it: %v", path, err)
		return false
	}
	record.Path, record.Mtime = path, mtime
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

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// restore reattaches the saves the mount hadn't uploaded when it last stopped,
// so their files show what was saved and are uploaded once the mount starts.
// Working copies without a record were never saved and are removed. It runs
// before the mount starts, while no file is being written.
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

// restoreOne reattaches one save. It reports false only for a save that
// can't be uploaded ever: its record is unreadable, or its working copy is
// gone. Any other error keeps the save for the next mount.
func (p *pendingUploads) restoreOne(recordPath, workingCopyPath string) bool {
	data, err := os.ReadFile(recordPath)
	if err != nil {
		p.fs.log.Error("Failed to read a save waiting for upload, it is kept for the next mount: %v", err)
		return true
	}
	var record pendingRecord
	if err := json.Unmarshal(data, &record); err != nil || record.Path == "" {
		p.fs.log.Error("Dropping an unreadable save waiting for upload: %v", recordPath)
		return false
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
		if p.ctx.Err() != nil {
			session.mu.Lock()
			session.uploading = false
			session.finalizing = false
			session.retrying = false
			session.cond.Broadcast()
			session.mu.Unlock()
			return false, skipped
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
