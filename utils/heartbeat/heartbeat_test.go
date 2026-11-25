// Copyright 2015-2026 Bleemeo
//
// bleemeo.com an infrastructure monitoring solution in the Cloud
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package heartbeat

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

//nolint:gochecknoglobals
var t0 = time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)

// tickUntil records a tick every tick interval from start (included) to end
// (excluded), and returns end.
func tickUntil(h *Heartbeat, start time.Time, end time.Time) time.Time {
	for now := start; now.Before(end); now = now.Add(tickInterval) {
		h.record(now)
	}

	return end
}

func TestRegularTicks(t *testing.T) {
	h := New()

	now := tickUntil(h, t0, t0.Add(10*time.Minute))
	h.record(now)

	if got := h.maxDelaySince(t0, now); got != 0 {
		t.Errorf("maxDelaySince(t0) = %v, want 0", got)
	}

	history := h.History()
	if len(history) != 11 {
		t.Fatalf("len(History()) = %d, want 11", len(history))
	}

	for i, bucket := range history {
		wantFirstTick := t0.Add(time.Duration(i) * time.Minute)
		if !bucket.FirstTick.Equal(wantFirstTick) || bucket.MaxDelay != 0 {
			t.Errorf("History()[%d] = %+v, want first tick %v and no delay", i, bucket, wantFirstTick)
		}
	}
}

// TestMinutesFromFirstTick checks that minutes are counted from the first tick,
// not aligned on the wall clock, and that FirstTick is when the first tick of
// the minute ran.
func TestMinutesFromFirstTick(t *testing.T) {
	h := New()

	first := t0.Add(30 * time.Second)

	// The first minute is 10:00:30 to 10:01:30: ticks until 10:01:15, then an
	// 8 s delay at 10:01:28.
	tickUntil(h, first, first.Add(50*time.Second))
	h.record(first.Add(58 * time.Second))

	// The second minute starts at 10:01:30; its first tick runs at 10:01:31.
	now := tickUntil(h, first.Add(time.Minute+time.Second), first.Add(2*time.Minute))

	history := h.History()
	if len(history) != 2 {
		t.Fatalf("len(History()) = %d, want 2", len(history))
	}

	if !history[0].FirstTick.Equal(first) || history[0].MaxDelay != 8*time.Second {
		t.Errorf("History()[0] = %+v, want first tick %v and delay 8s", history[0], first)
	}

	wantFirstTick := first.Add(time.Minute + time.Second)
	if !history[1].FirstTick.Equal(wantFirstTick) || history[1].MaxDelay != 0 {
		t.Errorf("History()[1] = %+v, want first tick %v and no delay", history[1], wantFirstTick)
	}

	tests := []struct {
		name  string
		since time.Time
		want  time.Duration
	}{
		{name: "since the end of the first minute", since: first.Add(time.Minute - time.Second), want: 8 * time.Second},
		// 10:02:00 is in the minute starting at 10:01:30.
		{name: "since the second minute", since: t0.Add(2 * time.Minute), want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := h.maxDelaySince(tt.since, now); got != tt.want {
				t.Errorf("maxDelaySince(%v) = %v, want %v", tt.since, got, tt.want)
			}
		})
	}
}

// TestBucketKeepsMonotonic checks that the end of a minute keeps the monotonic
// clock reading of time.Now, so MaxDelaySince isn't affected by a change of the
// wall clock.
func TestBucketKeepsMonotonic(t *testing.T) {
	h := New()

	start := time.Now()
	h.record(start)
	h.record(start.Add(2 * time.Minute))

	for i := range h.count {
		bucket := h.buckets[(h.oldest+i)%historySize]

		// time.Time.String shows the monotonic clock reading as "m=±<value>".
		if !strings.Contains(bucket.end.String(), " m=") {
			t.Errorf("bucket %d ends at %s, want a monotonic clock reading", i, bucket.end)
		}
	}
}

func TestFirstTickHasNoDelay(t *testing.T) {
	h := New()

	h.record(t0)

	if got := h.maxDelaySince(t0, t0); got != 0 {
		t.Errorf("maxDelaySince() = %v, want 0", got)
	}
}

func TestLateTick(t *testing.T) {
	h := New()

	// Glouton is frozen from 10:05 to 10:45.
	beforeGap := tickUntil(h, t0, t0.Add(5*time.Minute))
	h.record(beforeGap)

	afterGap := beforeGap.Add(40 * time.Minute)
	h.record(afterGap)

	end := tickUntil(h, afterGap.Add(tickInterval), afterGap.Add(5*time.Minute))
	h.record(end)

	wantDelay := 40*time.Minute - tickInterval

	tests := []struct {
		name  string
		since time.Time
		want  time.Duration
	}{
		{name: "since the start", since: t0, want: wantDelay},
		{name: "since just before the gap", since: beforeGap.Add(-time.Second), want: wantDelay},
		{name: "since the minute that ends the gap", since: afterGap, want: wantDelay},
		{name: "since the minute after the gap", since: afterGap.Add(time.Minute), want: 0},
		{name: "since before the history", since: t0.Add(-24 * time.Hour), want: wantDelay},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := h.maxDelaySince(tt.since, end); got != tt.want {
				t.Errorf("maxDelaySince(%v) = %v, want %v", tt.since, got, tt.want)
			}
		})
	}

	history := h.History()
	// 10:00 to 10:05, then 10:45 to 10:50: the frozen minutes have no bucket.
	if len(history) != 12 {
		t.Fatalf("len(History()) = %d, want 12", len(history))
	}

	gapBucket := history[6]
	if !gapBucket.FirstTick.Equal(afterGap) || gapBucket.MaxDelay != wantDelay {
		t.Errorf("History()[6] = %+v, want first tick %v and delay %v", gapBucket, afterGap, wantDelay)
	}
}

func TestOngoingDelay(t *testing.T) {
	h := New()

	last := tickUntil(h, t0, t0.Add(5*time.Minute))
	h.record(last)

	// No tick for 2 minutes: the tick due one tick interval after the last
	// one is late by 2 minutes minus the tick interval.
	now := last.Add(2 * time.Minute)
	want := 2*time.Minute - tickInterval

	if got := h.maxDelaySince(now, now); got != want {
		t.Errorf("maxDelaySince() = %v, want %v", got, want)
	}
}

func TestHistoryWraps(t *testing.T) {
	h := New()

	// A 30 s delay at 10:00, then 4 hours of regular ticks.
	h.record(t0)
	h.record(t0.Add(30*time.Second + tickInterval))

	end := tickUntil(h, t0.Add(30*time.Second+2*tickInterval), t0.Add(4*time.Hour))
	h.record(end)

	history := h.History()
	if len(history) != historySize {
		t.Fatalf("len(History()) = %d, want %d", len(history), historySize)
	}

	wantOldest := end.Truncate(time.Minute).Add(-(historySize - 1) * time.Minute)
	if !history[0].FirstTick.Equal(wantOldest) {
		t.Errorf("oldest bucket first tick at %v, want %v", history[0].FirstTick, wantOldest)
	}

	if !history[historySize-1].FirstTick.Equal(end.Truncate(time.Minute)) {
		t.Errorf("newest bucket first tick at %v, want %v", history[historySize-1].FirstTick, end.Truncate(time.Minute))
	}

	for i := 1; i < len(history); i++ {
		if !history[i].FirstTick.Equal(history[i-1].FirstTick.Add(time.Minute)) {
			t.Fatalf("History()[%d] first tick at %v, want %v", i, history[i].FirstTick, history[i-1].FirstTick.Add(time.Minute))
		}
	}

	// The 30 s delay of 10:00 is out of the history.
	if got := h.maxDelaySince(t0, end); got != 0 {
		t.Errorf("maxDelaySince(t0) = %v, want 0", got)
	}
}

func TestRunStops(t *testing.T) {
	h := New()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)

	go func() {
		done <- h.Run(ctx)
	}()

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run() = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run() didn't return after the context was canceled")
	}

	if len(h.History()) != 1 {
		t.Errorf("len(History()) = %d, want 1 (the first tick)", len(h.History()))
	}
}

func TestConcurrentAccess(t *testing.T) {
	h := New()

	var wg sync.WaitGroup

	wg.Go(func() {
		tickUntil(h, t0, t0.Add(time.Hour))
	})

	wg.Go(func() {
		for range 1000 {
			_ = h.maxDelaySince(t0, t0.Add(time.Hour))
			_ = h.History()
		}
	})

	wg.Wait()
}
