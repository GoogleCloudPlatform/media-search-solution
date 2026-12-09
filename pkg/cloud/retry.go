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
	"math/rand/v2"
	"net/http"
	"time"

	"google.golang.org/genai"
)

// RetryPolicy is capped exponential backoff with full jitter, bounded by a
// total time budget. The zero value of each field selects the default.
type RetryPolicy struct {
	Initial time.Duration // first maximum wait (default 5 s)
	Max     time.Duration // cap on the maximum wait (default 2 min)
	Budget  time.Duration // give up when the next wait would end after this (default 5 min)

	// Test hooks.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error
	rand  func(int64) int64
}

// DefaultRetryPolicy is used for every Gemini call.
var DefaultRetryPolicy = RetryPolicy{Initial: 5 * time.Second, Max: 2 * time.Minute, Budget: 5 * time.Minute}

// Retry runs fn with DefaultRetryPolicy.
func Retry(ctx context.Context, fn func(context.Context) error) error {
	return DefaultRetryPolicy.Do(ctx, fn)
}

// Do runs fn until it succeeds, returns a non-retryable error, or the budget
// would be exceeded by the next wait. It returns the last error.
func (p RetryPolicy) Do(ctx context.Context, fn func(context.Context) error) error {
	initial, maxWait, budget := p.Initial, p.Max, p.Budget
	if initial <= 0 {
		initial = 5 * time.Second
	}
	if maxWait <= 0 {
		maxWait = 2 * time.Minute
	}
	if budget <= 0 {
		budget = 5 * time.Minute
	}
	now, sleep, rnd := p.now, p.sleep, p.rand
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	if rnd == nil {
		rnd = rand.Int64N
	}
	deadline, wait := now().Add(budget), initial
	for {
		err := fn(ctx)
		if err == nil || !Retryable(err) {
			return err
		}
		d := time.Duration(rnd(int64(wait))) // full jitter in [0, wait)
		if now().Add(d).After(deadline) {
			return err
		}
		if serr := sleep(ctx, d); serr != nil {
			return serr
		}
		wait = min(2*wait, maxWait)
	}
}

// Retryable reports whether err is worth retrying: HTTP 429, 5xx, or a timeout.
func Retryable(err error) bool {
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code == http.StatusTooManyRequests || apiErr.Code >= 500
	}
	var apiErrPtr *genai.APIError
	if errors.As(err, &apiErrPtr) {
		return apiErrPtr.Code == http.StatusTooManyRequests || apiErrPtr.Code >= 500
	}
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrEmptyResponse)
}

// ErrEmptyResponse marks a successful call that returned no usable content; it is retried.
var ErrEmptyResponse = errors.New("empty response from model")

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
