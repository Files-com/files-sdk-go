package file

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Files-com/files-sdk-go/v3/file/status"
	"github.com/Files-com/files-sdk-go/v3/lib/direction"
)

type RetryPolicy struct {
	Type RetryPolicyType
	// RetryCount is how many retries in a row may get the job no further before it stops retrying.
	RetryCount int
	Backoff    int
}

func (p RetryPolicy) WaitSec(retry int) time.Duration {
	if p.Backoff == 0 {
		p.Backoff = 2
	}
	return time.Second * time.Duration(p.Backoff*retry)
}

type RetryPolicyType string

const (
	RetryAll        = RetryPolicyType("RetryAll")
	RetryUnfinished = RetryPolicyType("RetryUnfinished")
)

func RetryByPolicy(ctx context.Context, job *Job, policy RetryPolicy, signalEvents bool) {
	switch policy.Type {
	case RetryAll:
		RetryByStatus(ctx, job, signalEvents, policy, status.Included...)
	case RetryUnfinished:
		RetryByStatus(ctx, job, signalEvents, policy, append(status.Running, []status.GetStatus{status.Errored, status.Canceled}...)...)
	}
}

func RetryByStatus(ctx context.Context, job *Job, signalEvents bool, policy RetryPolicy, s ...status.GetStatus) {
	left, kept := unfinished(job, s...), keptBytes(job)
	fewestLeft, mostKept := left, kept
	for retriesWithoutProgress := 0; left > 0 && retriesWithoutProgress < policy.RetryCount && ctx.Err() == nil; {
		if retriesWithoutProgress > 1 {
			wait := policy.WaitSec(retriesWithoutProgress - 1)
			job.Logger.Printf("retry: %v in a row without progress, backing off %v", retriesWithoutProgress, wait)
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return
			}
		}
		switch job.Direction {
		case direction.DownloadType:
			retryDownload(ctx, job, signalEvents, s)
		case direction.UploadType:
			retryUpload(ctx, job, signalEvents, s)
		default:
			panic("invalid direction")
		}
		left, kept = unfinished(job, s...), keptBytes(job)
		if left < fewestLeft || kept > mostKept {
			retriesWithoutProgress = 0
		} else {
			retriesWithoutProgress++
		}
		fewestLeft, mostKept = min(fewestLeft, left), max(mostKept, kept)
	}
}

func unfinished(job *Job, s ...status.GetStatus) (count int) {
	for _, file := range filesToRetry(job, s...) {
		if !file.Status().Is(status.Complete, status.FolderCreated) {
			count++
		}
	}
	return count
}

func keptBytes(job *Job) (kept int64) {
	job.statusesMutex.RLock()
	defer job.statusesMutex.RUnlock()
	for _, file := range job.Statuses {
		if file.Status().Is(status.Complete) {
			kept += file.Size()
		} else if upload, ok := file.(checkpointResumableProvider); ok {
			kept += upload.CheckpointResumable().Parts.SuccessfulBytes()
		}
	}
	return kept
}

func filesToRetry(job *Job, s ...status.GetStatus) []IFile {
	files := job.Sub(s...).Statuses
	retryable := files[:0]
	for _, file := range files {
		var pathErr downloadPathError
		if !errors.As(file.Err(), &pathErr) {
			retryable = append(retryable, file)
		}
	}
	return retryable
}

func retryUpload(ctx context.Context, job *Job, signalEvents bool, s []status.GetStatus) {
	onComplete := make(chan *UploadStatus)
	defer close(onComplete)
	enqueueByStatus(ctx, job, signalEvents,
		func(s IFile, jobCxt context.Context) {
			job.UpdateStatus(status.Retrying, s.(*UploadStatus), nil)
			enqueueUpload(jobCxt, job, s.(*UploadStatus), onComplete)
		}, func() {
			<-onComplete
		},
		s...,
	)
}

func retryDownload(ctx context.Context, job *Job, signalEvents bool, s []status.GetStatus) {
	onComplete := make(chan *DownloadStatus)
	defer close(onComplete)
	enqueueByStatus(ctx, job, signalEvents,
		func(s IFile, jobCxt context.Context) {
			job.UpdateStatus(status.Retrying, s.(*DownloadStatus), nil)
			enqueueDownload(jobCxt, job, s.(*DownloadStatus), onComplete)
		}, func() {
			<-onComplete
		},
		s...,
	)
}

func enqueueByStatus(ctx context.Context, job *Job, signalEvents bool, enqueue func(IFile, context.Context), waitForComplete func(), s ...status.GetStatus) {
	files := filesToRetry(job, s...)
	if len(files) == 0 {
		return
	}
	jobCtx := job.WithContext(ctx)

	count := 0

	if signalEvents {
		job.ClearCalled()
		job.Start(false)
		job.Scan()
	}

	var types []string
	for _, st := range s {
		types = append(types, st.Status().String())
	}
	job.Logger.Printf("retrying %v files (%v)", strings.Join(types, ", "), len(files))

	fileAdmissionManager := job.fileAdmissionManager()
	for _, file := range files {
		if fileAdmissionManager.WaitWithContext(jobCtx) {
			count += 1
			go enqueue(file, jobCtx)
		}
	}
	if signalEvents {
		job.EndScan()
	}
	for range count {
		waitForComplete()
	}
	if signalEvents {
		job.Finish()
	}
}
