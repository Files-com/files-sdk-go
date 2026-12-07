package files_sdk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"

	"github.com/Files-com/files-sdk-go/v3/lib"
	"github.com/hashicorp/go-retryablehttp"
	"moul.io/http2curl/v2"
)

// Resource sends an API resource request, decodes its response into the resource
// entity, and closes the response body.
func Resource(config Config, resource lib.Resource, opt ...RequestResponseOption) error {
	out, err := resource.Out()
	if err != nil {
		return err
	}
	data, res, err := Call(resource.Method, config, out.Path, out.Values, opt...)
	defer lib.CloseBody(res)
	if err != nil {
		return err
	}
	if res.StatusCode == 204 {
		return err
	}

	return out.Entity.UnmarshalJSON(*data)
}

// Call sends an API request and returns its response bytes, HTTP response, and
// any transport, response-reading, or API error. The caller must close the response body.
func Call(method string, config Config, resource string, params lib.Values, opts ...RequestResponseOption) (*[]byte, *http.Response, error) {
	if attachments, ok := params.(attachmentValues); ok && attachments.HasJSONAttachments() {
		return callWithAttachments(method, config, resource, attachments, opts...)
	}
	defaultHeaders := &http.Header{}
	config.SetHeaders(defaultHeaders)
	callParams := &CallParams{
		Method:  method,
		Config:  config,
		Uri:     config.RootPath() + resource,
		Params:  params,
		Headers: defaultHeaders,
	}
	request, err := buildRequest(callParams)
	if err != nil {
		return nil, &http.Response{}, err
	}
	// In debug mode each response is logged as it arrives, including the ones the client retries and discards; the
	// final one is logged here only if the client did not log it.
	debug := config.InDebug()
	var logged *http.Response
	if debug && config.Client != nil && config.Client.HTTPClient != nil {
		config.Client = withResponseLogHook(config.Client, func(res *http.Response) {
			debugLogResponse(res, config)
			logged = res
		})
	}
	// The request is enrolled for lockout region mismatch routing once the request options have changed it, just
	// before it is sent.
	var region *regionOperation
	response, answered, err := wrapRequestOptions(config, request, func(req *http.Request) *http.Request {
		req, region = config.enrollRegionOperation(req, true)
		return req
	}, opts...)
	if err != nil {
		if !answered {
			err = region.terminalError(nil, err)
		}
		return nil, response, err
	}
	if debug && response != logged {
		debugLogResponse(response, config)
	}
	data, res, err := parseCallResponse(response, resource)
	return data, res, region.terminalError(response, err)
}

func parseCallResponse(response *http.Response, resource string) (*[]byte, *http.Response, error) {
	data, res, err := ParseResponse(response, resource)
	var responseError ResponseError
	ok := errors.As(err, &responseError)
	if ok {
		err = responseError
	}
	return data, res, err
}

// attachmentValues is implemented by lib.Params, the Values of generated
// requests, including those built from a map.
type attachmentValues interface {
	lib.Values
	HasJSONAttachments() bool
	PrepareJSON(ctx context.Context) (*lib.PreparedJSON, error)
}

// callWithAttachments is Call for a request with lib.JSONAttachment values. It
// reads the attachments before sending anything, stopping at the next read
// after the request context is done, and sends one JSON body whose length is
// known. Every attempt, including retries and redirects, reads the same
// prepared bytes from its own reader. A RequestOption can replace or wrap the
// body, setting Body, GetBody and ContentLength; that body is sent as Call
// sends any other body, except that its copy for retries is kept as the
// prepared content is, not in memory. The prepared content and any copy are
// removed when the call returns, but stay open for a body the HTTP transport
// is still sending until it closes it (and on Windows, where an open file
// cannot be removed, are removed only then); a failure to remove them when
// the call returns is returned only when the call otherwise succeeded.
func callWithAttachments(method string, config Config, resource string, params attachmentValues, opts ...RequestResponseOption) (data *[]byte, response *http.Response, err error) {
	if method == http.MethodGet || method == http.MethodHead || method == http.MethodDelete {
		return nil, &http.Response{}, fmt.Errorf("%s %s cannot send attachments: it has no request body", method, resource)
	}
	body, err := params.PrepareJSON(ContextOption(opts))
	if err != nil {
		return nil, &http.Response{}, err
	}
	defer func() {
		if closeErr := body.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("removing prepared attachment content: %w", closeErr)
		}
	}()

	headers := &http.Header{}
	config.SetHeaders(headers)
	request, err := http.NewRequest(method, config.RootPath()+resource, newReplayableBody(body))
	if err != nil {
		return nil, &http.Response{}, err
	}
	request.Header = *headers
	request.Header.Add("Content-Type", "application/json")
	request.ContentLength = body.Len()
	request.GetBody = func() (io.ReadCloser, error) {
		return newReplayableBody(body), nil
	}
	if config.InDebug() {
		debugLogWithoutBody(request, config, fmt.Sprintf("JSON body of %d bytes with attachments, not logged", body.Len()))
	}

	request, err = BuildRequest(request, opts...)
	if err != nil {
		return nil, &http.Response{}, err
	}
	// Enrolled for lockout region mismatch routing as Call's requests are; the sender's copies replay the body.
	request, region := config.enrollRegionOperation(request, true)
	// Log each response in debug mode as Call does; the sender's client copies these hooks.
	debug := config.InDebug()
	var logged *http.Response
	if debug && config.Client != nil && config.Client.HTTPClient != nil {
		config.Client = withResponseLogHook(config.Client, func(res *http.Response) {
			debugLogResponse(res, config)
			logged = res
		})
	}
	sender := config.newReplayableSender()
	defer func() {
		if closeErr := sender.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("removing the copy of the request body: %w", closeErr)
		}
	}()
	response, err = sender.Do(request)
	if err != nil {
		return nil, response, region.terminalError(nil, err)
	}
	response, err = BuildResponse(response, opts...)
	if err != nil {
		return nil, response, err
	}
	if debug && response != logged {
		debugLogResponse(response, config)
	}
	data, response, err = parseCallResponse(response, resource)
	return data, response, region.terminalError(response, err)
}

// ParseResponse checks res for API errors and reads its body. It does not close
// the body; the caller must close it, including when this function returns an error.
func ParseResponse(res *http.Response, resource string) (*[]byte, *http.Response, error) {
	defaultValue := make([]byte, 0)
	if res.StatusCode == 204 {
		return &defaultValue, res, nil
	}
	nonOkError := lib.NonOkErrorCustom(func(err error) error {
		return fmt.Errorf("%v - %w", resource, err)
	})

	if err := lib.ResponseErrors(res, APIError(), nonOkError); err != nil {
		return &defaultValue, res, err
	}
	data, err := io.ReadAll(res.Body)
	return &data, res, err
}

// CallParams describes a raw HTTP request, including its body, context, and retry client.
type CallParams struct {
	Method string
	Config Config
	Uri    string
	Params lib.Values
	BodyIo io.ReadCloser
	// RetryableBody builds a fresh body reader for retries.
	// Leave nil unless this request needs retryable streaming body support.
	RetryableBody retryablehttp.ReaderFunc
	// Client overrides the HTTP client for this raw request.
	// Leave nil to use the configured SDK client. A Client given here keeps its
	// own Backoff for CallRawAPI too, even when Config.APIBackoff is set.
	Client  *retryablehttp.Client
	Headers *http.Header
	context.Context
	// region is the operation CallRawAPI last sent these params as; see RelocatedAPIContext.
	region *regionOperation
}

// CallRaw sends a request without decoding the response. Client, when provided,
// overrides the configured retry client. The caller must close the response body.
// Returned URL errors redact the request URL in either debug mode; DEBUG diagnostics
// may contain the full URL. Retry entries above DEBUG redact URLs and credentials.
func CallRaw(params *CallParams) (*http.Response, error) {
	return callRaw(params, false)
}

// CallRawAPI sends params, a request to the Files.com API, as CallRaw does, except that a lockout region mismatch the
// API answers it with is recognized and, when allowed, followed to the host it names, as Call's requests are. The
// request's body is sent again only from RetryableBody, so a request with a body and no RetryableBody is not moved. A
// recognized mismatch that ends the call is returned as a *RegionMismatchError, beside the response when there is one,
// which the caller must still close. Afterwards, params.RelocatedAPIContext describes the answer the call returned when
// it came from a host the request was moved to.
func CallRawAPI(params *CallParams) (*http.Response, error) {
	response, err := callRaw(params, true)
	params.region.settle(response)
	return response, params.region.rawTerminal(response, err)
}

// callRaw is CallRaw, and CallRawAPI when api is set.
func callRaw(params *CallParams, api bool) (response *http.Response, err error) {
	// Nothing an earlier call with these params learned describes this one, even one that fails before it is sent.
	params.region = nil
	defer func() {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			if params.Config.InDebug() {
				params.Config.debugf("Transfer request failed: %v", err)
			}
			// Keep transport error types and cancellation checks without exposing the signed URL.
			err = &url.Error{Op: urlErr.Op, URL: "[redacted]", Err: urlErr.Err}
		}
	}()
	if params.Headers == nil {
		params.Headers = &http.Header{}
	}
	params.Config.SetUserAgentHeader(params.Headers)

	request, err := buildRequest(params)
	if err != nil {
		return &http.Response{}, err
	}
	retryableBody := params.RetryableBody
	if api {
		// Without RetryableBody, only a request that has no body can be sent again.
		replayable := retryableBody != nil || request.Body == nil || request.Body == http.NoBody
		// A raw request's redirects got the configuration's headers other than Files.com authentication again only when
		// it carried Files.com authentication, and still do.
		configHeaders := hasAuthHeaders(request.Header)
		request, params.region = params.Config.enrollRegionOperation(request, replayable)
		params.region.setConfigHeaders(configHeaders)
		if region, factory := params.region, retryableBody; region != nil && factory != nil {
			retryableBody = func() (io.Reader, error) {
				region.enter(regionPhaseOpening)
				return factory()
			}
		}
	}
	retryRequest := &retryablehttp.Request{Request: request}
	if retryableBody != nil {
		if err := retryRequest.SetBody(retryableBody); err != nil {
			return &http.Response{}, err
		}
	} else {
		retryRequest.Body = request.Body
	}
	client := params.Config.Client
	if params.Client != nil {
		client = params.Client
	}
	// An API request's redirects are scoped to its operation, whatever headers it carries.
	httpClient := client.HTTPClient
	if api || hasAuthHeaders(request.Header) {
		// Go copies custom headers to redirect targets, including other origins. Re-scope Files auth on each
		// redirect, as Config.Do does.
		client = params.Config.redirectSafeCopy(client)
		httpClient = client.HTTPClient
	} else {
		// Other requests, such as uploads to signed storage URLs, are redirected as net/http redirects them, without
		// the Referer.
		httpClient = withoutRedirectReferer(httpClient)
	}
	// retryablehttp includes complete request URLs in its transport logs. This request's copy of the client keeps
	// them to DEBUG entries without changing the shared client's logger.
	client = &retryablehttp.Client{
		HTTPClient:      httpClient,
		Logger:          params.Config.retryLogFor(client.Logger, request),
		RetryWaitMin:    client.RetryWaitMin,
		RetryWaitMax:    client.RetryWaitMax,
		RetryMax:        client.RetryMax,
		RequestLogHook:  client.RequestLogHook,
		ResponseLogHook: client.ResponseLogHook,
		CheckRetry:      client.CheckRetry,
		Backoff:         client.Backoff,
		ErrorHandler:    client.ErrorHandler,
		PrepareRetry:    client.PrepareRetry,
	}
	guardRetryableResponses(client, false)
	// A CallRawAPI request without its own Client takes Config.APIBackoff, when set, in place of the configured
	// client's Backoff, before its operation's hooks compose around it. A Client the params give keeps its own Backoff,
	// even Config.Client itself.
	if api && params.Client == nil && params.Config.APIBackoff != nil {
		client.Backoff = params.Config.APIBackoff
	}
	composeRegionClient(client, params.region)
	return client.Do(retryRequest)
}

func buildRequest(opts *CallParams) (*http.Request, error) {
	var bodyIsJson bool
	if opts.Headers == nil {
		opts.Headers = &http.Header{}
	}

	paramsInQuery := opts.Method == "GET" || opts.Method == "HEAD" || opts.Method == "DELETE"
	var requestBody io.Reader
	var multipartContentType string
	var err error
	if !paramsInQuery && opts.BodyIo == nil {
		// Parameters that set a file are sent as multipart/form-data; all others as JSON.
		requestBody, multipartContentType, err = lib.MultipartBody(opts.Params)
		if err != nil {
			return &http.Request{}, err
		}
		if requestBody == nil {
			bodyIsJson = true
			requestBody, err = opts.Params.ToJSON()
			if err != nil {
				return &http.Request{}, err
			}
		}
	}

	var req *http.Request
	if opts.Context != nil {
		req, err = http.NewRequestWithContext(opts.Context, opts.Method, opts.Uri, requestBody)
	} else {
		req, err = http.NewRequest(opts.Method, opts.Uri, requestBody)
	}

	if err != nil {
		return &http.Request{}, err
	}
	req.Header = *opts.Headers
	if req.Header.Get("Content-Length") != "" {
		c, _ := strconv.ParseInt(req.Header.Get("Content-Length"), 10, 64)
		req.ContentLength = c
	}

	if paramsInQuery {
		if opts.Params != nil {
			values, err := opts.Params.ToValues()
			if err != nil {
				return nil, err
			}
			req.URL.RawQuery = values.Encode()
		}
	} else if bodyIsJson {
		req.Header.Add("Content-Type", "application/json")
	} else if multipartContentType != "" {
		req.Header.Set("Content-Type", multipartContentType)
	} else if req.ContentLength != 0 {
		req.Body = opts.BodyIo
	}

	if opts.Config.InDebug() {
		defer debugLog(bodyIsJson, req, opts.Config, opts.Params)
	}
	return req, nil
}

func debugLog(bodyIsJson bool, req *http.Request, config Config, params lib.Values) {
	clonedReq := req.Clone(context.Background())
	clonedReq.Body = nil
	if bodyIsJson {
		jsonBody, err := params.ToJSON()
		if err != nil {
			panic(err)
		}
		clonedReq.Body = io.NopCloser(jsonBody)
	}
	command, err := http2curl.GetCurlCommand(clonedReq)
	if err != nil {
		panic(err)
	}
	config.debugf(" %v", command)
}

// withResponseLogHook returns a copy of client for a single call that passes each response it receives, including
// the ones it retries, to logResponse before the client's own ResponseLogHook, if any. The copy shares the client's
// HTTP client, policies and hooks, so the client itself is not changed.
func withResponseLogHook(client *retryablehttp.Client, logResponse func(*http.Response)) *retryablehttp.Client {
	supplied := client.ResponseLogHook
	hook := func(logger retryablehttp.Logger, res *http.Response) {
		logResponse(res)
		if supplied != nil {
			supplied(logger, res)
		}
	}
	return &retryablehttp.Client{
		HTTPClient:      client.HTTPClient,
		Logger:          client.Logger,
		RetryWaitMin:    client.RetryWaitMin,
		RetryWaitMax:    client.RetryWaitMax,
		RetryMax:        client.RetryMax,
		RequestLogHook:  client.RequestLogHook,
		ResponseLogHook: hook,
		CheckRetry:      client.CheckRetry,
		Backoff:         client.Backoff,
		ErrorHandler:    client.ErrorHandler,
		PrepareRetry:    client.PrepareRetry,
	}
}

// debugLogResponse logs the response status line, headers and body, the counterpart of debugLog for the request.
// The body is read here and put back with the same bytes and, if reading failed, the same error, so the caller
// reads what the original body gave; closing it still closes the original response body.
func debugLogResponse(res *http.Response, config Config) {
	if res == nil || res.Body == nil {
		return
	}
	head, err := httputil.DumpResponse(res, false)
	if err != nil {
		return
	}
	original := res.Body
	body, readErr := io.ReadAll(original)
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), readResult{readErr}), original}
	config.debugf(" %s%s", head, body)
	if readErr != nil {
		config.debugf(" reading the response body failed: %v", readErr)
	}
}

// readResult ends a put-back body the way the original body ended: with its read error, or io.EOF when it was
// read in full.
type readResult struct {
	err error
}

func (r readResult) Read([]byte) (int, error) {
	if r.err == nil {
		return 0, io.EOF
	}
	return 0, r.err
}

// debugLogWithoutBody logs req as a curl command, describing its body with
// note instead of including it.
func debugLogWithoutBody(req *http.Request, config Config, note string) {
	clonedReq := req.Clone(context.Background())
	clonedReq.Body = nil
	command, err := http2curl.GetCurlCommand(clonedReq)
	if err != nil {
		config.debugf(" request could not be logged: %v", err)
		return
	}
	config.debugf(" %v # %v", command, note)
}
