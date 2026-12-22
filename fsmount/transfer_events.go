//go:build linux || windows

package fsmount

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Files-com/files-sdk-go/v3/fsmount/events"
	"github.com/Files-com/files-sdk-go/v3/fsmount/internal/log"
)

const (
	transferProgressMinBytes    int64 = 128 * 1024
	transferProgressMinInterval       = 500 * time.Millisecond
	transferredBytesUnchanged   int64 = -1
)

type transferReporter struct {
	publisher events.EventPublisher
	logger    log.Logger

	id         string
	direction  events.TransferDirection
	localPath  string
	remotePath string
	size       int64
	startedAt  time.Time

	transferredBytes  int64
	lastProgressAt    time.Time
	lastProgressBytes int64
	progressEmitted   bool
	terminalEmitted   bool

	mu sync.Mutex
}

func (fs *RemoteFs) newTransferReporter(direction events.TransferDirection, path string, size int64) *transferReporter {
	localPath, remotePath := fs.paths(path)
	return fs.newTransferReporterForPaths(direction, localPath, remotePath, size)
}

func (fs *RemoteFs) newTransferReporterForPaths(direction events.TransferDirection, localPath string, remotePath string, size int64) *transferReporter {
	if size < 0 {
		size = 0
	}
	startedAt := time.Now()
	return &transferReporter{
		publisher:      fs.eventPublisher(),
		logger:         fs.log,
		id:             fs.nextTransferID(direction),
		direction:      direction,
		localPath:      localPath,
		remotePath:     remotePath,
		size:           size,
		startedAt:      startedAt,
		lastProgressAt: startedAt,
	}
}

func (fs *RemoteFs) eventPublisher() events.EventPublisher {
	if fs.events != nil {
		return fs.events
	}
	return &events.NoOpEventPublisher{}
}

func (fs *RemoteFs) nextTransferID(direction events.TransferDirection) string {
	seq := atomic.AddUint64(&fs.transferSeq, 1)
	return fmt.Sprintf("fsmount-%s-%d-%d", direction, time.Now().UnixNano(), seq)
}

// Queued reports the transfer as waiting to start, unless it already has.
func (r *transferReporter) Queued() {
	r.mu.Lock()
	started := r.progressEmitted || r.terminalEmitted
	r.mu.Unlock()
	if started {
		return
	}
	r.publish(events.TransferStatusQueued, transferredBytesUnchanged, time.Time{}, "")
}

func (r *transferReporter) Progress(delta int64) {
	r.progress(delta, 0)
}

// ProgressResized is Progress for a row whose size changes as it goes, like a
// download of part of a file that learns how much it fetches along the way.
// The row grows to size, and never reports less than it has transferred.
func (r *transferReporter) ProgressResized(delta int64, size int64) {
	r.progress(delta, size)
}

func (r *transferReporter) progress(delta int64, size int64) {
	if delta == 0 {
		return
	}

	now := time.Now()
	r.mu.Lock()
	if r.terminalEmitted {
		r.mu.Unlock()
		return
	}

	r.transferredBytes += delta
	if size > 0 {
		r.size = max(r.size, size, r.transferredBytes)
	}
	r.normalizeTransferredLocked()
	if delta < 0 {
		if r.lastProgressBytes > r.transferredBytes {
			r.lastProgressBytes = r.transferredBytes
		}
		r.mu.Unlock()
		return
	}

	shouldPublish := !r.progressEmitted ||
		r.transferredBytes-r.lastProgressBytes >= transferProgressMinBytes ||
		now.Sub(r.lastProgressAt) >= transferProgressMinInterval
	if !shouldPublish {
		r.mu.Unlock()
		return
	}

	firstProgress := !r.progressEmitted
	r.progressEmitted = true
	r.lastProgressAt = now
	r.lastProgressBytes = r.transferredBytes
	event := r.eventLocked(events.TransferStatusTransferring, time.Time{}, "")
	r.mu.Unlock()

	if firstProgress {
		r.logEvent(event)
	}
	r.publisher.Publish(event)
}

func (r *transferReporter) Complete(transferredBytes int64) {
	r.terminal(events.TransferStatusComplete, transferredBytes, "", false)
}

// CompletePartial finishes a row that fetched only part of a file. The row's
// size becomes what it fetched, so it doesn't claim the whole file.
func (r *transferReporter) CompletePartial(transferredBytes int64) {
	r.terminal(events.TransferStatusComplete, transferredBytes, "", true)
}

// Waiting reports an upload that waits until the storage can be reached. The
// row stays open and starts over when the upload is sent again.
func (r *transferReporter) Waiting() {
	r.mu.Lock()
	if r.terminalEmitted {
		r.mu.Unlock()
		return
	}
	r.lastProgressBytes = 0
	r.progressEmitted = false
	r.mu.Unlock()
	r.publish(events.TransferStatusWaiting, 0, time.Time{}, "")
}

// setFile points the row of a waiting upload at the file it now stands for,
// which a rename or a newer save changed.
func (r *transferReporter) setFile(localPath string, remotePath string, size int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.localPath, r.remotePath = localPath, remotePath
	r.size = max(size, 0)
}

// Canceled ends a row whose upload won't happen here, as a waiting save of a
// file that was deleted, or one left for the next mount.
func (r *transferReporter) Canceled() {
	r.terminal(events.TransferStatusCanceled, transferredBytesUnchanged, "", false)
}

// Error ends the row of an upload or download that failed. A nil r is one that
// failed before it had a row.
func (r *transferReporter) Error(err error, transferredBytes int64) {
	if r == nil || err == nil {
		return
	}

	status := events.TransferStatusErrored
	if errors.Is(err, context.Canceled) {
		status = events.TransferStatusCanceled
	}
	r.terminal(status, transferredBytes, err.Error(), false)
}

func (r *transferReporter) terminal(status events.TransferStatus, transferredBytes int64, message string, sizeIsTransferred bool) {
	r.mu.Lock()
	if r.terminalEmitted {
		r.mu.Unlock()
		return
	}
	if transferredBytes >= 0 {
		r.transferredBytes = transferredBytes
	}
	if sizeIsTransferred {
		r.size = max(r.transferredBytes, 0)
	}
	r.normalizeTransferredLocked()
	if r.size == 0 && r.transferredBytes > 0 {
		r.size = r.transferredBytes
	}
	r.terminalEmitted = true
	event := r.eventLocked(status, time.Now(), message)
	r.mu.Unlock()

	r.logEvent(event)
	r.publisher.Publish(event)
}

func (r *transferReporter) publish(status events.TransferStatus, transferredBytes int64, endedAt time.Time, message string) {
	r.mu.Lock()
	if transferredBytes >= 0 {
		r.transferredBytes = transferredBytes
	}
	r.normalizeTransferredLocked()
	event := r.eventLocked(status, endedAt, message)
	r.mu.Unlock()

	r.logEvent(event)
	r.publisher.Publish(event)
}

func (r *transferReporter) logEvent(event events.TransferEvent) {
	if r.logger == nil {
		return
	}
	r.logger.Debug(
		"RemoteFs: mount transfer event id=%s direction=%s status=%s path=%s transferred=%d size=%d",
		event.ID,
		event.Direction,
		event.Status,
		event.RemotePath,
		event.TransferredBytes,
		event.Size,
	)
}

func (r *transferReporter) eventLocked(status events.TransferStatus, endedAt time.Time, message string) events.TransferEvent {
	return events.TransferEvent{
		ID:               r.id,
		Direction:        r.direction,
		LocalPath:        r.localPath,
		RemotePath:       r.remotePath,
		Size:             r.size,
		TransferredBytes: r.transferredBytes,
		Status:           status,
		StartedAt:        r.startedAt,
		EndedAt:          endedAt,
		Error:            message,
	}
}

func (r *transferReporter) normalizeTransferredLocked() {
	if r.transferredBytes < 0 {
		r.transferredBytes = 0
	}
	if r.size > 0 && r.transferredBytes > r.size {
		r.transferredBytes = r.size
	}
}

// reportWaiting shows the save of session at path as waiting for the storage,
// and returns the row it is on: transfer, the row of the upload that just
// failed, or else the row the save already has, or a new one.
func (fs *RemoteFs) reportWaiting(session *writeSession, path string, transfer *transferReporter) *transferReporter {
	session.mu.Lock()
	if transfer == nil {
		transfer = session.waitingTransfer
	}
	size := session.currentSize
	session.mu.Unlock()
	if transfer == nil {
		transfer = fs.newTransferReporter(events.TransferDirectionUpload, path, size)
	} else {
		localPath, remotePath := fs.paths(path)
		transfer.setFile(localPath, remotePath, size)
	}
	transfer.Waiting()
	return transfer
}

// waitingMoved shows the waiting save of session under path, its file's new
// name.
func (fs *RemoteFs) waitingMoved(session *writeSession, path string) {
	session.mu.Lock()
	transfer := session.waitingTransfer
	session.mu.Unlock()
	if transfer != nil {
		fs.reportWaiting(session, path, transfer)
	}
}

// deferUpload makes the save of session at path wait for the storage, and
// shows it as waiting. transfer is the row of the upload that just failed, or
// nil when none ran. newFile is as in writeSessionDeferUpload.
func (fs *RemoteFs) deferUpload(node *fsNode, session *writeSession, path string, newFile bool, transfer *transferReporter) {
	transfer = fs.reportWaiting(session, path, transfer)
	if !node.writeSessionDeferUpload(newFile, transfer) {
		// The file was deleted meanwhile, so nothing will upload.
		transfer.Canceled()
		return
	}
	if fs.pending.stopped() {
		// The next mount shows the save again when it restores it.
		if transfer := session.takeWaitingTransfer(); transfer != nil {
			transfer.Canceled()
		}
	}
}
