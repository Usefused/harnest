// Package llm implements native streaming HTTP clients for OpenAI, Anthropic, and Gemini model APIs.
package llm

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// HTTPStatusError represents a non-2xx HTTP response returned by an upstream model provider.
type HTTPStatusError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

// Error formats the HTTP status error cleanly for callers and logs.
func (e *HTTPStatusError) Error() string {
	// Include body snippet when available to aid debugging upstream rejections.
	if e.Body != "" {
		return fmt.Sprintf("llm HTTP %d: %s", e.StatusCode, e.Body)
	}
	return fmt.Sprintf("llm HTTP %d", e.StatusCode)
}

// Retryable reports whether the status code qualifies for transient exponential backoff.
func (e *HTTPStatusError) Retryable() bool {
	// Retry rate-limit (429) and server-side transient errors (5xx).
	return e.StatusCode == http.StatusTooManyRequests || (e.StatusCode >= 500 && e.StatusCode < 600)
}

// doWithRetry executes an HTTP request builder expecting an SSE stream, retrying on 429/5xx.
func doWithRetry(ctx context.Context, hc *http.Client, cfg ModelConfig, buildReq func() (*http.Request, error)) (*http.Response, error) {
	return doWithRetryMode(ctx, hc, cfg, buildReq, true)
}

// doJSONWithRetry executes an HTTP request builder that accepts JSON 2xx bodies, retrying on 429/5xx.
func doJSONWithRetry(ctx context.Context, hc *http.Client, cfg ModelConfig, buildReq func() (*http.Request, error)) (*http.Response, error) {
	return doWithRetryMode(ctx, hc, cfg, buildReq, false)
}

// doWithRetryMode executes an HTTP request builder with exponential backoff and jitter on 429/5xx.
func doWithRetryMode(ctx context.Context, hc *http.Client, cfg ModelConfig, buildReq func() (*http.Request, error), expectSSE bool) (*http.Response, error) {
	attempts := cfg.MaxAttempts
	// Enforce at least one attempt regardless of caller configuration.
	if attempts < 1 {
		attempts = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		resp, err, retryAfter := runSingleAttempt(ctx, hc, buildReq, expectSSE)
		// Return immediately when the HTTP response opened successfully.
		if err == nil {
			return resp, nil
		}
		// Stop retrying on permanent errors or once the final attempt is exhausted.
		if !isRetryableError(err) || attempt+1 >= attempts {
			return nil, err
		}
		// Abort backoff wait early if the request context is cancelled.
		if waitErr := sleepBackoff(ctx, attempt, cfg.InitialBackoff, retryAfter); waitErr != nil {
			return nil, waitErr
		}
	}
	return nil, fmt.Errorf("llm request exhausted %d attempts", attempts)
}

const maxRetryDelay = 30 * time.Second

// runSingleAttempt builds and sends one HTTP request, converting non-2xx or unexpected JSON bodies into errors.
func runSingleAttempt(ctx context.Context, hc *http.Client, buildReq func() (*http.Request, error), expectSSE bool) (*http.Response, error, time.Duration) {
	req, err := buildReq()
	// Propagate request construction failures immediately without retrying.
	if err != nil {
		return nil, err, 0
	}
	resp, err := hc.Do(req.WithContext(ctx))
	// Propagate network or context errors cleanly.
	if err != nil {
		return nil, err, 0
	}
	// Accept 2xx responses unless an SSE endpoint returned a non-SSE JSON error body with HTTP 200.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if expectSSE {
			if err := detectJSONErrorResponse(resp); err != nil {
				return nil, err, 0
			}
		}
		return resp, nil, 0
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
	return nil, &HTTPStatusError{
		StatusCode: resp.StatusCode,
		Body:       strings.TrimSpace(string(bodyBytes)),
		RetryAfter: retryAfter,
	}, retryAfter
}

// detectJSONErrorResponse surfaces non-SSE JSON bodies returned with HTTP 200 as explicit errors.
func detectJSONErrorResponse(resp *http.Response) error {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	// Only intercept explicit JSON responses that are not SSE streams.
	if !strings.Contains(ct, "application/json") || strings.Contains(ct, "text/event-stream") {
		return nil
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	snippet := strings.TrimSpace(string(bodyBytes))
	return fmt.Errorf("llm expected SSE stream but received JSON (HTTP %d): %s", resp.StatusCode, snippet)
}

// isRetryableError determines whether an attempt failure warrants backoff retry.
func isRetryableError(err error) bool {
	statusErr, ok := err.(*HTTPStatusError)
	// Non-HTTP errors (e.g. context cancellation or local build failures) are not retried here.
	if !ok {
		return false
	}
	return statusErr.Retryable()
}

// parseRetryAfter interprets integer seconds or HTTP-date values from Retry-After, clamped to maxRetryDelay.
func parseRetryAfter(val string) time.Duration {
	trimmed := strings.TrimSpace(val)
	// Ignore absent headers and fall back to computed exponential backoff.
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs <= 0 {
			return 0
		}
		return clampDelay(time.Duration(secs) * time.Second)
	}
	// Support RFC 7231 HTTP-date Retry-After headers when upstream sends a timestamp.
	if when, err := http.ParseTime(trimmed); err == nil {
		delta := time.Until(when)
		if delta <= 0 {
			return 0
		}
		return clampDelay(delta)
	}
	return 0
}

// clampDelay caps retry sleep intervals to maxRetryDelay so runaway shifts or headers cannot stall requests.
func clampDelay(d time.Duration) time.Duration {
	if d > maxRetryDelay {
		return maxRetryDelay
	}
	return d
}

// sleepBackoff pauses for clamped exponential backoff plus jitter, or returns ctx.Err() if cancelled.
func sleepBackoff(ctx context.Context, attempt int, initialMs int, retryAfter time.Duration) error {
	delay := clampDelay(retryAfter)
	// Compute jittered exponential delay when server did not dictate Retry-After.
	if delay <= 0 {
		base := clampDelay(time.Duration(initialMs) * time.Millisecond)
		shift := attempt
		// Cap shift exponent to avoid signed int64 overflow on high retry counts.
		if shift > 10 {
			shift = 10
		}
		backoff := clampDelay(base << uint(shift))
		jitter := computeJitter(backoff)
		delay = clampDelay(backoff + jitter)
	}
	// Skip timer allocation when configured backoff resolves to zero.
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

// computeJitter generates up to 25% positive jitter to avoid synchronized retry storms.
func computeJitter(backoff time.Duration) time.Duration {
	quarter := int64(backoff / 4)
	// Return zero jitter for sub-4ns backoffs to prevent rand panic.
	if quarter <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(quarter))
}
