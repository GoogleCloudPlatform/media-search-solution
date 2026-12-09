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
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/genai"
)

// fakeClock records sleeps and advances time by them.
type fakeClock struct {
	t      time.Time
	sleeps []time.Duration
}

func (c *fakeClock) now() time.Time { return c.t }
func (c *fakeClock) sleep(_ context.Context, d time.Duration) error {
	c.sleeps = append(c.sleeps, d)
	c.t = c.t.Add(d)
	return nil
}

// testPolicy uses the maximum jitter (rand returns n-1) so waits are predictable.
func testPolicy(c *fakeClock, budget time.Duration) RetryPolicy {
	return RetryPolicy{Initial: 5 * time.Second, Max: 20 * time.Second, Budget: budget,
		now: c.now, sleep: c.sleep, rand: func(n int64) int64 { return n - 1 }}
}

var (
	err429 = genai.APIError{Code: 429, Message: "resource exhausted"}
	err503 = &genai.APIError{Code: 503, Message: "unavailable"}
	err400 = genai.APIError{Code: 400, Message: "bad request"}
)

func TestRetryable(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{err429, true},
		{err503, true},
		{fmt.Errorf("wrapped: %w", err429), true},
		{err400, false},
		{context.DeadlineExceeded, true},
		{ErrEmptyResponse, true},
		{context.Canceled, false},
		{errors.New("other"), false},
	}
	for _, tc := range tests {
		if got := Retryable(tc.err); got != tc.want {
			t.Errorf("Retryable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestRetryPolicyDo(t *testing.T) {
	const ms = time.Millisecond
	tests := []struct {
		name       string
		errs       []error // returned by successive calls; nil = success
		budget     time.Duration
		wantErr    error
		wantCalls  int
		wantSleeps []time.Duration
	}{
		{"success first try", []error{nil}, time.Minute, nil, 1, nil},
		{"429 then success", []error{err429, nil}, time.Minute, nil, 2, []time.Duration{5*time.Second - 1}},
		{"non-retryable error returned at once", []error{err400}, time.Minute, err400, 1, nil},
		{
			"waits double up to the cap", []error{err429, err429, err429, err429, nil}, time.Hour, nil, 5,
			[]time.Duration{5*time.Second - 1, 10*time.Second - 1, 20*time.Second - 1, 20*time.Second - 1},
		},
		{
			// Waits ~5 s and ~10 s fit in 16 s; the next (~20 s) would exceed it, so the last error is returned.
			"gives up when the next wait would exceed the budget", []error{err429, err429, err503, err429}, 16 * time.Second, err503, 3,
			[]time.Duration{5*time.Second - 1, 10*time.Second - 1},
		},
		{"zero budget: no retry", []error{err429, nil}, 1 * ms, err429, 1, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := &fakeClock{t: time.Unix(0, 0)}
			calls := 0
			err := testPolicy(clock, tc.budget).Do(context.Background(), func(context.Context) error {
				calls++
				return tc.errs[calls-1]
			})
			// genai.APIError isn't comparable (it has a slice field), so compare messages.
			if fmt.Sprint(err) != fmt.Sprint(tc.wantErr) || calls != tc.wantCalls || !slices.Equal(clock.sleeps, tc.wantSleeps) {
				t.Errorf("Do(%s) = %v after %d calls, sleeps %v; want %v after %d calls, sleeps %v",
					tc.name, err, calls, clock.sleeps, tc.wantErr, tc.wantCalls, tc.wantSleeps)
			}
		})
	}
}

func TestRetryPolicyStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := RetryPolicy{Initial: time.Second, Budget: time.Minute, rand: func(n int64) int64 { return n - 1 }}
	calls := 0
	err := p.Do(ctx, func(context.Context) error { calls++; return err429 })
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Errorf("Do(cancelled ctx) = %v after %d calls, want context.Canceled after 1 call", err, calls)
	}
}
