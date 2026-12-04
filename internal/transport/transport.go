package transport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/renja-g/RiftRelay/internal/httputil"
)

const (
	defaultDialTimeout           = 5 * time.Second
	defaultDialKeepAlive         = 30 * time.Second
	defaultMaxIdleConns          = 512
	defaultMaxIdleConnsPerHost   = 256
	defaultIdleConnTimeout       = 90 * time.Second
	defaultTLSHandshakeTimeout   = 10 * time.Second
	defaultExpectContinueTimeout = 1 * time.Second
	defaultResponseHeaderTimeout = 15 * time.Second
)

func New() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   defaultDialTimeout,
		KeepAlive: defaultDialKeepAlive,
	}

	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          defaultMaxIdleConns,
		MaxIdleConnsPerHost:   defaultMaxIdleConnsPerHost,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       defaultIdleConnTimeout,
		TLSHandshakeTimeout:   defaultTLSHandshakeTimeout,
		ExpectContinueTimeout: defaultExpectContinueTimeout,
		ResponseHeaderTimeout: defaultResponseHeaderTimeout,
	}
}

func WithRequestTimeout(base http.RoundTripper, timeout time.Duration) http.RoundTripper {
	if timeout <= 0 {
		return base
	}
	return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		resp, err := base.RoundTrip(r.Clone(ctx))
		if err != nil {
			cancel()
			return nil, err
		}
		if resp.Body == nil {
			cancel()
			return resp, nil
		}

		resp.Body = &cancelOnCloseBody{
			ReadCloser: resp.Body,
			cancel:     cancel,
		}
		return resp, nil
	})
}

// RetryHooks keep a retried 429 inside the caller's admission control.
type RetryHooks struct {
	// Observe receives each retryable 429 response before the wait begins.
	Observe func(*http.Request, *http.Response)
	// Admit runs after the wait and must succeed before the request is sent again.
	// When it fails, the 429 response is returned instead.
	Admit func(*http.Request) error
}

func WithRetryAfter429(base http.RoundTripper, maxRetries int, hooks RetryHooks) http.RoundTripper {
	if maxRetries <= 0 {
		return base
	}

	return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		canRetryBody := canReplayRequestBody(r)

		for attempt := 0; ; attempt++ {
			req := r
			if attempt > 0 {
				clonedReq, err := cloneRequestForRetry(r)
				if err != nil {
					return nil, err
				}
				req = clonedReq
			}

			resp, err := base.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			if resp.StatusCode != http.StatusTooManyRequests || attempt >= maxRetries || !canRetryBody {
				return resp, nil
			}

			waitFor, ok := httputil.ParseRetryAfter(resp.Header.Get("Retry-After"))
			if !ok {
				return resp, nil
			}
			if hooks.Observe != nil {
				hooks.Observe(req, resp)
			}
			if err := bufferBody(resp); err != nil {
				return nil, err
			}

			if waitFor > 0 {
				timer := time.NewTimer(waitFor)
				select {
				case <-timer.C:
				case <-r.Context().Done():
					timer.Stop()
					return nil, r.Context().Err()
				}
			}
			if hooks.Admit != nil {
				if err := hooks.Admit(r); err != nil {
					if ctxErr := r.Context().Err(); ctxErr != nil {
						return nil, ctxErr
					}
					return resp, nil
				}
			}
		}
	})
}

// bufferBody frees the upstream connection while the response waits to be
// either discarded by a retry or returned when the retry is not admitted.
func bufferBody(resp *http.Response) error {
	if resp.Body == nil || resp.Body == http.NoBody {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("read 429 body: %w", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel     context.CancelFunc
	cancelOnce sync.Once
}

func (b *cancelOnCloseBody) Close() error {
	b.cancelOnce.Do(b.cancel)
	return b.ReadCloser.Close()
}

func canReplayRequestBody(r *http.Request) bool {
	return r.Body == nil || r.Body == http.NoBody || r.GetBody != nil
}

func cloneRequestForRetry(r *http.Request) (*http.Request, error) {
	cloned := r.Clone(r.Context())
	if r.GetBody == nil {
		return cloned, nil
	}

	body, err := r.GetBody()
	if err != nil {
		return nil, fmt.Errorf("clone request body: %w", err)
	}
	cloned.Body = body
	return cloned, nil
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}
