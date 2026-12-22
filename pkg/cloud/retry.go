// Copyright 2026 Google, LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cloud

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"syscall"
	"time"

	"google.golang.org/genai"
)

// Default retry settings, used for zero-valued RetryPolicy fields.
const (
	defaultInitialWait = 5 * time.Second
	defaultMaxWait     = 2 * time.Minute
	defaultWaitBudget  = 5 * time.Minute
	defaultMaxAttempts = 10
)

// RetryPolicy is capped exponential backoff with full jitter. The zero value of
// each field selects its default.
type RetryPolicy struct {
	Initial time.Duration // first maximum wait (default 5 s)
	Max     time.Duration // cap on the maximum wait (default 2 min)
	// Budget caps the total time spent waiting between attempts (default 5 min).
	// Time spent inside calls doesn't count, so a call that times out is still
	// retried.
	Budget time.Duration
	// MaxAttempts caps the number of calls (default 10), which bounds the total
	// time when calls are slow.
	MaxAttempts int

	// Test hooks.
	sleep func(context.Context, time.Duration) error
	rand  func(int64) int64
}

func (p RetryPolicy) withDefaults() RetryPolicy {
	if p.Initial <= 0 {
		p.Initial = defaultInitialWait
	}
	if p.Max <= 0 {
		p.Max = defaultMaxWait
	}
	if p.Budget <= 0 {
		p.Budget = defaultWaitBudget
	}
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = defaultMaxAttempts
	}
	if p.sleep == nil {
		p.sleep = sleepCtx
	}
	if p.rand == nil {
		p.rand = rand.Int64N
	}
	return p
}

// Do calls fn until it succeeds or returns an error that isn't Retryable.
// Before each retry it waits a random time in [0, wait) and then doubles wait,
// up to Max. It stops when the next wait would take the total waiting time past
// Budget, or after MaxAttempts calls, and returns fn's last error. If ctx is
// done, it returns ctx.Err() instead.
func (p RetryPolicy) Do(ctx context.Context, fn func(context.Context) error) error {
	p = p.withDefaults()
	var waited time.Duration
	wait := p.Initial
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn(ctx)
		if err == nil || !Retryable(err) {
			return err
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr // the caller's deadline or cancellation, not the call's own timeout
		}
		d := time.Duration(p.rand(int64(wait))) // full jitter in [0, wait)
		if attempt >= p.MaxAttempts || waited+d > p.Budget {
			return err
		}
		if serr := p.sleep(ctx, d); serr != nil {
			return serr
		}
		waited += d
		wait = min(2*wait, p.Max)
	}
}

// Retryable reports whether err is worth retrying: HTTP 408, 429 or 5xx, a
// timeout, a network error (dial or read failure, connection reset or refused,
// unexpected EOF) or ErrEmptyResponse. Cancellation, deterministic safety
// blocks (ErrSafetyBlocked), and permanent transport errors (for example a TLS
// certificate error or a malformed URL) are not.
func Retryable(err error) bool {
	if errors.Is(err, ErrSafetyBlocked) {
		return false
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return retryableCode(apiErr.Code)
	}
	var apiErrPtr *genai.APIError
	if errors.As(err, &apiErrPtr) {
		return retryableCode(apiErrPtr.Code)
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	var opErr *net.OpError // dial, read or write failure on the connection
	if errors.As(err, &opErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrEmptyResponse)
}

// PermanentAPIError reports whether err is an API error that retrying can't
// fix, such as HTTP 400 (invalid request) or 403.
func PermanentAPIError(err error) bool {
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return !retryableCode(apiErr.Code)
	}
	var apiErrPtr *genai.APIError
	if errors.As(err, &apiErrPtr) {
		return !retryableCode(apiErrPtr.Code)
	}
	return false
}

func retryableCode(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
}

// ErrEmptyResponse marks a successful call that returned no usable content; it is retried.
var ErrEmptyResponse = errors.New("empty response from model")

// ErrSafetyBlocked marks a deterministic safety/policy block that must not be retried.
var ErrSafetyBlocked = errors.New("response blocked by model safety policy")

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
