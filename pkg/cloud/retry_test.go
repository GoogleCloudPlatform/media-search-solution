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
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"syscall"
	"testing"
	"time"

	"google.golang.org/genai"
)

// fakeSleeper records the waits instead of sleeping.
type fakeSleeper struct {
	sleeps []time.Duration
}

func (s *fakeSleeper) sleep(_ context.Context, d time.Duration) error {
	s.sleeps = append(s.sleeps, d)
	return nil
}

// testPolicy uses the maximum jitter (rand returns n-1) so waits are predictable.
func testPolicy(s *fakeSleeper, budget time.Duration) RetryPolicy {
	return RetryPolicy{Initial: 5 * time.Second, Max: 20 * time.Second, Budget: budget,
		sleep: s.sleep, rand: func(n int64) int64 { return n - 1 }}
}

var (
	err429 = genai.APIError{Code: http.StatusTooManyRequests, Message: "resource exhausted"}
	err503 = &genai.APIError{Code: http.StatusServiceUnavailable, Message: "unavailable"}
	err400 = genai.APIError{Code: http.StatusBadRequest, Message: "bad request"}
)

func TestRetryable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "429", err: err429, want: true},
		{name: "503 pointer", err: err503, want: true},
		{name: "wrapped 429", err: fmt.Errorf("wrapped: %w", err429), want: true},
		{name: "400", err: err400, want: false},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: true},
		{name: "empty response", err: ErrEmptyResponse, want: true},
		{name: "connection reset", err: &url.Error{Op: "Post", URL: "https://example.com", Err: syscall.ECONNRESET}, want: true},
		{name: "unexpected EOF", err: fmt.Errorf("reading body: %w", io.ErrUnexpectedEOF), want: true},
		{name: "dial error", err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, want: true},
		{name: "408", err: genai.APIError{Code: http.StatusRequestTimeout}, want: true},
		{name: "connection refused", err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, want: true},
		{name: "transport timeout", err: &url.Error{Op: "Post", URL: "https://example.com", Err: context.DeadlineExceeded}, want: true},
		{name: "TLS certificate error", err: &url.Error{Op: "Post", URL: "https://example.com", Err: x509.UnknownAuthorityError{}}, want: false},
		{name: "unsupported URL scheme", err: &url.Error{Op: "Post", URL: "ftp://example.com", Err: errors.New("unsupported protocol scheme")}, want: false},
		{name: "cancelled", err: context.Canceled, want: false},
		{name: "cancelled transport", err: &url.Error{Op: "Post", URL: "https://example.com", Err: context.Canceled}, want: false},
		{name: "other", err: errors.New("other"), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Retryable(tc.err); got != tc.want {
				t.Errorf("Retryable(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestRetryPolicyDo(t *testing.T) {
	tests := []struct {
		name        string
		errs        []error // returned by successive calls; nil = success
		budget      time.Duration
		maxAttempts int
		wantErr     error
		wantCalls   int
		wantSleeps  []time.Duration
	}{
		{name: "success first try", errs: []error{nil}, budget: time.Minute, wantCalls: 1},
		{name: "429 then success", errs: []error{err429, nil}, budget: time.Minute, wantCalls: 2,
			wantSleeps: []time.Duration{5*time.Second - 1}},
		{name: "non-retryable error returned at once", errs: []error{err400}, budget: time.Minute, wantErr: err400, wantCalls: 1},
		{
			name: "waits double up to the cap", errs: []error{err429, err429, err429, err429, nil}, budget: time.Hour, wantCalls: 5,
			wantSleeps: []time.Duration{5*time.Second - 1, 10*time.Second - 1, 20*time.Second - 1, 20*time.Second - 1},
		},
		{
			// Waits ~5 s and ~10 s fit in 16 s; the next (~20 s) would exceed it, so the last error is returned.
			name: "gives up when the next wait would exceed the budget", errs: []error{err429, err429, err503, err429},
			budget: 16 * time.Second, wantErr: err503, wantCalls: 3,
			wantSleeps: []time.Duration{5*time.Second - 1, 10*time.Second - 1},
		},
		{name: "first wait (maximum jitter) longer than the budget: no retry", errs: []error{err429, nil}, budget: time.Second, wantErr: err429, wantCalls: 1},
		{
			// A call that times out after its own deadline still gets retried: only waits count against the budget.
			name: "timed-out calls are retried", errs: []error{context.DeadlineExceeded, context.DeadlineExceeded, nil},
			budget: 16 * time.Second, wantCalls: 3,
			wantSleeps: []time.Duration{5*time.Second - 1, 10*time.Second - 1},
		},
		{
			name: "stops after MaxAttempts", errs: []error{err429, err429, err503, nil}, budget: time.Hour, maxAttempts: 3,
			wantErr: err503, wantCalls: 3, wantSleeps: []time.Duration{5*time.Second - 1, 10*time.Second - 1},
		},
		{
			name: "network error then success", errs: []error{&url.Error{Op: "Post", URL: "u", Err: syscall.ECONNRESET}, nil},
			budget: time.Minute, wantCalls: 2, wantSleeps: []time.Duration{5*time.Second - 1},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &fakeSleeper{}
			p := testPolicy(s, tc.budget)
			p.MaxAttempts = tc.maxAttempts
			calls := 0
			err := p.Do(context.Background(), func(context.Context) error {
				calls++
				return tc.errs[calls-1]
			})
			// genai.APIError isn't comparable (it has a slice field), so compare messages.
			if fmt.Sprint(err) != fmt.Sprint(tc.wantErr) || calls != tc.wantCalls || !slices.Equal(s.sleeps, tc.wantSleeps) {
				t.Errorf("Do() = %v after %d calls, sleeps %v; want %v after %d calls, sleeps %v",
					err, calls, s.sleeps, tc.wantErr, tc.wantCalls, tc.wantSleeps)
			}
		})
	}
}

func TestPermanentAPIError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "400", err: err400, want: true},
		{name: "403 pointer", err: &genai.APIError{Code: http.StatusForbidden}, want: true},
		{name: "wrapped 400", err: fmt.Errorf("chunk: %w", err400), want: true},
		{name: "429", err: err429, want: false},
		{name: "503", err: err503, want: false},
		{name: "not an API error", err: io.ErrUnexpectedEOF, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := PermanentAPIError(tc.err); got != tc.want {
				t.Errorf("PermanentAPIError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestRetryPolicyDoContext(t *testing.T) {
	t.Run("cancelled before the first call", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		err := testPolicy(&fakeSleeper{}, time.Minute).Do(ctx, func(context.Context) error { calls++; return nil })
		if !errors.Is(err, context.Canceled) || calls != 0 {
			t.Errorf("Do(cancelled ctx) = %v after %d calls, want context.Canceled after 0 calls", err, calls)
		}
	})
	t.Run("cancelled during the backoff wait", func(t *testing.T) {
		p := testPolicy(&fakeSleeper{}, time.Minute)
		p.sleep = func(context.Context, time.Duration) error { return context.Canceled }
		calls := 0
		err := p.Do(context.Background(), func(context.Context) error { calls++; return err429 })
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Errorf("Do(sleep cancelled) = %v after %d calls, want context.Canceled after 1 call", err, calls)
		}
	})
	t.Run("caller deadline passed: its error, no retry", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
		defer cancel()
		calls := 0
		err := testPolicy(&fakeSleeper{}, time.Minute).Do(ctx, func(context.Context) error { calls++; return nil })
		if !errors.Is(err, context.DeadlineExceeded) || calls != 0 {
			t.Errorf("Do(expired ctx) = %v after %d calls, want context.DeadlineExceeded after 0 calls", err, calls)
		}
	})
	t.Run("cancelled during a call", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		err := testPolicy(&fakeSleeper{}, time.Minute).Do(ctx, func(context.Context) error {
			calls++
			cancel()
			return err429
		})
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Errorf("Do(ctx cancelled in call) = %v after %d calls, want context.Canceled after 1 call", err, calls)
		}
	})
}
