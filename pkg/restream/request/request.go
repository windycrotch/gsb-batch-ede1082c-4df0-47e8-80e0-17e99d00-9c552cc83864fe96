package request

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"time"
)

var (
	// DefaultMaxRetries is the number of retries performed after the initial
	// attempt when a request keeps failing. A request is therefore attempted
	// at most DefaultMaxRetries+1 times before the caller receives an error.
	DefaultMaxRetries = 5

	// DefaultRetryDelay is the wait between two attempts of the same request.
	DefaultRetryDelay = time.Second
)

type Request struct {
	client     *http.Client
	userAgent  string
	maxRetries int
	retryDelay time.Duration
}

func New(userAgent string) Request {
	return Request{
		client:     &http.Client{},
		userAgent:  userAgent,
		maxRetries: DefaultMaxRetries,
		retryDelay: DefaultRetryDelay,
	}
}

// WithRetryPolicy returns a copy of the request configured with a different
// retry budget. It is mostly useful for tests that need to exercise the
// exhaustion path without waiting for the production defaults.
func (r Request) WithRetryPolicy(maxRetries int, retryDelay time.Duration) Request {
	if maxRetries < 0 {
		maxRetries = 0
	}
	if retryDelay < 0 {
		retryDelay = 0
	}
	r.maxRetries = maxRetries
	r.retryDelay = retryDelay
	return r
}

// Do performs a GET request for requestURL.
//
// Transient failures (transport errors, 5xx responses, 408 and 429) are
// retried a bounded number of times. Once the budget is exhausted an error is
// returned so the caller can terminate the playback session instead of
// retrying forever. Non-transient HTTP failures (for example 403 or 404) are
// returned immediately. Waiting between attempts is cancellable through ctx.
func (r Request) Do(ctx context.Context, requestURL string) (*http.Response, error) {
	maxRetries := r.maxRetries
	if maxRetries < 0 {
		maxRetries = 0
	}

	var lastErr error
	attempts := 0

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("request to %s aborted: %w", requestURL, err)
		}

		attempts++

		response, err := r.attemptRequest(ctx, requestURL)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("request to %s aborted: %w", requestURL, ctxErr)
			}

			lastErr = err
			log.Printf("request to %s failed with error %v (attempt %d/%d)", requestURL, err, attempts, maxRetries+1)
		} else if response.StatusCode < http.StatusBadRequest {
			return response, nil
		} else {
			statusCode := response.StatusCode
			drainAndClose(response)

			lastErr = fmt.Errorf("status code %d", statusCode)

			if !retryableStatus(statusCode) {
				return nil, fmt.Errorf("request to %s failed with status code %d", requestURL, statusCode)
			}

			log.Printf("request to %s failed with status code %d (attempt %d/%d)", requestURL, statusCode, attempts, maxRetries+1)
		}

		if attempt == maxRetries {
			break
		}

		if err := wait(ctx, r.retryDelay); err != nil {
			return nil, fmt.Errorf("request to %s aborted while waiting to retry: %w", requestURL, err)
		}
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("unknown error")
	}

	return nil, fmt.Errorf("request to %s failed after %d attempts: %w", requestURL, attempts, lastErr)
}

func retryableStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	}

	return statusCode >= http.StatusInternalServerError && statusCode <= 599
}

func drainAndClose(response *http.Response) {
	if response.Body == nil {
		return
	}

	// Drain a small amount of the body so the underlying connection can be
	// reused, then close it. The body of an error response is not used.
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	_ = response.Body.Close()
}

func wait(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (r Request) attemptRequest(context context.Context, requestURL string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(context, "GET", requestURL, nil)
	if err != nil {
		return nil, fmt.Errorf("error creating request: %w", err)
	}
	request.Header.Add("User-Agent", r.userAgent)
	request.Header.Add("Accept-Encoding", "gzip")

	response, err := r.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", err)
	}

	if response.Header.Get("Content-Encoding") == "gzip" {
		reader, err := gzip.NewReader(response.Body)
		if err != nil {
			drainAndClose(response)
			return nil, fmt.Errorf("failed to create gzip reader: %w", err)
		}
		response.Body = reader
	}

	return response, nil
}

func (r Request) ResolveReference(uri string, referenceURL *url.URL) (*url.URL, error) {
	parsedURI, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("cannot parse segment uri %s: %w", uri, err)
	}

	return referenceURL.ResolveReference(parsedURI), nil
}
