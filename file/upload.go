package file

import (
	"context"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"sync"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/Files-com/files-sdk-go/v3/file/manager"
	"github.com/Files-com/files-sdk-go/v3/file/status"
	lib "github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/Files-com/files-sdk-go/v3/lib/direction"
)

type UploadOption func(uploadIO) (uploadIO, error)

func UploadWithContext(ctx context.Context) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		params.passedInContext = ctx
		return params, nil
	}
}

func UploadWithReader(reader io.Reader) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		if lenReader, ok := reader.(Len); ok && params.Size == nil {
			params.Size = lib.Int64(int64(lenReader.Len()))
		}
		params.reader = reader
		return params, nil
	}
}

func UploadWithReaderAt(readerAt io.ReaderAt) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		if lenReader, ok := readerAt.(Len); ok && params.Size == nil {
			params.Size = lib.Int64(int64(lenReader.Len()))
		}
		params.readerAt = readerAt
		return params, nil
	}
}

func UploadWithFile(sourcePath string) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		file, err := os.Open(sourcePath)
		if err != nil {
			return params, err
		}
		info, err := file.Stat()
		if err != nil {
			return params, err
		}

		params, err = UploadWithReaderAt(file)(params)
		if err != nil {
			return params, err
		}
		return UploadWithSize(info.Size())(params)
	}
}

func UploadWithDestinationPath(destinationPath string) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		params.Path = destinationPath
		return params, nil
	}
}

func UploadWithProvidedMtime(providedMtime time.Time) UploadOption {
	return UploadWithProvidedMtimePtr(&providedMtime)
}

func UploadWithProvidedMtimePtr(providedMtime *time.Time) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		params.ProvidedMtime = providedMtime
		return params, nil
	}
}

func UploadWithManager(manager lib.ConcurrencyManagerWithSubWorker) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		params.Manager = manager
		params.managerSet = true
		return params, nil
	}
}

func UploadWithSize(size int64) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		params.Size = &size
		return params, nil
	}
}

func UploadWithProgress(progress Progress) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		params.Progress = progress
		return params, nil
	}
}

// UploadRewindAllProgressOnFailure on upload failure rewind all successfully parts
func UploadRewindAllProgressOnFailure() UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		params.RewindAllProgressOnFailure = true
		return params, nil
	}
}

// UploadWithResume continues an earlier upload from what it already sent. An upload from an *os.File starts over instead
// when the file is not the version resume.Source records.
func UploadWithResume(resume UploadResumable) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		if params.Path == "" {
			params.Path = resume.FileUploadPart.Path
		}
		params.Parts = resume.Parts
		params.FileUploadPart = resume.FileUploadPart
		params.uploadV2ResumeTarget = resume.TargetClass
		params.source = resume.Source
		return params, nil
	}
}

func UploadWithActionAttributes(attributes map[string]any) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		params.actionAttributes = attributes
		return params, nil
	}
}

func WithUploadStartedCallback(cb func(files_sdk.FileUploadPart)) UploadOption {
	return func(io uploadIO) (uploadIO, error) {
		io.startedCallback = cb
		return io, nil
	}
}

func WithUploadRenamedCallback(cb func() (path, ref string)) UploadOption {
	return func(io uploadIO) (uploadIO, error) {
		io.renamedCallback = cb
		return io, nil
	}
}

// FinalizationProgress receives Files.com's approximate percentage, 0 to 100, of the work of finishing an upload, or
// nil when its answer gave none.
type FinalizationProgress func(percent *int64)

// UploadWithFinalizationProgress calls progress each time Files.com answers the request that finishes the upload by
// saying it is still finishing it, as it can for a remote server mount or a Files.com Agent. Each call means the upload
// is still pending, at 100 too; whether it completed comes, as for any upload, from the upload's result and error. The
// upload calls progress on its own goroutine and waits for it to return.
func UploadWithFinalizationProgress(progress FinalizationProgress) UploadOption {
	return func(params uploadIO) (uploadIO, error) {
		params.finalizationProgress = progress
		return params, nil
	}
}

func (c *Client) Upload(opts ...UploadOption) error {
	_, err := c.UploadWithResume(opts...)

	return err
}

func (c *Client) UploadWithResume(opts ...UploadOption) (UploadResumable, error) {
	uploadIo := uploadIO{
		Client:          c,
		Manager:         manager.Default().FilePartsManager,
		passedInContext: context.Background(),
		ByteOffset:      ByteOffset{PartSizes: lib.PartSizes},
	}

	for _, opt := range opts {
		var err error
		uploadIo, err = opt(uploadIo)
		if err != nil {
			return UploadResumable{}, err
		}
	}
	return (&uploadIo).Run(uploadIo.passedInContext)
}

// UploadFile Deprecated use c.Upload(UploadWithFile(sourcePath), UploadWithDestinationPath(destinationPath))
func (c *Client) UploadFile(sourcePath string, destinationPath string, opts ...UploadOption) error {
	return c.Upload(append(opts, UploadWithFile(sourcePath), UploadWithDestinationPath(destinationPath))...)
}

func (c *Client) UploadRetry(job Job, opts ...files_sdk.RequestResponseOption) *Job {
	newJob := job.ClearStatuses()
	return c.Uploader(
		UploaderParams{
			Sync:                                 newJob.Sync,
			DryRun:                               newJob.Params.(UploaderParams).DryRun,
			LocalPath:                            newJob.LocalPath,
			RemotePath:                           newJob.RemotePath,
			EventsReporter:                       newJob.EventsReporter,
			Manager:                              newJob.Manager,
			RetryPolicy:                          newJob.RetryPolicy.(RetryPolicy),
			Ignore:                               newJob.Params.(UploaderParams).Ignore,
			Include:                              newJob.Params.(UploaderParams).Include,
			SyncAfterActions:                     newJob.Params.(UploaderParams).SyncAfterActions,
			AdaptiveConcurrency:                  newJob.Params.(UploaderParams).AdaptiveConcurrency,
			AdaptiveConcurrencyUseSDKDefaultCaps: newJob.Params.(UploaderParams).AdaptiveConcurrencyUseSDKDefaultCaps,
			AdaptiveConcurrencyShareJobLearning:  newJob.Params.(UploaderParams).AdaptiveConcurrencyShareJobLearning,
			AdaptiveUploadStartup:                newJob.Params.(UploaderParams).AdaptiveUploadStartup,
			AdaptiveUploadV2TargetClassifier:     newJob.Params.(UploaderParams).AdaptiveUploadV2TargetClassifier,
		},
		opts...,
	)
}

type UploaderParams struct {
	// Ignore gitignore formatted patterns, matched without regard to case or accents
	Ignore []string
	// Include gitignore formatted patterns, matched without regard to case or accents
	Include []string
	// Sync compare destination and only upload if different or non-existent.
	Sync bool
	// LocalPaths files or directories to upload.
	LocalPaths []string
	// LocalPath a file or directory to recursively upload. A directory ending in a
	// separator or a "." component ("source/", "source/.", ".") uploads its contents
	// into RemotePath; otherwise the directory itself is uploaded under RemotePath.
	LocalPath string
	// RemotePath destination path for files.com, formatted `/` path separator.
	RemotePath string
	// DryRun see what files would be uploaded.
	DryRun bool
	// NoOverwrite do not overwrite existing files.
	NoOverwrite bool
	// SyncAfterActions optionally run source cleanup/move actions after sync comparison.
	SyncAfterActions SyncAfterActions
	// PriorResumable restores mid-upload state so the upload continues from where it left off.
	PriorResumable UploadResumable
	// PriorJobCheckpoint restores folder-level upload state on resume.
	PriorJobCheckpoint *JobUploadCheckpoint
	// RetryPolicy config for retrying errored uploads.
	RetryPolicy
	// EventsReporter log file events
	EventsReporter
	// Manager limit concurrency
	*manager.Manager
	*Job
	config        files_sdk.Config
	PreserveTimes bool
	// AdaptiveConcurrency explicitly opts this upload job into the upload V2
	// engine. Existing SDK callers remain on the V1 path unless this is true.
	// Any configured concurrent connection limit is used as a maximum cap, not
	// a fixed target.
	AdaptiveConcurrency bool
	// AdaptiveConcurrencyUseSDKDefaultCaps keeps SDK V2 concurrency caps and
	// shared adaptive learning when Manager is present only for job scheduling:
	// the job's uploads share one adaptive part target, which other jobs do not
	// share, within a part budget shared by every job in the process that uses
	// SDK default caps (manager.SetAdaptiveUploadV2ConcurrentFileParts).
	// When false and Manager is provided, V2 treats that Manager as an explicit
	// cap, and each upload learns in isolation unless
	// AdaptiveConcurrencyShareJobLearning is set.
	AdaptiveConcurrencyUseSDKDefaultCaps bool
	// AdaptiveConcurrencyShareJobLearning lets this job's uploads share their
	// adaptive part target under an explicit Manager cap: what one file's parts
	// teach it, such as failures or throttling lowering it, applies to the job's
	// other files, and files of one part do not hold it to one. The Manager
	// stays the hard limit on part requests for everything that uses it, and
	// other jobs and standalone uploads keep learning on their own. It has no
	// effect without AdaptiveConcurrency or a Manager, or with
	// AdaptiveConcurrencyUseSDKDefaultCaps, which shares learning already.
	AdaptiveConcurrencyShareJobLearning bool
	// AdaptiveUploadStartup selects how the job's adaptive uploads start their
	// part requests to S3 (UploadStartup); the zero value is
	// UploadStartupDefault. An explicit start in AdaptiveUploadV2Tuning takes
	// precedence. It has no effect without AdaptiveConcurrency.
	AdaptiveUploadStartup UploadStartup
	// AdaptiveUploadV2TargetClassifier optionally overrides the SDK's upload V2
	// target classifier. Custom targets use default SDK transfer behavior but
	// keep separate adaptive manager cache entries and telemetry target labels.
	AdaptiveUploadV2TargetClassifier UploadV2TargetClassifier
	// AdaptiveUploadReadyRunwaySet applies the ready-runway values below. When
	// false, V2 uses its built-in defaults.
	AdaptiveUploadReadyRunwaySet bool
	// AdaptiveUploadReadyRunwayParts controls how many upload parts V2 may
	// prepare ahead of admitted HTTP concurrency. Zero disables the runway.
	AdaptiveUploadReadyRunwayParts int
	// AdaptiveUploadReadyRunwayBytes caps the extra queued bytes for prepared
	// runway parts. Zero leaves queued runway bytes uncapped.
	AdaptiveUploadReadyRunwayBytes int64
	// AdaptiveUploadV2TuningSet applies V2 tuning overrides below.
	// When false, V2 uses built-in defaults.
	AdaptiveUploadV2TuningSet bool
	// AdaptiveUploadV2Tuning holds opt-in V2 transfer tuning.
	AdaptiveUploadV2Tuning UploadV2Tuning
}

func expand(path string) (string, error) {
	if len(path) == 0 || path[0] != '~' {
		return path, nil
	}
	usr, err := user.Current()
	if err != nil {
		return "", err
	}
	return filepath.Join(usr.HomeDir, path[1:]), nil
}

// localPathSelectsContents reports whether a directory source is written the
// way rsync reads it: a trailing separator ("source/") or an explicit final
// current-directory component ("source/." or ".") selects the directory's
// contents, while a plain directory path selects the directory itself. It must
// inspect the path as given, because tilde expansion and filepath.Abs remove
// both markers.
func localPathSelectsContents(path string) bool {
	if path == "" {
		return false
	}
	if path == "." {
		return true
	}
	if os.IsPathSeparator(path[len(path)-1]) {
		return true
	}
	return len(path) >= 2 && path[len(path)-1] == '.' && os.IsPathSeparator(path[len(path)-2])
}

func (c *Client) Uploader(params UploaderParams, opts ...files_sdk.RequestResponseOption) *Job {
	job := (&Job{}).Init()
	params.config = c.Config
	SetJobParams(job, direction.UploadType, params, c.Logger, (&FS{}).Init(c.Config, true))
	job.Config = params.config
	job.CodeStart = func() {
		params.Job = job
		job.Params = params
		params.RemotePath = lib.Path{Path: params.RemotePath}.PruneStartingSlash().String()
		file := &UploadStatus{
			file:       files_sdk.File{},
			remotePath: params.RemotePath,
			localPath:  params.LocalPath,
			status:     status.Queued,
			job:        job,
			Mutex:      &sync.RWMutex{},
		}
		expandedPath, err := expand(params.LocalPath)
		if errorJob(job, *file, err) {
			return
		}
		absolutePath, err := filepath.Abs(expandedPath)
		if errorJob(job, *file, err) {
			return
		}
		if localPathSelectsContents(params.LocalPath) {
			params.LocalPath = absolutePath + string(os.PathSeparator)
		} else {
			params.LocalPath = absolutePath
		}
		job.Params = params
		job.LocalPath = params.LocalPath
		job.RemotePath = params.RemotePath

		uploader(files_sdk.ContextOption(opts), c, params, opts...).CodeStart()
	}
	registerSyncAfterActions(job, params.SyncAfterActions, params.DryRun, c.Config, opts...)

	return job
}
