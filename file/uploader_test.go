package file

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"math"
	mathrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/Files-com/files-sdk-go/v3/directory"
	uploadManager "github.com/Files-com/files-sdk-go/v3/file/manager"
	"github.com/Files-com/files-sdk-go/v3/file/status"
	"github.com/Files-com/files-sdk-go/v3/ignore"
	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type MockUploader struct {
	files_sdk.File
	findError   files_sdk.ResponseError
	uploadError error
}

func TestUploadV1RefreshesExpiredFirstPartURL(t *testing.T) {
	server := (&MockAPIServer{T: t}).Do()
	defer server.Shutdown()
	server.MockFiles["v1-expired-first-part.txt"] = mockFile{File: files_sdk.File{Size: 1}}

	client := server.Client()
	_, err := client.UploadWithResume(
		UploadWithReaderAt(bytes.NewReader([]byte("a"))),
		UploadWithDestinationPath("v1-expired-first-part.txt"),
		UploadWithSize(1),
		UploadWithResume(UploadResumable{FileUploadPart: files_sdk.FileUploadPart{
			HttpMethod:    "POST",
			Path:          "v1-expired-first-part.txt",
			Ref:           "put-expired-first-part",
			ParallelParts: lib.Bool(true),
			PartNumber:    1,
			UploadUri:     server.Server.URL + "/expired-upload",
			Expires:       time.Now().Add(-time.Hour).Format(time.RFC3339),
		}}),
		UploadWithManager(lib.NewConstrainedWorkGroup(1)),
	)

	require.NoError(t, err)
	assert.Len(t, server.TrackRequest["/api/rest/v1/file_actions/begin_upload/*path"], 1)
	assert.Empty(t, server.TrackRequest["/expired-upload"])
}

// A checkpoint saved before any part was sent has a ref and an expiry but no upload URL. Resuming it asks begin_upload
// for a URL with that ref instead of sending part 1 to an empty URL.
func TestUploadResumeWithRefOnlyFetchesUploadURL(t *testing.T) {
	for _, test := range []struct {
		name string
		opts []UploadOption
	}{
		{name: "v1"},
		{name: "v2", opts: []UploadOption{UploadWithV2()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := (&MockAPIServer{T: t}).Do()
			defer server.Shutdown()

			filename := "resume-ref-only.txt"
			server.MockFiles[filename] = mockFile{File: files_sdk.File{Size: 1}}
			var mu sync.Mutex
			var beginUploadRefs []string
			server.MockRoute("/api/rest/v1/file_actions/begin_upload/"+filename, func(c *gin.Context, model interface{}) bool {
				params := model.(files_sdk.FileBeginUploadParams)
				mu.Lock()
				beginUploadRefs = append(beginUploadRefs, params.Ref)
				mu.Unlock()
				c.JSON(http.StatusOK, files_sdk.FileUploadPartCollection{{
					HttpMethod:    "PUT",
					Path:          filename,
					Ref:           params.Ref,
					UploadUri:     server.Server.URL + "/resume-ref-only-upload",
					ParallelParts: lib.Bool(true),
					Expires:       time.Now().Add(time.Hour).Format(time.RFC3339),
					PartNumber:    params.Part,
				}})
				return true
			})
			server.GetRouter().PUT("/resume-ref-only-upload", func(c *gin.Context) {
				_, _ = io.Copy(io.Discard, c.Request.Body)
				c.Header("Etag", "etag-1")
				c.Status(http.StatusOK)
			})

			_, err := server.Client().UploadWithResume(append(test.opts,
				UploadWithReaderAt(bytes.NewReader([]byte("a"))),
				UploadWithDestinationPath(filename),
				UploadWithSize(1),
				UploadWithResume(UploadResumable{FileUploadPart: files_sdk.FileUploadPart{
					HttpMethod:    "PUT",
					Ref:           "resume-ref-only-ref",
					ParallelParts: lib.Bool(true),
					Expires:       time.Now().Add(time.Hour).Format(time.RFC3339),
				}}),
				UploadWithManager(lib.NewConstrainedWorkGroup(1)),
			)...)

			require.NoError(t, err)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, []string{"resume-ref-only-ref"}, beginUploadRefs)
		})
	}
}

func TestUploadV2NetworkFailureIsNotCanceled(t *testing.T) {
	server := (&MockAPIServer{T: t}).Do()
	defer server.Shutdown()

	filename := "v2-network-failure.txt"
	size := int64(16*1024*1024 + 1)
	server.MockFiles[filename] = mockFile{File: files_sdk.File{Size: size}}
	secondPartStarted := make(chan struct{})
	var secondPartStartedOnce sync.Once
	releaseSecondPart := make(chan struct{})
	defer close(releaseSecondPart)
	server.GetRouter().POST("/v2-network-failure-upload", func(c *gin.Context) {
		if _, err := io.Copy(io.Discard, c.Request.Body); err != nil {
			t.Errorf("reading upload part: %v", err)
			c.Status(http.StatusInternalServerError)
			return
		}
		switch c.Query("part_number") {
		case "1":
			<-secondPartStarted
			c.Status(http.StatusServiceUnavailable)
		case "2":
			secondPartStartedOnce.Do(func() { close(secondPartStarted) })
			select {
			case <-c.Request.Context().Done():
			case <-releaseSecondPart:
			}
		default:
			t.Errorf("unexpected upload part %q", c.Query("part_number"))
			c.Status(http.StatusBadRequest)
		}
	})
	expires := time.Now().Add(time.Hour).Format(time.RFC3339)
	server.MockRoute("/api/rest/v1/file_actions/begin_upload/"+filename, func(c *gin.Context, model interface{}) bool {
		params := model.(files_sdk.FileBeginUploadParams)
		if params.Part == 0 {
			params.Part = 1
		}
		c.JSON(http.StatusOK, files_sdk.FileUploadPartCollection{
			files_sdk.FileUploadPart{
				HttpMethod:    "POST",
				Path:          filename,
				Ref:           "v2-network-failure-ref",
				UploadUri:     fmt.Sprintf("%s/v2-network-failure-upload?part_number=%d", server.Server.URL, params.Part),
				ParallelParts: lib.Bool(true),
				Expires:       expires,
				PartNumber:    params.Part,
			},
		})
		return true
	})

	client := server.Client()
	client.Config.Client.RetryMax = 0
	_, err := client.UploadWithResume(
		UploadWithV2(),
		UploadWithReaderAt(bytes.NewReader(make([]byte, size))),
		UploadWithDestinationPath(filename),
		UploadWithSize(size),
		UploadWithManager(lib.NewConstrainedWorkGroup(2)),
	)

	require.Error(t, err)
	require.ErrorContains(t, err, "status code: 503")
	require.NotErrorIs(t, err, context.Canceled)

	job := (&Job{Logger: lib.NullLogger{}}).Init()
	upload := &UploadStatus{status: status.Uploading, Mutex: &sync.RWMutex{}}
	job.UpdateStatus(status.Errored, upload, err)
	require.True(t, upload.Status().Is(status.Errored))
	require.ErrorContains(t, upload.Err(), "status code: 503")
}

func TestUploadV2CancelWithCauseIsCanceled(t *testing.T) {
	server := (&MockAPIServer{T: t}).Do()
	defer server.Shutdown()

	// Callers cancel jobs with their own cause, e.g. io.EOF when the desktop app
	// closes its helper connection. Resuming skips begin_upload, so the upload
	// engine is the first to see the canceled context.
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(io.EOF)
	_, err := server.Client().UploadWithResume(
		UploadWithV2(),
		UploadWithContext(ctx),
		UploadWithReaderAt(bytes.NewReader([]byte("x"))),
		UploadWithDestinationPath("v2-cancel-cause.txt"),
		UploadWithSize(1),
		UploadWithResume(UploadResumable{FileUploadPart: files_sdk.FileUploadPart{
			HttpMethod:    "POST",
			Ref:           "v2-cancel-cause-ref",
			UploadUri:     server.Server.URL + "/upload/v2-cancel-cause.txt?part_number=1",
			ParallelParts: lib.Bool(true),
			Expires:       time.Now().Add(time.Hour).Format(time.RFC3339),
			PartNumber:    1,
		}}),
	)

	require.ErrorIs(t, err, context.Canceled)

	job := (&Job{Logger: lib.NullLogger{}}).Init()
	upload := &UploadStatus{status: status.Uploading, Mutex: &sync.RWMutex{}}
	job.UpdateStatus(status.Errored, upload, err)
	require.True(t, upload.Status().Is(status.Canceled))
	require.NoError(t, upload.Err())
}

// Each attempt of a part sends its exact range, across a connection lost mid-body and an expired upload URL, whether the
// part was scheduled directly or from the ready runway, and once the upload is complete its source can be deleted, as
// sync's delete-source action does. On Windows each running part reads the file the uploader opened through a handle of
// its own, which no part keeps past its result; elsewhere the parts share the file.
func TestUploaderSendsExactRangesAcrossRetries(t *testing.T) {
	for _, test := range []struct {
		name         string
		params       UploaderParams
		wantPrepared int
	}{
		{name: "scheduled directly", params: UploaderParams{AdaptiveUploadReadyRunwaySet: true}},
		{name: "ready runway", wantPrepared: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			source, data := writeOwnedHandlesSource(t)
			server := (&MockAPIServer{T: t}).Do()
			t.Cleanup(server.Shutdown)
			server.MockFiles["dest"] = mockFile{File: files_sdk.File{Type: "directory"}}
			serveOwnedHandlesBeginUpload(server, "dest/source.bin", int64(len(data)))
			retried := 16 * uploadV2MiB
			var mu sync.Mutex
			attempts := map[int64]int{}
			sent := map[int64][]byte{}
			server.GetRouter().POST("/owned-handles-upload", func(c *gin.Context) {
				offset, err := strconv.ParseInt(c.Query("part_offset"), 10, 64)
				if err != nil || offset+c.Request.ContentLength > int64(len(data)) {
					t.Errorf("unexpected part %q of %d bytes", c.Query("part_offset"), c.Request.ContentLength)
					c.Status(http.StatusBadRequest)
					return
				}
				mu.Lock()
				attempts[offset]++
				attempt := attempts[offset]
				mu.Unlock()
				if offset == retried && attempt == 1 {
					// The connection is lost halfway through the part's body.
					_, _ = io.CopyN(io.Discard, c.Request.Body, c.Request.ContentLength/2)
					if conn, _, err := c.Writer.Hijack(); err == nil {
						_ = conn.Close()
					}
					return
				}
				body, err := io.ReadAll(c.Request.Body)
				if err != nil {
					c.Status(http.StatusBadRequest)
					return
				}
				if !bytes.Equal(data[offset:offset+c.Request.ContentLength], body) {
					t.Errorf("attempt %d of the part at %d sent other bytes than its range", attempt, offset)
				}
				if offset == retried && attempt == 2 {
					c.Data(http.StatusForbidden, "application/xml", []byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Request has expired</Message></Error>`))
					return
				}
				mu.Lock()
				sent[offset] = body
				mu.Unlock()
				c.Header("Etag", fmt.Sprintf("etag-%d", offset))
				c.Status(http.StatusOK)
			})

			var logs bytes.Buffer
			client := server.Client()
			client.Config.Logger = log.New(&logs, "", 0)
			params := test.params
			params.LocalPaths = []string{source}
			params.RemotePath = "dest/"
			params.AdaptiveConcurrency = true
			job := client.Uploader(params)
			deleted := make(chan error, 1)
			job.RegisterFileEvent(func(f JobFile) {
				deleted <- os.Remove(f.LocalPath)
			}, status.Complete)
			job.Start()
			job.Wait()

			require.Len(t, job.Statuses, 1)
			require.NoError(t, job.Statuses[0].Err())
			require.Len(t, deleted, 1)
			assert.NoError(t, <-deleted)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, 3, attempts[retried])
			var uploaded []byte
			for _, offset := range slices.Sorted(maps.Keys(sent)) {
				uploaded = append(uploaded, sent[offset]...)
			}
			assert.True(t, bytes.Equal(data, uploaded), "the parts sent other bytes than the file")
			logText := logs.String()
			if runtime.GOOS == "windows" {
				assert.Regexp(t, `scheduler_owned_part_handles: 3(,|\n)`, logText)
				assert.Regexp(t, `scheduler_owned_part_handle_fallbacks: 0(,|\n)`, logText)
			}
			assert.Regexp(t, fmt.Sprintf(`scheduler_dispatched_prepared_parts: %d(,|\n)`, test.wantPrepared), logText)
		})
	}
}

// writeOwnedHandlesSource writes the random bytes of three upload v2 parts: two of 16 MiB and a short one.
func writeOwnedHandlesSource(t *testing.T) (string, []byte) {
	t.Helper()
	data := make([]byte, 2*16*uploadV2MiB+4097)
	_, _ = mathrand.NewChaCha8([32]byte{1}).Read(data)
	path := filepath.Join(t.TempDir(), "source.bin")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path, data
}

// serveOwnedHandlesBeginUpload serves the upload of remotePath, of size bytes, through /owned-handles-upload, which the
// test routes.
func serveOwnedHandlesBeginUpload(server *MockAPIServer, remotePath string, size int64) {
	server.MockFiles[remotePath] = mockFile{File: files_sdk.File{Size: size}}
	expires := time.Now().Add(time.Hour).Format(time.RFC3339)
	server.MockRoute("/api/rest/v1/file_actions/begin_upload/"+remotePath, func(c *gin.Context, model interface{}) bool {
		params := model.(files_sdk.FileBeginUploadParams)
		part := max(params.Part, 1)
		c.JSON(http.StatusOK, files_sdk.FileUploadPartCollection{{
			HttpMethod:    "POST",
			Path:          remotePath,
			Ref:           "owned-handles-ref",
			UploadUri:     fmt.Sprintf("%s/owned-handles-upload?part_number=%d", server.Server.URL, part),
			ParallelParts: lib.Bool(true),
			Expires:       expires,
			PartNumber:    part,
		}})
		return true
	})
}

func (m *MockUploader) UploadWithResume(...UploadOption) (UploadResumable, error) {
	return UploadResumable{}, m.uploadError
}

type recordingUploader struct {
	MockUploader
	mu       sync.Mutex
	uploadIO uploadIO
}

func (r *recordingUploader) UploadWithResume(opts ...UploadOption) (UploadResumable, error) {
	io := uploadIO{
		Manager:         uploadManager.Default().FilePartsManager,
		passedInContext: context.Background(),
	}
	for _, opt := range opts {
		var err error
		io, err = opt(io)
		if err != nil {
			return UploadResumable{}, err
		}
	}
	r.mu.Lock()
	r.uploadIO = io
	r.mu.Unlock()
	return UploadResumable{}, r.uploadError
}

func (r *recordingUploader) recordedUploadIO() uploadIO {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.uploadIO
}

func (m *MockUploader) Find(files_sdk.FileFindParams, ...files_sdk.RequestResponseOption) (files_sdk.File, error) {
	return m.File, m.findError
}

// A part storage refuses because its URL has expired is sent again, with the same bytes, to a new URL begin_upload gives
// for the same part of the same upload, unless begin_upload, first or in that renewal, says parts may not be sent again:
// the part then fails with storage's refusal. Any other refusal fails the part without a new URL.
func TestUploadPartIsSentAgainOnlyWhenStorageSaysItsURLExpired(t *testing.T) {
	type upload struct {
		refusal                       transferRefusal
		retryParts, renewedRetryParts *bool
	}
	uploads := []upload{
		{refusal: transferRefusal{"access denied", "application/xml", `<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`, http.StatusForbidden}},
		{refusal: transferRefusal{"signature mismatch", "application/xml", `<Error><Code>SignatureDoesNotMatch</Code><Message>The request signature we calculated does not match the signature you provided.</Message></Error>`, http.StatusForbidden}},
		{refusal: transferRefusal{"structured error", "application/json", `{"type":"not-authorized/insufficient-permission-for-params","error":"Request has expired"}`, http.StatusForbidden}},
		{refusal: expiredURLRefusals[0], retryParts: lib.Bool(false), renewedRetryParts: lib.Bool(false)},
		{refusal: expiredURLRefusals[0], retryParts: lib.Bool(true), renewedRetryParts: lib.Bool(false)},
	}
	for _, refusal := range expiredURLRefusals {
		uploads = append(uploads, upload{refusal: refusal})
	}
	data := []byte("0123456789")
	for _, engine := range []string{"v1", "v2"} {
		for _, test := range uploads {
			name := test.refusal.name
			if test.renewedRetryParts != nil {
				name += fmt.Sprintf(" with retry_parts %v then %v", *test.retryParts, *test.renewedRetryParts)
			}
			t.Run(engine+"/"+name, func(t *testing.T) {
				server := (&MockAPIServer{T: t}).Do()
				defer server.Shutdown()
				server.MockFiles["file.bak"] = mockFile{File: files_sdk.File{Size: int64(len(data))}}
				var mu sync.Mutex
				var begins []files_sdk.FileBeginUploadParams
				var sent [][]byte
				server.MockRoute("/api/rest/v1/file_actions/begin_upload/file.bak", func(c *gin.Context, model interface{}) bool {
					params, ok := model.(files_sdk.FileBeginUploadParams)
					if !ok {
						return false
					}
					mu.Lock()
					begins = append(begins, params)
					retryParts := test.retryParts
					if len(begins) > 1 {
						retryParts = test.renewedRetryParts
					}
					mu.Unlock()
					c.JSON(http.StatusOK, files_sdk.FileUploadPartCollection{{
						HttpMethod:    "POST",
						Path:          "file.bak",
						Ref:           "put-1",
						UploadUri:     server.Server.URL + "/upload/file.bak?part_number=1",
						ParallelParts: lib.Bool(true),
						RetryParts:    retryParts,
						Expires:       time.Now().Add(time.Hour).Format(time.RFC3339),
						PartNumber:    1,
					}})
					return true
				})
				server.MockRoute("/upload/file.bak", func(c *gin.Context, _ interface{}) bool {
					body, err := io.ReadAll(c.Request.Body)
					if err != nil {
						t.Errorf("reading the part: %v", err)
					}
					mu.Lock()
					sent = append(sent, body)
					first := len(sent) == 1
					mu.Unlock()
					if first {
						c.Data(test.refusal.status, test.refusal.contentType, []byte(test.refusal.body))
						return true
					}
					c.Header("Etag", "etag")
					c.Status(http.StatusOK)
					return true
				})
				options := []UploadOption{
					UploadWithSize(int64(len(data))),
					UploadWithReaderAt(bytes.NewReader(data)),
					UploadWithDestinationPath("file.bak"),
					UploadWithManager(lib.NewConstrainedWorkGroup(1)),
				}
				if engine == "v2" {
					options = append(options, UploadWithV2())
				}

				_, err := server.Client().UploadWithResume(options...)

				mu.Lock()
				defer mu.Unlock()
				if !slices.Contains(expiredURLRefusals, test.refusal) || test.renewedRetryParts != nil {
					require.Error(t, err)
					require.Equal(t, [][]byte{data}, sent)
					if test.renewedRetryParts != nil {
						// Storage's refusal, whether or not the part's URL was renewed before it could be sent again.
						require.True(t, files_sdk.IsExpired(err), "%v", err)
						require.ErrorContains(t, err, "Request has expired")
					}
					wantBegins := 1
					if test.retryParts != nil && *test.retryParts {
						wantBegins = 2
					}
					require.Len(t, begins, wantBegins)
					return
				}
				require.NoError(t, err)
				require.Equal(t, [][]byte{data, data}, sent)
				require.Len(t, begins, 2)
				require.Equal(t, "put-1", begins[1].Ref)
				require.Equal(t, int64(1), begins[1].Part)
			})
		}
	}
}

func uploadWithS3PartError(t *testing.T, code string, status int, readerOpt UploadOption) (UploadResumable, error, int) {
	t.Helper()

	server := (&MockAPIServer{T: t}).Do()
	t.Cleanup(server.Shutdown)

	attempts := 0
	server.MockRoute("/upload/file.bak", func(c *gin.Context, _ interface{}) bool {
		attempts++
		c.Data(
			status,
			"application/xml",
			[]byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>provider message</Message></Error>`, code)),
		)
		return true
	})

	client := server.Client()
	u, err := client.UploadWithResume(
		UploadWithSize(1024),
		readerOpt,
		UploadWithDestinationPath("file.bak"),
		UploadWithManager(lib.NewConstrainedWorkGroup(1)),
	)

	return u, err, attempts
}

func TestUploadRetryLogError(t *testing.T) {
	rawMessage := "Your socket connection to the server was not read from or written to within the timeout period.\nIdle connections will be closed."
	logError := uploadRetryLogError(lib.S3Error{Code: "RequestTimeout", Message: rawMessage})

	require.Equal(t, "Upload to backend storage timed out.", logError)
	require.NotContains(t, logError, "RequestTimeout")
	require.NotContains(t, logError, "Your socket connection")
	require.NotContains(t, logError, "Idle connections")

	logError = uploadRetryLogError(errors.New("first line\nsecond line"))
	require.Equal(t, "first line second line", logError)

	logError = uploadRetryLogError(&url.Error{Op: "Put", URL: "https://agent.example/uploads?jwt=secret", Err: errors.New("connection refused")})
	require.Equal(t, "connection refused", logError)
}

func (m *MockUploader) CreateFolder(files_sdk.FolderCreateParams, ...files_sdk.RequestResponseOption) (files_sdk.File, error) {
	return files_sdk.File{}, nil
}

func TestUploaderAdaptiveConcurrencyUseSDKDefaultCapsKeepsJobPartManagerForFallback(t *testing.T) {
	cases := []struct {
		name                       string
		params                     UploaderParams
		wantUploadV2               bool
		wantSDKDefaultV2Caps       bool
		wantSharedAdaptiveProvider bool
	}{
		{
			name: "explicit manager without adaptive concurrency stays v1",
			params: UploaderParams{
				Manager: uploadManager.Build(7, 1),
			},
			wantUploadV2: false,
		},
		{
			name: "nil manager uses sdk default caps",
			params: UploaderParams{
				AdaptiveConcurrency: true,
			},
			wantUploadV2:               true,
			wantSDKDefaultV2Caps:       true,
			wantSharedAdaptiveProvider: true,
		},
		{
			name: "manager used for scheduling only",
			params: UploaderParams{
				AdaptiveConcurrency:                  true,
				AdaptiveConcurrencyUseSDKDefaultCaps: true,
				Manager:                              uploadManager.Build(100, 1),
			},
			wantUploadV2:               true,
			wantSDKDefaultV2Caps:       true,
			wantSharedAdaptiveProvider: true,
		},
		{
			name: "explicit manager cap uses isolated adaptive manager",
			params: UploaderParams{
				AdaptiveConcurrency: true,
				Manager:             uploadManager.Build(7, 1),
			},
			wantUploadV2:         true,
			wantSDKDefaultV2Caps: false,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "upload.bin")
			require.NoError(t, os.WriteFile(path, []byte("payload"), 0600))
			job := (&Job{
				Params: tt.params,
				Config: files_sdk.Config{}.Init(),
				Logger: lib.NullLogger{},
			}).Init()
			job.SetManager(tt.params.Manager)
			job.Ignore, _ = ignore.New()
			job.Type = directory.File
			uploader := &recordingUploader{}
			uploadStatus := &UploadStatus{
				Mutex:      &sync.RWMutex{},
				Uploader:   uploader,
				job:        job,
				localPath:  path,
				remotePath: "upload.bin",
				status:     status.Indexed,
				file: files_sdk.File{
					Path: "upload.bin",
					Size: 7,
				},
			}
			job.Add(uploadStatus)
			onComplete := make(chan *UploadStatus, 1)

			ctx := context.Background()
			require.True(t, job.fileAdmissionManager().WaitWithContext(ctx))
			enqueueUpload(ctx, job, uploadStatus, onComplete)
			<-onComplete

			recorded := uploader.recordedUploadIO()
			assert.Equal(t, tt.wantUploadV2, recorded.uploadV2)
			assert.True(t, recorded.managerSet)
			assert.Equal(t, tt.wantSDKDefaultV2Caps, recorded.uploadV2UseSDKDefaultCaps)
			if tt.wantSharedAdaptiveProvider {
				assert.NotNil(t, recorded.uploadV2ManagerProvider)
			} else {
				assert.Nil(t, recorded.uploadV2ManagerProvider)
			}
			maxer, ok := recorded.Manager.(interface{ Max() int })
			require.True(t, ok)
			assert.Equal(t, job.FilePartsManager.Max(), maxer.Max())
		})
	}
}

func TestUploaderJobUnderAnExplicitCapSharesBackoffAcrossItsFilesOnly(t *testing.T) {
	for _, tt := range []struct {
		name  string
		share bool
		// wantHeld is how many of the first job's parts are sent at once after its first 16 fail.
		wantHeld int
	}{
		// The failures lower the target the job's files share, from the cap, where the aggressive
		// startup starts it, to the Amazon S3 minimum, although each file has one part.
		{name: "shared", share: true, wantHeld: AdaptiveTransferS3MinTarget},
		// Each file learns alone, from its one part, so only the cap limits them.
		{name: "isolated", share: false, wantHeld: 16},
	} {
		t.Run(tt.name, func(t *testing.T) {
			storage := &heldS3Parts{failing: "first", failures: 16, held: map[string]int{}, release: make(chan struct{})}
			server := httptest.NewServer(storage)
			t.Cleanup(server.Close)
			t.Cleanup(storage.releaseAll)
			client := &Client{Config: files_sdk.Config{}.Init()}
			serverURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			client.Config.Logger = lib.NullLogger{}
			client.Config = client.Config.SetCustomClient(&http.Client{Transport: &CustomTransport{URL: serverURL}})
			client.Config.Client.RetryMax = 0
			// Enough files that the cap, not the number of files in progress, limits parts.
			caller := uploadManager.New(64, 16, 1)
			start := func(folder string, files int) *Job {
				local := t.TempDir()
				for i := range files {
					// Files of one part each, all of different sizes.
					require.NoError(t, os.WriteFile(filepath.Join(local, fmt.Sprintf("%02d.bin", i)), bytes.Repeat([]byte("x"), i+1), 0600))
				}
				job := client.Uploader(UploaderParams{
					LocalPath:                           local + string(os.PathSeparator),
					RemotePath:                          folder,
					Manager:                             caller,
					AdaptiveConcurrency:                 true,
					AdaptiveConcurrencyShareJobLearning: tt.share,
					AdaptiveUploadStartup:               UploadStartupAggressive,
				})
				job.Start()
				return job
			}

			first := start("first", 40)
			storage.requireHeld(t, "first", tt.wantHeld)
			var second *Job
			if tt.share {
				// Another job under the same Manager starts at the cap, not at what the first job
				// learned, and the Manager still limits both jobs' parts to 16 together.
				second = start("second", 16)
				storage.requireHeld(t, "second", 16-tt.wantHeld)
				assert.Equal(t, tt.wantHeld, storage.Held("first"))
			}
			storage.releaseAll()

			first.Wait()
			assert.Equal(t, 16, first.Count(status.Errored))
			assert.Equal(t, 24, first.Count(status.Complete))
			if second != nil {
				second.Wait()
				assert.Equal(t, 16, second.Count(status.Complete))
			}
		})
	}
}

// heldS3Parts is a Files.com API and Amazon S3 bucket for uploads of one part: it
// refuses the first failures part uploads to the failing remote folder with 503
// and holds every other part upload until releaseAll.
type heldS3Parts struct {
	mu         sync.Mutex
	failing    string
	failures   int
	held       map[string]int
	release    chan struct{}
	releaseOne sync.Once
}

func (s *heldS3Parts) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const beginUpload, files, bucket = "/api/rest/v1/file_actions/begin_upload/", "/api/rest/v1/files/", "/bucket/"
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(path, beginUpload):
		remote := strings.TrimPrefix(path, beginUpload)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(files_sdk.FileUploadPartCollection{{
			HttpMethod:    http.MethodPut,
			Path:          remote,
			Ref:           "ref-" + remote,
			UploadUri:     "https://s3.amazonaws.com" + bucket + remote + "?partNumber=1",
			ParallelParts: lib.Bool(true),
			Expires:       time.Now().Add(time.Hour).Format(time.RFC3339),
			PartNumber:    1,
		}})
	case r.Method == http.MethodPut && strings.HasPrefix(path, bucket):
		_, _ = io.Copy(io.Discard, r.Body)
		folder, _, _ := strings.Cut(strings.TrimPrefix(path, bucket), "/")
		s.mu.Lock()
		if folder == s.failing && s.failures > 0 {
			s.failures--
			s.mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		s.held[folder]++
		s.mu.Unlock()
		select {
		case <-s.release:
		case <-r.Context().Done():
		}
		w.Header().Set("Etag", `"etag"`)
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && strings.HasPrefix(path, files):
		remote := strings.TrimPrefix(path, files)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(files_sdk.File{Path: remote, DisplayName: filepath.Base(remote), Type: "file"})
	default:
		http.NotFound(w, r)
	}
}

// Held is how many part uploads to folder have been held so far.
func (s *heldS3Parts) Held(folder string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held[folder]
}

// requireHeld waits for want part uploads to folder to be held, and then a little
// longer, in which no more may arrive.
func (s *heldS3Parts) requireHeld(t *testing.T, folder string, want int) {
	t.Helper()
	require.Eventually(t, func() bool { return s.Held(folder) >= want }, 10*time.Second, 5*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, want, s.Held(folder))
}

func (s *heldS3Parts) releaseAll() {
	s.releaseOne.Do(func() { close(s.release) })
}

func Test_excludeFile(t *testing.T) {
	var progressReportError error

	init := func() (*UploadStatus, fstest.MapFS, *Job) {
		job := (&Job{Logger: files_sdk.Config{}.Init().Logger}).Init()
		job.Ignore, _ = ignore.New()
		job.Params = UploaderParams{}
		uploadStatus := &UploadStatus{job: job, Mutex: &sync.RWMutex{}, file: files_sdk.File{Path: "test"}, remotePath: "test"}
		uploadStatus.Job().Add(uploadStatus)
		uploader := &MockUploader{}
		uploadStatus.Uploader = uploader
		uploadStatus.job.EventsReporter = CreateReporter(func(s JobFile) {
			progressReportError = s.Err
		})

		mockFs := make(fstest.MapFS)
		job.RemoteFs = mockFs
		return uploadStatus, mockFs, job
	}
	assert := assert.New(t)
	uploadStatus, mockFs, job := init()

	t.Run("sync not enabled and sizes do match", func(t *testing.T) {
		mockFs["test"] = &fstest.MapFile{
			Sys: files_sdk.File{Size: 10},
		}
		uploadStatus.file.Size = 10
		uploadStatus.Sync = false
		assert.False(excludeFile(uploadStatus, false))
	})

	t.Run("when sizes don't match", func(t *testing.T) {
		uploadStatus.Sync = true
		mockFs["test"] = &fstest.MapFile{
			Sys: files_sdk.File{Size: 9},
		}
		uploadStatus.file.Size = 10
		assert.False(excludeFile(uploadStatus, false))
		assert.Equal(nil, progressReportError)
	})

	t.Run("when sizes do match", func(t *testing.T) {
		mockFs["test"] = &fstest.MapFile{
			Sys: files_sdk.File{Size: 10},
		}
		uploadStatus.file.Size = 10
		assert.True(excludeFile(uploadStatus, false))
		assert.True(ToStatusFile(uploadStatus).SourceAtDestination)
	})

	t.Run("There is no server version", func(t *testing.T) {
		delete(mockFs, "test")
		assert.False(excludeFile(uploadStatus, false))
	})

	t.Run("when sizes do match on a deeply nested path", func(t *testing.T) {
		oldUploadStatus := *uploadStatus
		uploadStatus = &UploadStatus{job: job, Mutex: &sync.RWMutex{}, file: files_sdk.File{Path: "test/path/test"}, remotePath: "test/path/test"}
		uploadStatus.Sync = true
		mockFs["test/path/test"] = &fstest.MapFile{
			Sys: files_sdk.File{Size: 10},
		}
		mockFs["test/path"] = &fstest.MapFile{
			Sys:  files_sdk.File{Size: 10},
			Mode: fs.ModeDir,
		}
		uploadStatus.file.Size = 10
		assert.True(excludeFile(uploadStatus, false))
		uploadStatus = &oldUploadStatus
	})

	t.Run("when transfer is a single file", func(t *testing.T) {
		uploadStatus.job.Type = directory.File
		uploadStatus.Sync = true
		mockFs["test"] = &fstest.MapFile{
			Sys: files_sdk.File{Size: 10},
		}
		uploadStatus.file.Size = 10
		assert.True(excludeFile(uploadStatus, false))
		uploadStatus.job.Type = directory.Dir
		uploadStatus.Sync = false
	})

	t.Run("case insensitive", func(t *testing.T) {
		uploadStatus.job.Type = directory.Dir
		uploadStatus.Sync = true
		mockFs["Test"] = &fstest.MapFile{
			Sys: files_sdk.File{Size: 10},
		}
		uploadStatus.file.Size = 10
		assert.True(excludeFile(uploadStatus, false))
		uploadStatus.Sync = false
	})

	t.Run("Ignore files", func(t *testing.T) {
		require.NoError(t, job.setFilters([]string{"*.css"}, nil))
		uploadStatus.filterPath = "main.css"
		assert.True(excludeFile(uploadStatus, false))

		uploadStatus.filterPath = "main.php"
		assert.False(excludeFile(uploadStatus, false))

		require.NoError(t, job.setFilters([]string{"*.css", "*.php"}, nil))
		uploadStatus.filterPath = "main.css"
		assert.True(excludeFile(uploadStatus, false))

		// Patterns are relative to the folder being uploaded, not to the local path.
		require.NoError(t, job.setFilters([]string{"/secrets/"}, nil))
		uploadStatus.localPath = filepath.Join("site", "secrets", "a.key")
		uploadStatus.filterPath = "secrets/a.key"
		assert.True(excludeFile(uploadStatus, false))

		uploadStatus.filterPath = "S\u00e9crets/a.key"
		assert.True(excludeFile(uploadStatus, false))
	})

	t.Run("FeatureFlag incremental-updates", func(t *testing.T) {
		type Args struct {
			destinationMtime *time.Time
			sourceMtime      time.Time
			sync             bool
		}
		t.Run("when sizes do not match", func(t *testing.T) {
			test := func(t *testing.T, args Args) bool {
				uploadStatus, mockFs, _ := init()
				mockFs["test"] = &fstest.MapFile{
					Sys: files_sdk.File{Size: 11, Mtime: args.destinationMtime},
				}
				uploadStatus.Sync = true
				uploadStatus.file.Size = 10
				uploadStatus.file.Mtime = &args.sourceMtime
				skip := excludeFile(uploadStatus, true)
				if args.destinationMtime != nil {
					diff := args.destinationMtime.Sub(args.sourceMtime)
					diff = time.Duration(math.Abs(float64(diff))).Truncate(time.Millisecond)
					t.Logf("%v - destinationMtime: %v, sourceMtime: %v, diff: %v, sync: %v", t.Name(), args.destinationMtime.Format(time.RFC3339), args.sourceMtime.Format(time.RFC3339), diff, !skip)
				}
				assert.Equal(args.sync, !skip, "should it sync")
				assert.False(ToStatusFile(uploadStatus).SourceAtDestination, "a file whose size differs is not at the destination")
				return skip
			}

			t.Run("when destination Mtime is older than source time it should sync", func(t *testing.T) {
				test(
					t,
					Args{
						destinationMtime: lib.Time(time.Now().Add(-time.Hour * 48)),
						sourceMtime:      time.Now().Add(-time.Hour * 24),
						sync:             true,
					},
				)
			})

			t.Run("when destination Mtime is the within the same minute as source Mtime it should not sync", func(t *testing.T) {
				test(
					t,
					Args{
						destinationMtime: lib.Time(
							time.Date(2021, 8, 15, 14, 30, 45, 100, time.Local),
						),
						sourceMtime: time.Date(2021, 8, 15, 14, 30, 00, 100, time.Local),
						sync:        false,
					},
				)
			})

			t.Run("when destination Mtime is the just outside the same minute as source Mtime it should not sync", func(t *testing.T) {
				test(
					t,
					Args{
						destinationMtime: lib.Time(
							time.Date(2021, 8, 15, 14, 30, 45, 100, time.Local),
						),
						sourceMtime: time.Date(2021, 8, 15, 14, 31, 45, 100, time.Local),
						sync:        true,
					},
				)
			})

			t.Run("when destination Mtime is the same source Mtime it should not sync", func(t *testing.T) {
				mtime := time.Now().Add(-time.Hour * 24)
				test(
					t,
					Args{
						destinationMtime: &mtime,
						sourceMtime:      mtime,
						sync:             false,
					},
				)
			})

			t.Run("when destination Mtime is the same source Mtime but in different time zones it should not sync", func(t *testing.T) {
				test(
					t,
					Args{
						destinationMtime: lib.Time(time.Date(2021, 8, 15, 14, 31, 45, 100, time.Local).UTC()),
						sourceMtime:      time.Date(2021, 8, 15, 14, 31, 45, 100, time.Local),
						sync:             false,
					},
				)
			})

			t.Run("when destination Mtime is newer than source Mtime it should not sync", func(t *testing.T) {
				test(
					t,
					Args{
						destinationMtime: lib.Time(time.Date(2021, 8, 16, 14, 31, 45, 100, time.Local)),
						sourceMtime:      time.Date(2021, 8, 15, 14, 31, 45, 100, time.Local),
						sync:             false,
					},
				)
			})

			t.Run("when destination Mtime is nil", func(t *testing.T) {
				test(
					t,
					Args{
						destinationMtime: nil,
						sourceMtime:      time.Now().Add(-time.Hour * 24),
						sync:             true,
					},
				)
			})

			t.Run("when destination Mtime is zero", func(t *testing.T) {
				test(
					t,
					Args{
						destinationMtime: &time.Time{},
						sourceMtime:      time.Now().Add(-time.Hour * 24),
						sync:             true,
					},
				)
			})
		})
	})

	t.Run("No overwrite file exists", func(t *testing.T) {
		uploadStatus, mockFs, _ := init()
		mockFs["test"] = &fstest.MapFile{
			Sys: files_sdk.File{},
		}
		uploadStatus.NoOverwrite = true
		assert.True(excludeFile(uploadStatus, false))
		assert.Equal(status.FileExists, uploadStatus.Status())
	})

	t.Run("No overwrite file does not exists", func(t *testing.T) {
		uploadStatus, _, _ := init()
		uploadStatus.NoOverwrite = true
		uploadStatus.status = status.Queued
		assert.False(excludeFile(uploadStatus, false))
		assert.Equal(status.Queued, uploadStatus.Status())
	})
}

// Directory sources follow rsync semantics: "source/", "source/." and "."
// upload the contents of source into the destination, while "source" uploads
// the source directory itself under the destination.
func TestUploaderDirectorySourceSemantics(t *testing.T) {
	createSource := func(t *testing.T) string {
		t.Helper()
		source := filepath.Join(t.TempDir(), "source")
		require.NoError(t, os.MkdirAll(filepath.Join(source, "nested"), 0755))
		require.NoError(t, os.MkdirAll(filepath.Join(source, "empty"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(source, "a.txt"), []byte("a"), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(source, "nested", "b.txt"), []byte("b"), 0644))
		return source
	}
	uploadedRemotePaths := func(t *testing.T, localPath string) []string {
		t.Helper()
		server := (&MockAPIServer{T: t}).Do()
		t.Cleanup(server.Shutdown)

		job := server.Client().Uploader(UploaderParams{LocalPath: localPath, RemotePath: "dest", Manager: uploadManager.Sync()})
		job.Start()
		job.Wait()

		var remotePaths []string
		for _, uploadStatus := range job.Statuses {
			assert.NoError(t, uploadStatus.Err(), uploadStatus.RemotePath())
			remotePaths = append(remotePaths, uploadStatus.RemotePath())
		}
		return remotePaths
	}
	contentsOnly := []string{"dest/a.txt", "dest/empty", "dest/nested", "dest/nested/b.txt"}
	includingSource := []string{"dest/source", "dest/source/a.txt", "dest/source/empty", "dest/source/nested", "dest/source/nested/b.txt"}

	t.Run("absolute source with trailing separator uploads only its contents", func(t *testing.T) {
		assert.ElementsMatch(t, contentsOnly, uploadedRemotePaths(t, createSource(t)+string(os.PathSeparator)))
	})

	t.Run("dot source with trailing separator uploads only its contents", func(t *testing.T) {
		t.Chdir(createSource(t))
		assert.ElementsMatch(t, contentsOnly, uploadedRemotePaths(t, "."+string(os.PathSeparator)))
	})

	t.Run("absolute source with final dot component uploads only its contents", func(t *testing.T) {
		assert.ElementsMatch(t, contentsOnly, uploadedRemotePaths(t, createSource(t)+string(os.PathSeparator)+"."))
	})

	t.Run("bare dot source uploads only its contents", func(t *testing.T) {
		t.Chdir(createSource(t))
		assert.ElementsMatch(t, contentsOnly, uploadedRemotePaths(t, "."))
	})

	t.Run("source without trailing separator uploads the source directory itself", func(t *testing.T) {
		assert.ElementsMatch(t, includingSource, uploadedRemotePaths(t, createSource(t)))
	})
}

func TestLocalPathSelectsContents(t *testing.T) {
	separator := string(os.PathSeparator)
	testCases := []struct {
		path     string
		expected bool
	}{
		{"", false},
		{".", true},
		{"." + separator, true},
		{"source" + separator, true},
		{"source" + separator + ".", true},
		{"~" + separator, true},
		{"~" + separator + ".", true},
		{"source", false},
		{"~", false},
		{"..", false},
		{"source" + separator + "..", false},
		{"source.", false},
		{".hidden", false},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("%q", tc.path), func(t *testing.T) {
			assert.Equal(t, tc.expected, localPathSelectsContents(tc.path))
		})
	}
}

// Callers that select files with LocalPaths leave LocalPath empty; the empty
// path is not a source selector and must not be treated as a directory source.
func TestUploaderLocalPathsWithoutLocalPath(t *testing.T) {
	server := (&MockAPIServer{T: t}).Do()
	t.Cleanup(server.Shutdown)
	server.MockFiles["dest"] = mockFile{File: files_sdk.File{Type: "directory"}}
	localPath := filepath.Join(t.TempDir(), "a.txt")
	require.NoError(t, os.WriteFile(localPath, []byte("a"), 0644))

	job := server.Client().Uploader(UploaderParams{LocalPaths: []string{localPath}, RemotePath: "dest/"})
	job.Start()
	job.Wait()

	require.Len(t, job.Statuses, 1)
	assert.NoError(t, job.Statuses[0].Err())
	assert.Equal(t, "dest/a.txt", job.Statuses[0].RemotePath())
}

func TestUploader(t *testing.T) {
	mutex := &sync.Mutex{}
	t.Run("uploader", func(t *testing.T) {
		sourceFs := lib.ReadWriteFs(lib.LocalFileSystem{})
		destinationFs := &FS{Context: context.Background()}
		for _, tt := range lib.PathSpec(t, sourceFs.PathSeparator(), destinationFs.PathSeparator()) {
			t.Run(tt.Name, func(t *testing.T) {
				client := remoteFSSimulatorClient(t)
				config := client.Config
				destinationFs = (&FS{Context: context.Background()}).Init(config, true)
				lib.BuildPathSpecTest(t, mutex, tt, sourceFs, destinationFs, func(args lib.PathSpecArgs) lib.Cmd {
					return &CmdRunner{
						run: func() *Job {
							return client.Uploader(UploaderParams{LocalPath: args.Src, RemotePath: args.Dest, config: config, PreserveTimes: args.PreserveTimes})
						},
						args: []string{args.Src, args.Dest, "--times", fmt.Sprintf("%v", args.PreserveTimes)},
					}
				})
			})
		}
	})
}

type ReaderWithOutLen struct {
	buffer *bytes.Buffer
}

func (r ReaderWithOutLen) Read(p []byte) (n int, err error) {
	return r.buffer.Read(p)
}

type ReaderAtWithOutLen struct {
	buffer *bytes.Buffer
}

func (r ReaderAtWithOutLen) ReadAt(p []byte, off int64) (n int, err error) {
	return bytes.NewReader(r.buffer.Bytes()).ReadAt(p, off)
}

func TestUploadReader(t *testing.T) {
	t.Run("reader with nil size", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		server.MockFiles["reader-no-size.txt"] = mockFile{File: files_sdk.File{Size: 5}}
		client := server.Client()
		u, err := client.UploadWithResume(
			func(io uploadIO) (uploadIO, error) {
				io.PartSizes = []int64{2, 4, 8, 16, 32}
				return io, nil
			},
			UploadWithReader(ReaderWithOutLen{buffer: bytes.NewBufferString("Hello")}),
			UploadWithDestinationPath("reader-no-size.txt"),
			UploadWithManager(lib.NewConstrainedWorkGroup(2)),
		)

		require.NoError(t, err)

		assert.ElementsMatch(t, []string{"/upload/reader-no-size.txt?part_number=1", "/upload/reader-no-size.txt?part_number=2"}, server.TrackRequest["/upload/*path"])
		assert.Equal(t, "reader-no-size.txt", u.File.Path)
		assert.Equal(t, int64(5), u.Size)
		assert.Equal(t, int64(5), u.BytesWritten)
		assert.Len(t, u.Parts, 0, "individual parts are not retryable with nil size")
		assert.Equal(t, "reader-no-size.txt", u.FileUploadPart.Path)
	})

	t.Run("reader returning data with EOF", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		server.MockFiles["reader-data-and-eof.txt"] = mockFile{File: files_sdk.File{Size: 7}}
		client := server.Client()
		u, err := client.UploadWithResume(
			UploadWithReader(&dataAndEOFReader{data: []byte("payload")}),
			UploadWithSize(7),
			UploadWithDestinationPath("reader-data-and-eof.txt"),
			UploadWithManager(lib.NewConstrainedWorkGroup(1)),
		)

		require.NoError(t, err)
		assert.Equal(t, int64(7), u.BytesWritten)
	})

	t.Run("reader with size present", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		server.MockFiles["reader-size.txt"] = mockFile{File: files_sdk.File{Size: 10}}
		client := server.Client()
		u, err := client.UploadWithResume(
			func(io uploadIO) (uploadIO, error) {
				io.PartSizes = []int64{2, 4, 8, 16, 32}
				return io, nil
			},
			UploadWithReader(bytes.NewBufferString("0123456789")),
			UploadWithDestinationPath("reader-size.txt"),
			UploadWithManager(lib.NewConstrainedWorkGroup(2)),
		)

		require.NoError(t, err)

		assert.ElementsMatch(t, []string{"/upload/reader-size.txt?part_number=1", "/upload/reader-size.txt?part_number=2", "/upload/reader-size.txt?part_number=3"}, server.TrackRequest["/upload/*path"])
		assert.Equal(t, "reader-size.txt", u.File.Path)
		assert.Equal(t, int64(10), u.Size)
		assert.Equal(t, int64(10), u.BytesWritten)
		assert.Len(t, u.Parts, 0, "individual parts are not retryable with nil size")
		assert.Equal(t, "reader-size.txt", u.FileUploadPart.Path)
	})

	t.Run("io.ReaderAt and no size", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		server.MockFiles["reader-at_no-size.txt"] = mockFile{File: files_sdk.File{Size: 10}}
		client := server.Client()
		u, err := client.UploadWithResume(
			func(io uploadIO) (uploadIO, error) {
				io.PartSizes = []int64{2, 4, 8, 16, 32}
				return io, nil
			},
			UploadWithReaderAt(ReaderAtWithOutLen{buffer: bytes.NewBufferString("0123456789")}),
			UploadWithDestinationPath("reader-at_no-size.txt"),
			UploadWithManager(lib.NewConstrainedWorkGroup(2)),
		)

		require.NoError(t, err)

		assert.ElementsMatch(t, []string{"/upload/reader-at_no-size.txt?part_number=1", "/upload/reader-at_no-size.txt?part_number=2", "/upload/reader-at_no-size.txt?part_number=3"}, server.TrackRequest["/upload/*path"])
		assert.Equal(t, "reader-at_no-size.txt", u.File.Path)
		assert.Equal(t, int64(10), u.Size)
		assert.Len(t, u.Parts, 0, "individual parts are not retryable with nil size")
		assert.Equal(t, "reader-at_no-size.txt", u.FileUploadPart.Path)
	})

	t.Run("io.ReaderAt and size", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		server.MockFiles["reader-at-size.txt"] = mockFile{File: files_sdk.File{Size: 10}}
		client := server.Client()
		u, err := client.UploadWithResume(
			func(io uploadIO) (uploadIO, error) {
				io.PartSizes = []int64{2, 4, 8, 16, 32}
				return io, nil
			},
			UploadWithReaderAt(bytes.NewReader(bytes.NewBufferString("0123456789").Bytes())),
			UploadWithDestinationPath("reader-at-size.txt"),
			UploadWithSize(10),
			UploadWithManager(lib.NewConstrainedWorkGroup(2)),
		)

		require.NoError(t, err)

		assert.ElementsMatch(t, []string{"/upload/reader-at-size.txt?part_number=1", "/upload/reader-at-size.txt?part_number=2", "/upload/reader-at-size.txt?part_number=3"}, server.TrackRequest["/upload/*path"])
		assert.Equal(t, "reader-at-size.txt", u.File.Path)
		assert.Equal(t, int64(10), u.Size)
		assert.Len(t, u.Parts, 3, "individual parts are not retryable with nil size")
		assert.Equal(t, "reader-at-size.txt", u.FileUploadPart.Path)
	})

	// A Config that Init gives the SDK's own User-Agent, and one with a User-Agent of its own, send theirs on each part
	// upload exactly as they are, and no part upload carries the API key.
	for _, test := range []struct{ name, configured string }{
		{"the SDK's default user agent is sent on part uploads", ""},
		{"configured user agent is sent on part uploads", "Files.com custom client test"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := (&MockAPIServer{T: t}).Do()
			defer server.Shutdown()

			filename := "user-agent.txt"
			server.MockFiles[filename] = mockFile{File: files_sdk.File{Size: 10}}
			client := server.Client()
			client.Config.UserAgent = test.configured
			want := test.configured
			if want == "" {
				// Init fills in the SDK's default for a Config without a User-Agent of its own, as for any new Config: its
				// name and VERSION, then one comment naming the coarse operating system family and the Go runtime.
				client.Config = client.Config.Init()
				want = files_sdk.Config{}.Init().UserAgent
				require.True(t, strings.HasPrefix(want, files_sdk.UserAgent+" "+strings.TrimSpace(files_sdk.VERSION)+" (files-sdk-meta/1; os="), want)
				require.True(t, strings.HasSuffix(want, ")") && strings.Contains(want, "; runtime=go"), want)
				require.LessOrEqual(t, len(want), 190)
			}
			client.Config.APIKey = "secret-api-key"

			var mu sync.Mutex
			var userAgents []string
			var apiKeys []string
			server.MockRoute("/upload/"+filename, func(c *gin.Context, _ interface{}) bool {
				mu.Lock()
				defer mu.Unlock()
				userAgents = append(userAgents, c.Request.UserAgent())
				apiKeys = append(apiKeys, c.Request.Header.Get("X-FilesAPI-Key"))
				return false
			})

			_, err := client.UploadWithResume(
				func(io uploadIO) (uploadIO, error) {
					io.PartSizes = []int64{2, 4, 8, 16, 32}
					return io, nil
				},
				UploadWithReaderAt(bytes.NewReader(bytes.NewBufferString("0123456789").Bytes())),
				UploadWithDestinationPath(filename),
				UploadWithSize(10),
				UploadWithManager(lib.NewConstrainedWorkGroup(2)),
			)

			require.NoError(t, err)
			require.NotEmpty(t, userAgents)
			for _, userAgent := range userAgents {
				assert.Equal(t, want, userAgent)
			}
			for _, apiKey := range apiKeys {
				assert.Empty(t, apiKey, "raw upload requests must not receive API auth headers")
			}
		})
	}

	t.Run("zero-size upload part uses empty request body", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()

		filename := "zero-size.txt"
		server.MockFiles[filename] = mockFile{File: files_sdk.File{Size: 0}}
		client := server.Client()

		var contentLength int64
		var transferEncoding []string
		var uploadRequests int
		server.MockRoute("/upload/"+filename, func(c *gin.Context, _ interface{}) bool {
			uploadRequests++
			contentLength = c.Request.ContentLength
			transferEncoding = c.Request.TransferEncoding
			return false
		})

		u, err := client.UploadWithResume(
			UploadWithReaderAt(bytes.NewReader(nil)),
			UploadWithDestinationPath(filename),
			UploadWithSize(0),
			UploadWithManager(lib.NewConstrainedWorkGroup(1)),
		)

		require.NoError(t, err)
		require.Equal(t, 1, uploadRequests)
		assert.Equal(t, int64(0), contentLength)
		assert.Empty(t, transferEncoding)
		assert.Equal(t, filename, u.FileUploadPart.Path)
	})

	t.Run("zero-size upload part retries request timeout", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()

		filename := "zero-size-retry.txt"
		server.MockFiles[filename] = mockFile{File: files_sdk.File{Size: 0}}
		client := server.Client()

		var contentLength int64
		var transferEncoding []string
		var attempts int
		server.MockRoute("/upload/"+filename, func(c *gin.Context, _ interface{}) bool {
			attempts++
			contentLength = c.Request.ContentLength
			transferEncoding = c.Request.TransferEncoding
			if attempts == 1 {
				c.Data(
					http.StatusBadRequest,
					"application/xml",
					[]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>RequestTimeout</Code><Message>Your socket connection to the server was not read from or written to within the timeout period. Idle connections will be closed.</Message></Error>`),
				)
				return true
			}

			c.Header("Etag", "etag")
			c.Status(http.StatusOK)
			return true
		})

		u, err := client.UploadWithResume(
			UploadWithReaderAt(bytes.NewReader(nil)),
			UploadWithDestinationPath(filename),
			UploadWithSize(0),
			UploadWithManager(lib.NewConstrainedWorkGroup(1)),
		)

		require.NoError(t, err)
		require.Equal(t, 2, attempts)
		assert.Equal(t, int64(0), contentLength)
		assert.Empty(t, transferEncoding)
		assert.Equal(t, filename, u.FileUploadPart.Path)
	})

	t.Run("io.ReaderAt and size with resume", func(t *testing.T) {
		firstTry := func(t *testing.T, filename string) (context.Context, context.CancelFunc, *Client, *MockAPIServer, UploadResumable) {
			ctx, cancel := context.WithCancel(context.Background())
			server := (&MockAPIServer{T: t}).Do()
			client := server.Client()

			server.MockFiles[filename] = mockFile{File: files_sdk.File{Size: 10}}
			progressMutex := sync.Mutex{}
			bytesUploaded := []int64{0, 0}

			firstTry, err := client.UploadWithResume(
				func(io uploadIO) (uploadIO, error) {
					io.PartSizes = []int64{2, 4, 8, 16, 32}
					return io, nil
				},
				UploadWithReaderAt(bytes.NewReader(bytes.NewBufferString("0123456789").Bytes())),
				UploadWithDestinationPath(filename),
				UploadWithSize(10),
				UploadWithManager(lib.NewConstrainedWorkGroup(1)),
				UploadWithContext(ctx),
				UploadRewindAllProgressOnFailure(),
				UploadWithProgress(func(i int64) {
					progressMutex.Lock()
					defer progressMutex.Unlock()
					bytesUploaded[0] += i

					if bytesUploaded[0] > 5 {
						cancel()
					}
				}),
			)
			cancel()
			require.ErrorIs(t, err, context.Canceled)

			assert.Len(t, firstTry.Parts, 3)
			assert.Equal(t, int64(2), firstTry.Parts.SuccessfulBytes())
			assert.Equal(t, int64(0), bytesUploaded[0])
			assert.Equal(t, filename, firstTry.FileUploadPart.Path)
			server.CloseClientConnections()
			ctx, cancel = context.WithCancel(context.Background())
			// The last request might still be processing
			time.Sleep(10 * time.Millisecond)
			return ctx, func() {
					server.CloseClientConnections()
					cancel()
				}, client,
				server,
				firstTry
		}
		// Retry
		retry := func(ctx context.Context, u UploadResumable, client *Client) (UploadResumable, error) {
			return client.UploadWithResume(
				func(io uploadIO) (uploadIO, error) {
					io.PartSizes = []int64{2, 4, 8, 16, 32}
					return io, nil
				},
				UploadWithReaderAt(bytes.NewReader(bytes.NewBufferString("0123456789").Bytes())),
				UploadWithDestinationPath(u.FileUploadPart.Path),
				UploadWithSize(10),
				UploadWithManager(lib.NewConstrainedWorkGroup(2)),
				UploadWithContext(ctx),
				UploadWithResume(u),
			)
		}

		t.Run("native", func(t *testing.T) {
			ctx, cancel, client, server, resume := firstTry(t, "native-file")
			defer cancel()

			server.traceMutex.Lock()
			server.TrackRequest = make(map[string][]string)
			server.traceMutex.Unlock()
			var beginUploadRequests []files_sdk.FileBeginUploadParams

			server.MockRoute("/api/rest/v1/file_actions/begin_upload/native-file", func(ctx *gin.Context, model interface{}) bool {
				beginUploadRequests = append(beginUploadRequests, model.(files_sdk.FileBeginUploadParams))
				return false
			})

			u, err := retry(ctx, resume, client)
			require.NoError(t, err)

			assert.ElementsMatch(t, []string{"/api/rest/v1/file_actions/begin_upload/native-file", "/api/rest/v1/file_actions/begin_upload/native-file", "/api/rest/v1/file_actions/begin_upload/native-file"}, server.TrackRequest["/api/rest/v1/file_actions/begin_upload/*path"], "only requests part 3")
			assert.ElementsMatch(t, []string{"/upload/native-file?part_number=1", "/upload/native-file?part_number=2", "/upload/native-file?part_number=3"}, server.TrackRequest["/upload/*path"], "1 already succeed rest are uploaded")
			assert.Equal(t, "native-file", u.File.Path)
			assert.Equal(t, int64(10), u.Size)
			assert.Len(t, u.Parts, 3)
			assert.Equal(t, "native-file", u.FileUploadPart.Path)
		})

		t.Run("remote_mount", func(t *testing.T) {
			ctx, cancel, client, server, resume := firstTry(t, "remote_mount-file")
			defer cancel()

			resume.FileUploadPart.ParallelParts = lib.Bool(false)
			server.traceMutex.Lock()
			server.TrackRequest = make(map[string][]string)
			server.traceMutex.Unlock()
			expires := time.Now().Add(time.Hour).Format(time.RFC3339)
			uploadURLPartNumber := func(path string, part int64) string {
				return fmt.Sprintf("%v?part_number=%v&X-Files-Date=%v&X-Files-Expires=%v", lib.UrlJoinNoEscape("upload", path), part, expires, 180)
			}
			server.MockRoute("/api/rest/v1/file_actions/begin_upload/remote_mount-file", func(ctx *gin.Context, model interface{}) bool {
				file := model.(files_sdk.FileBeginUploadParams)
				if file.Part == 0 {
					file.Part = 1
				}
				path := strings.TrimPrefix(ctx.Param("path"), "/")

				uploadURI := lib.UrlJoinNoEscape(server.URL, uploadURLPartNumber(path, file.Part))
				ctx.JSON(http.StatusOK, files_sdk.FileUploadPartCollection{
					files_sdk.FileUploadPart{
						HttpMethod:    "POST",
						Path:          path,
						UploadUri:     uploadURI,
						ParallelParts: lib.Bool(false),
						Expires:       expires,
						PartNumber:    file.Part,
					},
				})
				return true
			})

			u, err := retry(ctx, resume, client)
			require.NoError(t, err)

			assert.ElementsMatch(t, []string{"/api/rest/v1/file_actions/begin_upload/remote_mount-file"}, server.TrackRequest["/api/rest/v1/file_actions/begin_upload/*path"], "upload is invalided because of ParallelParts")
			assert.ElementsMatch(t, []string{"/upload/remote_mount-file?part_number=2", "/" + uploadURLPartNumber("remote_mount-file", 3)}, server.TrackRequest["/upload/*path"], "all parts are uploaded")
			assert.Equal(t, "remote_mount-file", u.File.Path)
			assert.Equal(t, int64(10), u.Size)
			assert.Equal(t, int64(10), u.BytesWritten)
			assert.Len(t, u.Parts, 3)
			assert.Equal(t, int64(10), u.Parts.SuccessfulBytes())
			assert.Equal(t, "remote_mount-file", u.FileUploadPart.Path)
		})

		// Regression test: NewPart (used when deserializing checkpoint files) does not set
		// FileUploadPart fields (Path, Ref, PartNumber, etc.). Previously the repair loop
		// that propagates session info to non-successful parts was gated on ParallelParts=true,
		// so non-parallel uploads resumed from a checkpoint would call begin_upload with an
		// empty path and ref, breaking resume after process restart.
		t.Run("non-parallel resume from deserialized checkpoint", func(t *testing.T) {
			server := (&MockAPIServer{T: t}).Do()
			defer server.Shutdown()

			filename := "non-parallel-checkpoint.txt"
			server.MockFiles[filename] = mockFile{File: files_sdk.File{Size: 10}}
			client := server.Client()

			// Simulate checkpoint deserialization via NewPart: only offsets/bytes/etag
			// are restored; FileUploadPart (Path, Ref, PartNumber...) is zero-value.
			parts := Parts{
				NewPart(1, 0, 2, 2, "etag1", "1", ""),           // successful
				NewPart(2, 2, 4, 0, "", "", "context canceled"), // failed - must be retried
				NewPart(3, 6, 4, 0, "", "", "context canceled"), // failed - must be retried
			}
			resumable := UploadResumable{
				FileUploadPart: files_sdk.FileUploadPart{
					Ref:           "checkpoint-ref-123",
					Path:          filename,
					HttpMethod:    "POST",
					ParallelParts: lib.Bool(false),
					Expires:       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
				Parts: parts,
			}

			var mu sync.Mutex
			var beginUploadRequests []files_sdk.FileBeginUploadParams
			expires := time.Now().Add(time.Hour).Format(time.RFC3339)

			server.MockRoute("/api/rest/v1/file_actions/begin_upload/"+filename, func(c *gin.Context, model interface{}) bool {
				params := model.(files_sdk.FileBeginUploadParams)
				mu.Lock()
				beginUploadRequests = append(beginUploadRequests, params)
				mu.Unlock()
				part := params.Part
				if part == 0 {
					part = 1
				}
				c.JSON(http.StatusOK, files_sdk.FileUploadPartCollection{
					files_sdk.FileUploadPart{
						HttpMethod:    "POST",
						Path:          filename,
						UploadUri:     fmt.Sprintf("%v?part_number=%v", lib.UrlJoinNoEscape(server.URL, "upload", filename), part),
						ParallelParts: lib.Bool(false),
						Expires:       expires,
						PartNumber:    part,
					},
				})
				return true
			})

			u, err := client.UploadWithResume(
				func(io uploadIO) (uploadIO, error) {
					io.PartSizes = []int64{2, 4, 8, 16, 32}
					return io, nil
				},
				UploadWithReaderAt(bytes.NewReader(bytes.NewBufferString("0123456789").Bytes())),
				UploadWithDestinationPath(filename),
				UploadWithSize(10),
				UploadWithResume(resumable),
				UploadWithManager(lib.NewConstrainedWorkGroup(2)),
			)
			require.NoError(t, err)

			require.NotEmpty(t, beginUploadRequests, "failed parts must call begin_upload to get upload URL")
			for _, req := range beginUploadRequests {
				assert.Equal(t, filename, req.Path, "begin_upload path must come from the checkpoint ref, not be empty")
				assert.Equal(t, "checkpoint-ref-123", req.Ref, "begin_upload ref must come from the checkpoint, not be empty")
			}
			assert.Equal(t, filename, u.File.Path)
		})
	})

	t.Run("missing UploadWithDestinationPath", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		client := server.Client()

		err := client.Upload(
			UploadWithReader(ReaderWithOutLen{buffer: bytes.NewBufferString("Hello")}),
		)
		assert.Equal(t, "UploadWithDestinationPath is required", err.Error())
	})

	t.Run("missing reader", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		client := server.Client()

		err := client.Upload(
			UploadWithDestinationPath("reader-no-size.txt"),
		)
		assert.Equal(t, "UploadWithReader or UploadWithReaderAt required", err.Error())
	})

	accessDenied := CustomResponse{
		Status:      http.StatusForbidden,
		ContentType: "application/xml",
		Body:        []byte(`<?xml version="1.0" encoding="UTF-8"?> <Error><Code>AccessDenied</Code><Message>Request has expired</Message><X-Amz-Expires>900</X-Amz-Expires><Expires>2023-09-06T05:27:01Z</Expires><ServerTime>2023-09-06T05:27:21Z</ServerTime><RequestId>DCZ7NV6P08Y6SKY2</RequestId><HostId>a0ww8xPnO34ZC2to9wizy501VJcZicTFKdohzq5P7SArZuXJ7cCo6GpJbUXITjkyFHNPla8Sd1U=</HostId></Error>`),
	}

	t.Run("socket connection error recovers after retry", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()

		client := server.Client()
		u, err := client.UploadWithResume(
			UploadWithSize(1024),
			UploadWithReaderAt(bytes.NewReader(make([]byte, 1024))),
			UploadWithDestinationPath("file.bak"),
			UploadWithManager(lib.NewConstrainedWorkGroup(1)),
		)

		assert.NoError(t, err)
		assert.Equal(t, "file.bak", u.FileUploadPart.Path)
	})

	t.Run("s3 request timeout is retried for rewindable upload part", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()

		attempts := 0
		server.MockRoute("/upload/file.bak", func(c *gin.Context, _ interface{}) bool {
			attempts++
			if attempts == 1 {
				c.Data(
					http.StatusBadRequest,
					"application/xml",
					[]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>RequestTimeout</Code><Message>Your socket connection to the server was not read from or written to within the timeout period. Idle connections will be closed.</Message></Error>`),
				)
				return true
			}

			c.Header("Etag", "etag")
			c.Status(http.StatusOK)
			return true
		})

		client := server.Client()
		u, err := client.UploadWithResume(
			UploadWithSize(1024),
			UploadWithReaderAt(bytes.NewReader(make([]byte, 1024))),
			UploadWithDestinationPath("file.bak"),
			UploadWithManager(lib.NewConstrainedWorkGroup(1)),
		)

		require.NoError(t, err)
		require.Equal(t, 2, attempts)
		require.Equal(t, "file.bak", u.FileUploadPart.Path)
	})

	t.Run("s3 request timeout exhausts retryablehttp retries", func(t *testing.T) {
		u, err, attempts := uploadWithS3PartError(t, "RequestTimeout", http.StatusBadRequest, UploadWithReaderAt(bytes.NewReader(make([]byte, 1024))))

		require.Error(t, err)
		require.Contains(t, err.Error(), "RequestTimeout")
		require.Equal(t, 4, attempts)
		require.Equal(t, "file.bak", u.FileUploadPart.Path)
	})

	t.Run("s3 request timeout is not retried when upload part cannot rewind", func(t *testing.T) {
		u, err, attempts := uploadWithS3PartError(t, "RequestTimeout", http.StatusBadRequest, UploadWithReader(bytes.NewBuffer(make([]byte, 1024))))

		require.Error(t, err)
		require.Contains(t, err.Error(), "RequestTimeout")
		require.Equal(t, 1, attempts)
		require.Equal(t, "file.bak", u.FileUploadPart.Path)
	})

	t.Run("multipart s3 timeout error can join repeated provider text before fsmount sanitizes", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()

		server.MockRoute("/upload/file.bak", func(c *gin.Context, _ interface{}) bool {
			c.Data(
				http.StatusBadRequest,
				"application/xml",
				[]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>RequestTimeout</Code><Message>Your socket connection to the server was not read from or written to within the timeout period. Idle connections will be closed.</Message></Error>`),
			)
			return true
		})

		client := server.Client()
		u, err := client.UploadWithResume(
			func(io uploadIO) (uploadIO, error) {
				io.PartSizes = []int64{2, 4, 8, 16, 32}
				return io, nil
			},
			UploadWithSize(10),
			UploadWithReaderAt(bytes.NewReader(bytes.NewBufferString("0123456789").Bytes())),
			UploadWithDestinationPath("file.bak"),
			UploadWithManager(lib.NewConstrainedWorkGroup(3)),
		)

		require.Error(t, err)
		require.GreaterOrEqual(t, len(u.Parts), 2)
		require.GreaterOrEqual(t, strings.Count(err.Error(), "RequestTimeout"), 2)
		require.GreaterOrEqual(t, strings.Count(err.Error(), "Your socket connection"), 2)
	})

	t.Run("transient s3 upload part errors are retried for rewindable upload parts", func(t *testing.T) {
		tests := []struct {
			code   string
			status int
		}{
			{"SlowDown", http.StatusServiceUnavailable},
			{"DatabaseTimeout", http.StatusServiceUnavailable},
		}

		for _, test := range tests {
			t.Run(test.code, func(t *testing.T) {
				server := (&MockAPIServer{T: t}).Do()
				defer server.Shutdown()

				attempts := 0
				server.MockRoute("/upload/file.bak", func(c *gin.Context, _ interface{}) bool {
					attempts++
					if attempts == 1 {
						c.Data(
							test.status,
							"application/xml",
							[]byte(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>provider message</Message></Error>`, test.code)),
						)
						return true
					}

					c.Header("Etag", "etag")
					c.Status(http.StatusOK)
					return true
				})

				client := server.Client()
				u, err := client.UploadWithResume(
					UploadWithSize(1024),
					UploadWithReaderAt(bytes.NewReader(make([]byte, 1024))),
					UploadWithDestinationPath("file.bak"),
					UploadWithManager(lib.NewConstrainedWorkGroup(1)),
				)

				require.NoError(t, err)
				require.Equal(t, 2, attempts)
				require.Equal(t, "file.bak", u.FileUploadPart.Path)
			})
		}
	})

	t.Run("terminal s3 upload part errors are not retried as transient errors", func(t *testing.T) {
		tests := []struct {
			code   string
			status int
		}{
			{"AccessDenied", http.StatusForbidden},
			{"NoSuchKey", http.StatusNotFound},
			{"NoSuchUpload", http.StatusNotFound},
			{"InvalidPart", http.StatusBadRequest},
			{"EntityTooSmall", http.StatusBadRequest},
			{"InvalidRequest", http.StatusBadRequest},
			{"SignatureDoesNotMatch", http.StatusForbidden},
		}

		for _, test := range tests {
			t.Run(test.code, func(t *testing.T) {
				u, err, attempts := uploadWithS3PartError(t, test.code, test.status, UploadWithReaderAt(bytes.NewReader(make([]byte, 1024))))

				require.Error(t, err)
				require.Contains(t, err.Error(), test.code)
				require.Equal(t, 1, attempts)
				require.Equal(t, "file.bak", u.FileUploadPart.Path)
			})
		}
	})

	t.Run("request expired error", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		server.MockRoute("/upload/file.bak", func(c *gin.Context, _ interface{}) bool {
			c.Data(accessDenied.Status, accessDenied.ContentType, accessDenied.Body)
			return true
		})

		client := server.Client()
		u, err := client.UploadWithResume(
			UploadWithReader(bytes.NewBufferString("0123456789")),
			UploadWithDestinationPath("file.bak"),
			UploadWithManager(lib.NewConstrainedWorkGroup(1)),
		)

		assert.Equal(t, lib.S3Error{Message: "Request has expired", Code: "AccessDenied"}.Error(), err.Error())
		assert.Equal(t, "file.bak", u.FileUploadPart.Path)
	})

	t.Run("File Upload Not Found", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		var partCount int
		server.MockRoute("/api/rest/v1/file_actions/begin_upload/file.bak", func(c *gin.Context, model interface{}) bool {
			partCount += 1
			if beginUpload, ok := model.(files_sdk.FileBeginUploadParams); ok {
				if beginUpload.Part == 0 {
					return false
				}
			}

			c.Data(http.StatusNotFound, "text", []byte("File Upload Not Found"))
			return true
		})

		client := server.Client()
		u, err := client.UploadWithResume(
			func(io uploadIO) (uploadIO, error) {
				io.PartSizes = []int64{2, 4, 8, 16, 32}
				return io, nil
			},
			UploadWithReader(bytes.NewBufferString("0123456789")),
			UploadWithDestinationPath("file.bak"),
			UploadWithManager(lib.NewConstrainedWorkGroup(1)),
		)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "File Upload Not Found", "it invalidates any resuming")
		assert.Len(t, u.Parts, 0)
		assert.Contains(t, []int{1, 2, 3}, partCount)
	})
}

func TestUploadPauseResume(t *testing.T) {
	t.Run("pause preserves upload session", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		client := server.Client()

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		var progressMu sync.Mutex
		var uploaded int64
		resumable, err := client.UploadWithResume(
			func(io uploadIO) (uploadIO, error) {
				io.PartSizes = []int64{2, 4, 8, 16, 32}
				return io, nil
			},
			UploadWithReaderAt(bytes.NewReader(bytes.NewBufferString("0123456789").Bytes())),
			UploadWithDestinationPath("pause-file.txt"),
			UploadWithSize(10),
			UploadWithContext(ctx),
			UploadWithManager(lib.NewConstrainedWorkGroup(1)),
			UploadWithProgress(func(i int64) {
				progressMu.Lock()
				uploaded += i
				trigger := uploaded > 2 // cancel after part 1 (2 bytes) completes and part 2 starts
				progressMu.Unlock()
				if trigger {
					cancel(ErrJobPaused)
				}
			}),
		)
		_ = err // context.Canceled expected
		assert.Greater(t, resumable.Parts.SuccessfulBytes(), int64(0), "upload session parts should be preserved on pause")
	})

	t.Run("cancel removes upload session", func(t *testing.T) {
		root := t.TempDir()
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		client := server.Client()

		localPath := filepath.Join(root, "cancel-test.txt")
		require.NoError(t, os.WriteFile(localPath, make([]byte, 100), 0644))

		ctx, cancel := context.WithCancel(context.Background())
		cancel() // cancel before start

		job := client.Uploader(
			UploaderParams{LocalPath: localPath, RemotePath: "cancel-test.txt"},
			files_sdk.WithContext(ctx),
		)
		job.Start()
		job.Wait()

		assert.True(t, job.Finished.Called())
		require.Len(t, job.Statuses, 1)
		assert.Equal(t, status.Canceled, job.Statuses[0].Status())
	})

	t.Run("cancel drains queued files in batch", func(t *testing.T) {
		job := (&Job{Logger: lib.NullLogger{}}).Init()
		job.Params = UploaderParams{}

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		jobCtx := job.WithContext(ctx)

		job.Scan()
		const fileCount = 10_000
		for i := range fileCount {
			localPath := fmt.Sprintf("synthetic/%v.txt", i)
			uploadStatus := &UploadStatus{
				job:       job,
				status:    status.Indexed,
				localPath: localPath,
				Mutex:     &sync.RWMutex{},
				file:      files_sdk.File{Path: localPath, Type: "file", Size: 10},
			}
			if i == 0 {
				// Simulates a file indexed with a partial upload from a prior
				// checkpoint — the only state that belongs in PendingParts.
				uploadStatus.UploadResumable = UploadResumable{FileUploadPart: files_sdk.FileUploadPart{Ref: "pending-ref"}}
			}
			job.Add(uploadStatus)
		}

		cancel(ErrJobPaused)

		onComplete := make(chan *UploadStatus)
		start := time.Now()
		go enqueueIndexedUploads(job, jobCtx, onComplete)
		WaitTellFinished(job, onComplete, func() {})
		job.EndScan()
		job.Wait()
		elapsed := time.Since(start)

		t.Logf("drained %v canceled files in %v", fileCount, elapsed)
		assert.Less(t, elapsed, 5*time.Second, "canceled drain must not rescan all statuses per file")
		assert.True(t, job.Finished.Called(), "job must reach terminal state")
		assert.Equal(t, fileCount, job.Count(status.Canceled), "every queued file ends canceled")

		checkpoint := job.UploadCheckpoint()
		assert.Empty(t, checkpoint.CompletedPaths)
		require.Len(t, checkpoint.PendingParts, 1, "only genuinely-pending parts belong in the checkpoint")
		assert.Contains(t, checkpoint.PendingParts, job.Statuses[0].LocalPath())
	})

	t.Run("does not duplicate caller events reporter when reusing job", func(t *testing.T) {
		root := t.TempDir()
		localPath := filepath.Join(root, "missing.txt")
		client := &Client{Config: files_sdk.Config{}.Init()}

		var mu sync.Mutex
		reporterCalls := 0
		reporter := CreateFileEvents(func(JobFile) {
			mu.Lock()
			reporterCalls++
			mu.Unlock()
		}, status.Errored)

		job := client.Uploader(
			UploaderParams{
				LocalPath:      localPath,
				RemotePath:     "missing.txt",
				EventsReporter: reporter,
			},
		)
		job.Start()
		job.Wait()

		require.Len(t, job.Statuses, 1)
		assert.Equal(t, status.Errored, job.Statuses[0].Status())
		assert.Equal(t, "missing.txt", job.Statuses[0].RemotePath())

		mu.Lock()
		assert.Equal(t, 1, reporterCalls)
		mu.Unlock()
	})

	t.Run("resume skips completed paths", func(t *testing.T) {
		root := t.TempDir()
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		client := server.Client()

		uploadDir := filepath.Join(root, "upload_dir")
		require.NoError(t, os.MkdirAll(uploadDir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(uploadDir, "a.txt"), make([]byte, 100), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(uploadDir, "b.txt"), make([]byte, 100), 0644))

		alreadyDone := filepath.Join(uploadDir, "a.txt")

		var mu sync.Mutex
		var reporterCalls []JobFile
		reporter := CreateFileEvents(func(f JobFile) {
			mu.Lock()
			reporterCalls = append(reporterCalls, f)
			mu.Unlock()
		}, append(status.Excluded, status.Included...)...)

		job := client.Uploader(
			UploaderParams{
				LocalPath:          uploadDir + string(os.PathSeparator),
				RemotePath:         "uploaded",
				PriorJobCheckpoint: &JobUploadCheckpoint{CompletedPaths: []string{alreadyDone}},
				EventsReporter:     reporter,
			},
		)
		job.Start()
		job.Wait()

		var aStatuses []status.Status
		for _, c := range reporterCalls {
			if c.LocalPath == alreadyDone {
				aStatuses = append(aStatuses, c.Status)
			}
		}
		assert.Contains(t, aStatuses, status.Skipped)
		assert.NotContains(t, aStatuses, status.Complete)
	})

	// When all bytes are already on the server and the job is paused mid-commit,
	// the SDK must still complete the commit rather than abandoning it.
	// The fix: completeUpload uses context.Background() instead of the job context,
	// so a job cancellation cannot abort the final action=end call.
	t.Run("context canceled during commit still completes upload", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()

		filename := "pause-cancel-commit.txt"
		server.MockFiles[filename] = mockFile{File: files_sdk.File{Size: 10}}
		client := server.Client()

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		// Track whether the commit was called with all parts already on the server.
		// The MockRoute fires only after all part uploads complete (partsFinished),
		// so by the time we cancel here, all bytes are on the server.
		commitCalled := false
		server.MockRoute("/api/rest/v1/files/"+filename, func(c *gin.Context, model interface{}) bool {
			commitCalled = true
			cancel(ErrJobPaused) // pause arrives during commit
			return false         // let server respond 200 — bytes are already there
		})

		u, err := client.UploadWithResume(
			func(io uploadIO) (uploadIO, error) {
				io.PartSizes = []int64{2, 4, 8, 16, 32}
				return io, nil
			},
			UploadWithReaderAt(bytes.NewReader(bytes.NewBufferString("0123456789").Bytes())),
			UploadWithDestinationPath(filename),
			UploadWithSize(10),
			UploadWithContext(ctx),
			UploadWithManager(lib.NewConstrainedWorkGroup(2)),
		)

		require.True(t, commitCalled, "commit endpoint must be reached (all bytes on server)")
		require.NoError(t, err, "upload must complete even when job context is canceled during commit")
		assert.Equal(t, filename, u.File.Path)
		assert.Equal(t, int64(10), u.Size)
	})

	// When the job context is canceled before all bytes land on the server,
	// the upload must fail — commit is never called because partsFinished never fires cleanly.
	t.Run("context canceled mid-upload does not commit", func(t *testing.T) {
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()

		filename := "mid-upload-cancel.txt"
		server.MockFiles[filename] = mockFile{File: files_sdk.File{Size: 10}}
		client := server.Client()

		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)

		// Cancel while part bytes are still being sent — before all parts succeed.
		var progressMu sync.Mutex
		var uploaded int64
		commitCalled := false

		server.MockRoute("/api/rest/v1/files/"+filename, func(c *gin.Context, model interface{}) bool {
			commitCalled = true
			return false
		})

		_, err := client.UploadWithResume(
			func(io uploadIO) (uploadIO, error) {
				io.PartSizes = []int64{2, 4, 8, 16, 32}
				return io, nil
			},
			UploadWithReaderAt(bytes.NewReader(bytes.NewBufferString("0123456789").Bytes())),
			UploadWithDestinationPath(filename),
			UploadWithSize(10),
			UploadWithContext(ctx),
			UploadWithManager(lib.NewConstrainedWorkGroup(1)),
			UploadWithProgress(func(i int64) {
				progressMu.Lock()
				uploaded += i
				trigger := uploaded >= 2 // cancel as soon as part 1 bytes arrive
				progressMu.Unlock()
				if trigger {
					cancel(ErrJobPaused)
				}
			}),
		)

		require.Error(t, err, "upload must fail when context is canceled before all bytes are on server")
		assert.False(t, commitCalled, "commit must not be called when bytes are incomplete")
	})

	t.Run("resume uses pending parts", func(t *testing.T) {
		root := t.TempDir()
		server := (&MockAPIServer{T: t}).Do()
		defer server.Shutdown()
		client := server.Client()

		// Use a folder upload so PriorJobCheckpoint.PendingParts is applied via buildUploadStatus
		uploadDir := filepath.Join(root, "upload_dir")
		require.NoError(t, os.MkdirAll(uploadDir, 0755))
		filename := "pending-parts.txt"
		localPath := filepath.Join(uploadDir, filename)
		require.NoError(t, os.WriteFile(localPath, []byte("0123456789"), 0644))
		localInfo, err := os.Stat(localPath)
		require.NoError(t, err)
		server.MockFiles[filename] = mockFile{File: files_sdk.File{Path: filename, DisplayName: filename, Size: 10}}

		expires := time.Now().Add(time.Hour).Format(time.RFC3339)
		parts := Parts{
			NewPart(1, 0, 2, 2, "etag1", "ref-123", ""),     // successful - should not re-upload
			NewPart(2, 2, 4, 0, "", "", "context canceled"), // failed - must be retried
			NewPart(3, 6, 4, 0, "", "", "context canceled"), // failed - must be retried
		}
		resumable := UploadResumable{
			FileUploadPart: files_sdk.FileUploadPart{
				Ref:           "ref-123",
				Path:          filename,
				HttpMethod:    "POST",
				ParallelParts: lib.Bool(false),
				Expires:       expires,
			},
			Parts:  parts,
			Source: &UploadSource{Size: localInfo.Size(), ModTime: localInfo.ModTime()},
		}

		server.MockRoute("/api/rest/v1/file_actions/begin_upload/"+filename, func(c *gin.Context, model interface{}) bool {
			params := model.(files_sdk.FileBeginUploadParams)
			part := params.Part
			if part == 0 {
				part = 1
			}
			c.JSON(http.StatusOK, files_sdk.FileUploadPartCollection{
				files_sdk.FileUploadPart{
					HttpMethod:    "POST",
					Path:          filename,
					UploadUri:     fmt.Sprintf("%v?part_number=%v", lib.UrlJoinNoEscape(server.URL, "upload", filename), part),
					ParallelParts: lib.Bool(false),
					Expires:       expires,
					PartNumber:    part,
					Ref:           "ref-123",
				},
			})
			return true
		})

		job := client.Uploader(
			UploaderParams{
				LocalPath:          uploadDir + string(os.PathSeparator),
				RemotePath:         "",
				PriorJobCheckpoint: &JobUploadCheckpoint{PendingParts: map[string]UploadResumable{localPath: resumable}},
			},
		)
		job.Start()
		job.Wait()

		require.NoError(t, job.Statuses[0].Err())

		server.traceMutex.Lock()
		uploadRequests := server.TrackRequest["/upload/*path"]
		server.traceMutex.Unlock()

		assert.NotContains(t, uploadRequests, "/upload/"+filename+"?part_number=1", "part 1 was already uploaded")
		assert.Contains(t, uploadRequests, "/upload/"+filename+"?part_number=2", "part 2 should be uploaded")
	})
}
