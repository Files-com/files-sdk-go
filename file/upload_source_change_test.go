package file

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/Files-com/files-sdk-go/v3/file/manager"
	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sourceChangeTestSize = 40 * 1024 * 1024

// sourceChangeServer keeps the content of each part of each upload, and refuses every part but the first until
// acceptAll.
type sourceChangeServer struct {
	*MockAPIServer
	mutex     sync.Mutex
	uploads   int
	parts     map[string]map[string][]byte
	completed []byte
	acceptAll bool
	onRefused func()
}

func newSourceChangeServer(t *testing.T, path string) *sourceChangeServer {
	server := (&MockAPIServer{T: t}).Do()
	t.Cleanup(server.Shutdown)
	s := &sourceChangeServer{MockAPIServer: server, parts: map[string]map[string][]byte{}}
	server.MockFiles[path] = mockFile{File: files_sdk.File{Path: path}}
	server.MockRoute("/api/rest/v1/file_actions/begin_upload/"+path, func(ctx *gin.Context, model interface{}) bool {
		params := model.(files_sdk.FileBeginUploadParams)
		s.mutex.Lock()
		defer s.mutex.Unlock()
		ref, part := params.Ref, max(params.Part, 1)
		if ref == "" {
			s.uploads++
			ref = fmt.Sprintf("upload-%d", s.uploads)
			s.parts[ref] = map[string][]byte{}
		}
		ctx.JSON(http.StatusOK, files_sdk.FileUploadPartCollection{{
			HttpMethod:    "POST",
			Path:          path,
			Ref:           ref,
			UploadUri:     fmt.Sprintf("%v/upload/%v?part_number=%d&ref=%v", server.URL, path, part, ref),
			ParallelParts: lib.Bool(true),
			Expires:       time.Now().Add(time.Hour).Format(time.RFC3339),
			PartNumber:    part,
		}})
		return true
	})
	server.MockRoute("/upload/"+path, func(ctx *gin.Context, _ interface{}) bool {
		body, err := io.ReadAll(ctx.Request.Body)
		if err != nil {
			ctx.Status(http.StatusBadRequest)
			return true
		}
		part := ctx.Query("part_number")
		s.mutex.Lock()
		defer s.mutex.Unlock()
		if part != "1" && !s.acceptAll {
			if s.onRefused != nil {
				s.onRefused()
			}
			ctx.JSON(http.StatusForbidden, files_sdk.ResponseError{Type: "not-authorized/not-authorized", ErrorMessage: "Not Authorized"})
			return true
		}
		s.parts[ctx.Query("ref")][part] = body
		ctx.Header("Etag", "etag-"+part)
		ctx.Status(http.StatusOK)
		return true
	})
	server.MockRoute("/api/rest/v1/files/"+path, func(ctx *gin.Context, model interface{}) bool {
		params, ok := model.(files_sdk.FileCreateParams)
		if !ok {
			return false
		}
		s.mutex.Lock()
		defer s.mutex.Unlock()
		s.completed = nil
		for part := 1; part <= len(s.parts[params.Ref]); part++ {
			s.completed = append(s.completed, s.parts[params.Ref][fmt.Sprint(part)]...)
		}
		ctx.JSON(http.StatusCreated, files_sdk.File{Path: path, Size: int64(len(s.completed)), Type: "file"})
		return true
	})
	return s
}

func writeUploadSource(t *testing.T, path string, content byte, size int, modified time.Time) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte{content}, size), 0o600))
	require.NoError(t, os.Chtimes(path, modified, modified))
}

// uploadedContent names each run of equal bytes and its length, such as "a×3 b×2".
func uploadedContent(content []byte) string {
	var runs []string
	for len(content) > 0 {
		rest := bytes.TrimLeft(content, string(content[:1]))
		runs = append(runs, fmt.Sprintf("%c×%d", content[0], len(content)-len(rest)))
		content = rest
	}
	return strings.Join(runs, " ")
}

func TestResumedUploadStartsOverWhenTheSourceChanged(t *testing.T) {
	paused := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, engine := range []struct {
		name     string
		adaptive bool
	}{{"v1", false}, {"v2", true}} {
		for _, test := range []struct {
			name     string
			content  byte
			size     int
			modified time.Time
			uploads  int
		}{
			{"unchanged", 'a', sourceChangeTestSize, paused, 1},
			{"edited to the same size", 'b', sourceChangeTestSize, paused.Add(time.Minute), 2},
			{"grown with its modified time kept", 'b', sourceChangeTestSize + 1, paused, 2},
		} {
			t.Run(engine.name+" "+test.name, func(t *testing.T) {
				const path = "source.bin"
				server := newSourceChangeServer(t, path)
				local := filepath.Join(t.TempDir(), path)
				writeUploadSource(t, local, 'a', sourceChangeTestSize, paused)
				upload := func(prior UploadResumable) *UploadStatus {
					job := server.Client().Uploader(UploaderParams{
						LocalPath: local, RemotePath: path, AdaptiveConcurrency: engine.adaptive, PriorResumable: prior,
						Manager: manager.New(1, 1, 1), // sends one part at a time, so the first is done before the second is refused
					})
					job.Start()
					job.Wait()
					require.Len(t, job.Statuses, 1)
					return job.Statuses[0].(*UploadStatus)
				}

				first := upload(UploadResumable{})
				require.Error(t, first.Err())
				require.Positive(t, first.Parts.SuccessfulBytes())

				writeUploadSource(t, local, test.content, test.size, test.modified)
				server.mutex.Lock()
				server.acceptAll = true
				server.mutex.Unlock()
				resumed := upload(first.CheckpointResumable())

				require.NoError(t, resumed.Err())
				assert.Equal(t, fmt.Sprintf("%c×%d", test.content, test.size), uploadedContent(server.completed))
				assert.Equal(t, test.uploads, server.uploads)
			})
		}
	}
}

func TestRetriedUploadStartsOverWhenTheSourceChanged(t *testing.T) {
	const path = "source.bin"
	server := newSourceChangeServer(t, path)
	local := filepath.Join(t.TempDir(), path)
	written := time.Now().Add(-time.Hour).Truncate(time.Second)
	writeUploadSource(t, local, 'a', sourceChangeTestSize, written)
	var edit sync.Once
	server.onRefused = func() {
		edit.Do(func() {
			writeUploadSource(t, local, 'b', sourceChangeTestSize+1, written.Add(time.Minute))
			server.acceptAll = true
		})
	}

	job := server.Client().Uploader(UploaderParams{
		LocalPath: local, RemotePath: path, AdaptiveConcurrency: true, Manager: manager.New(1, 1, 1),
		RetryPolicy: RetryPolicy{Type: RetryUnfinished, RetryCount: 1},
	})
	job.Start()
	job.Wait()

	require.Len(t, job.Statuses, 1)
	require.NoError(t, job.Statuses[0].Err())
	assert.Equal(t, fmt.Sprintf("b×%d", sourceChangeTestSize+1), uploadedContent(server.completed))
	assert.Equal(t, int64(sourceChangeTestSize+1), job.Statuses[0].Size())
}
