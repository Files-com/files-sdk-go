package files_sdk_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	files_sdk "github.com/Files-com/files-sdk-go/v3"
	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/Files-com/files-sdk-go/v3/user"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// redirectHop is what one request of a redirect chain arrived with.
type redirectHop struct {
	host, path                                           string
	key, session, reauth, custom, authorization, referer string
}

// redirectSites are the API origin and another origin, each recording the requests it receives and answering with its
// handler.
type redirectSites struct {
	api, other *httptest.Server
	mu         sync.Mutex
	hops       []redirectHop
}

func newRedirectSites(t *testing.T, api, other func(sites *redirectSites, w http.ResponseWriter, r *http.Request)) *redirectSites {
	sites := &redirectSites{}
	record := func(handler func(*redirectSites, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			sites.mu.Lock()
			sites.hops = append(sites.hops, redirectHop{
				host:          r.Host,
				path:          path.Base(r.URL.Path),
				key:           r.Header.Get("X-FilesAPI-Key"),
				session:       r.Header.Get("X-FilesAPI-Auth"),
				reauth:        r.Header.Get("X-Files-Reauthentication"),
				custom:        r.Header.Get("X-Custom"),
				authorization: r.Header.Get("Authorization"),
				referer:       r.Header.Get("Referer"),
			})
			sites.mu.Unlock()
			_, _ = io.Copy(io.Discard, r.Body)
			handler(sites, w, r)
		}
	}
	sites.api = httptest.NewServer(record(api))
	t.Cleanup(sites.api.Close)
	sites.other = httptest.NewServer(record(other))
	t.Cleanup(sites.other.Close)
	return sites
}

func (s *redirectSites) recorded() []redirectHop {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]redirectHop(nil), s.hops...)
}

// requestsTo returns how many requests the server received.
func (s *redirectSites) requestsTo(server *httptest.Server) int {
	count := 0
	for _, hop := range s.recorded() {
		if "http://"+hop.host == server.URL {
			count++
		}
	}
	return count
}

func answerJSON(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{}"))
}

// A redirect the caller's own client refuses is returned as it is: the SDK does not follow it with another request, with
// the configured headers, to where the caller's client would not go.
func TestRedirectsTheCallersClientRefusesAreNotFollowed(t *testing.T) {
	for _, sender := range []string{"Config.Do", "request with attachments"} {
		t.Run(sender, func(t *testing.T) {
			t.Setenv("FILES_API_KEY", "")
			sites := newRedirectSites(t, func(sites *redirectSites, w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, sites.other.URL+"/landing", http.StatusFound)
			}, func(_ *redirectSites, w http.ResponseWriter, _ *http.Request) {
				answerJSON(w)
			})
			refused := 0
			config := files_sdk.Config{
				SessionId:         "session-id",
				EndpointOverride:  sites.api.URL,
				AdditionalHeaders: map[string]string{"X-Files-Reauthentication": "password", "X-Custom": "configured"},
			}.Init().SetCustomClient(&http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if req.URL.Host != via[0].URL.Host {
					refused++
					return http.ErrUseLastResponse
				}
				return nil
			}})

			if sender == "Config.Do" {
				req, err := http.NewRequest(http.MethodGet, sites.api.URL+"/download", nil)
				require.NoError(t, err)
				config.SetHeadersForRequest(req)
				response, err := config.Do(req)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
				assert.Equal(t, http.StatusFound, response.StatusCode, "the redirect the caller refused is returned")
			} else {
				avatar := []byte("avatar")
				// The API's redirect is not an answer the call can use, so it fails.
				_, err := (&user.Client{Config: config}).Update(files_sdk.UserUpdateParams{
					Id:                   7,
					AvatarFileAttachment: lib.NewJSONAttachment(bytes.NewReader(avatar), int64(len(avatar)), "avatar.png", "image/png"),
				})
				require.Error(t, err)
			}

			assert.Equal(t, 1, refused)
			assert.Equal(t, 1, sites.requestsTo(sites.api))
			assert.Zero(t, sites.requestsTo(sites.other), "nothing is sent where the caller's client would not go")
		})
	}
}

// Along a redirect chain that goes from the API origin to another origin and back, the Files.com authentication and the
// configured additional headers are sent only at the API origin and only until the chain first leaves it. No request
// carries the Referer Go adds, the previous URL with its query.
func TestRedirectsSendTheConfiguredHeadersOnlyAtTheAPIOriginBeforeLeavingIt(t *testing.T) {
	for _, sender := range []string{"Config.Do", "Call"} {
		t.Run(sender, func(t *testing.T) {
			t.Setenv("FILES_API_KEY", "")
			sites := newRedirectSites(t, func(sites *redirectSites, w http.ResponseWriter, r *http.Request) {
				switch path.Base(r.URL.Path) {
				case "first":
					http.Redirect(w, r, path.Dir(r.URL.Path)+"/second", http.StatusFound)
				case "second":
					http.Redirect(w, r, sites.other.URL+"/away?signature=other-secret", http.StatusFound)
				default:
					answerJSON(w)
				}
			}, func(sites *redirectSites, w http.ResponseWriter, r *http.Request) {
				// The other origin sends the chain back to the API, at a path and query it chose.
				http.Redirect(w, r, sites.api.URL+"/api/rest/v1/back?chosen=by-other", http.StatusFound)
			})
			config := files_sdk.Config{
				APIKey:           "api-key",
				EndpointOverride: sites.api.URL,
				AdditionalHeaders: map[string]string{
					"X-Files-Reauthentication": "password",
					"X-Custom":                 "configured",
					"Authorization":            "Bearer configured",
				},
			}.Init()

			withToken := files_sdk.RequestOption(func(req *http.Request) error {
				req.URL.RawQuery = "token=first-secret"
				return nil
			})
			if sender == "Config.Do" {
				req, err := http.NewRequest(http.MethodGet, sites.api.URL+"/api/rest/v1/first?token=first-secret", nil)
				require.NoError(t, err)
				config.SetHeadersForRequest(req)
				response, err := config.Do(req)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
			} else {
				_, response, err := files_sdk.Call(http.MethodGet, config, "/first", nil, withToken)
				require.NoError(t, err)
				require.NoError(t, response.Body.Close())
			}

			hops := sites.recorded()
			require.Len(t, hops, 4)
			assert.Equal(t, []string{"first", "second", "away", "back"}, []string{hops[0].path, hops[1].path, hops[2].path, hops[3].path})
			for i, hop := range hops[:2] {
				assert.Equal(t, "api-key", hop.key, "request %d is at the API origin", i)
				assert.Equal(t, "password", hop.reauth, "request %d", i)
				assert.Equal(t, "configured", hop.custom, "request %d", i)
				assert.Equal(t, "Bearer configured", hop.authorization, "request %d", i)
			}
			for i, hop := range hops[2:] {
				assert.Equal(t, redirectHop{host: hop.host, path: hop.path}, hop, "request %d carries none of the configured headers", i+2)
			}
			for i, hop := range hops {
				assert.Empty(t, hop.referer, "request %d", i)
			}
		})
	}
}

// A request without Files.com authentication, such as an upload to a signed storage URL, is redirected without the
// Referer Go adds, which would carry the signed URL.
func TestRawRequestRedirectsDoNotSendTheReferer(t *testing.T) {
	sites := newRedirectSites(t, func(_ *redirectSites, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}, func(sites *redirectSites, w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sites.api.URL+"/moved", http.StatusFound)
	})
	config := files_sdk.Config{EndpointOverride: "https://app.files.com"}.Init()

	response, err := files_sdk.CallRaw(&files_sdk.CallParams{
		Method: http.MethodGet,
		Config: config,
		Uri:    sites.other.URL + "/object?X-Amz-Signature=storage-secret",
	})
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	hops := sites.recorded()
	require.Len(t, hops, 2)
	assert.Equal(t, "moved", hops[1].path)
	assert.Empty(t, hops[1].referer)
}

// A 307 or 308 would send the request body again, here a password, to the origin it names. When that is another origin
// than the request's, the redirect response is returned instead.
func TestRedirectsDoNotSendTheRequestBodyToAnotherOrigin(t *testing.T) {
	t.Setenv("FILES_API_KEY", "")
	sites := newRedirectSites(t, func(sites *redirectSites, w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sites.other.URL+"/sessions", http.StatusTemporaryRedirect)
	}, func(_ *redirectSites, w http.ResponseWriter, _ *http.Request) {
		answerJSON(w)
	})
	config := files_sdk.Config{EndpointOverride: sites.api.URL}.Init()

	_, response, err := files_sdk.Call(http.MethodPost, config, "/sessions", lib.Params{Params: files_sdk.SessionCreateParams{Username: "user", Password: "secret"}})
	require.Error(t, err)
	require.NoError(t, response.Body.Close())

	assert.Equal(t, http.StatusTemporaryRedirect, response.StatusCode)
	assert.Equal(t, 1, sites.requestsTo(sites.api))
	assert.Zero(t, sites.requestsTo(sites.other))
}

// trackedBody is a request body that counts its first Close in closed.
type trackedBody struct {
	io.Reader
	once   sync.Once
	closed *atomic.Int32
}

func (b *trackedBody) Close() error {
	b.once.Do(func() { b.closed.Add(1) })
	return nil
}

// Go opens the body for a 307 or 308 before the redirect is refused, and does not close it after ErrUseLastResponse.
// The refusal closes it, so a body that holds a file does not stay open.
func TestRefusedBodyRedirectsCloseTheBodyOpenedForThem(t *testing.T) {
	t.Setenv("FILES_API_KEY", "")
	sites := newRedirectSites(t, func(sites *redirectSites, w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, sites.other.URL+"/sessions", http.StatusTemporaryRedirect)
	}, func(_ *redirectSites, w http.ResponseWriter, _ *http.Request) {
		answerJSON(w)
	})
	config := files_sdk.Config{APIKey: "api-key", EndpointOverride: sites.api.URL}.Init()
	params := lib.Params{Params: files_sdk.SessionCreateParams{Username: "user", Password: "secret"}}
	var opened, closed atomic.Int32

	response, err := files_sdk.CallRawAPI(&files_sdk.CallParams{
		Method: http.MethodPost,
		Config: config,
		Uri:    config.RootPath() + "/sessions",
		Params: params,
		RetryableBody: func() (io.Reader, error) {
			opened.Add(1)
			body, err := params.ToJSON()
			return &trackedBody{Reader: body, closed: &closed}, err
		},
	})
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	assert.Equal(t, http.StatusTemporaryRedirect, response.StatusCode)
	assert.Zero(t, sites.requestsTo(sites.other))
	// The probe for the length, the attempt's body and the body opened for the redirect.
	assert.Equal(t, int32(3), opened.Load())
	// The transport can close the attempt's body after the response arrives.
	assert.Eventually(t, func() bool { return closed.Load() == opened.Load() }, 5*time.Second, 10*time.Millisecond, "every opened body is closed")
}
