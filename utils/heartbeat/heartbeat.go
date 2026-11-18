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

// Package heartbeat measures how late a goroutine is scheduled.
//
// A Heartbeat ticks every second and records, for each tick, how much later
// than expected it ran. It keeps the maximum delay of each minute for the last
// three hours.
// It takes no lock shared with other components and doesn't log.
package heartbeat

import (
	"context"
	"sync"
	"time"
)

const (
	tickInterval   = time.Second
	bucketDuration = time.Minute
	historySize    = 180
)

// Bucket is the maximum delay of the ticks recorded during one minute.
type Bucket struct {
	Start    time.Time
	MaxDelay time.Duration
}

// Heartbeat records the scheduling delays of its ticks.
type Heartbeat struct {
	l sync.Mutex

	previous time.Time
	// buckets is a ring buffer: buckets[first] is the oldest bucket, count
	// the number of buckets used. Minutes without any tick have no bucket.
	buckets [historySize]Bucket
	first   int
	count   int
}

// New returns a Heartbeat. Run must be called for it to record delays.
func New() *Heartbeat {
	return &Heartbeat{}
}

// Run ticks every second until ctx is done.
func (h *Heartbeat) Run(ctx context.Context) error {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	h.record(time.Now())

	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return nil
		}

		h.record(time.Now())
	}
}

// record records a tick that ran at now. The delay is the time elapsed since
// the previous tick minus the tick interval, and goes in the bucket of now.
func (h *Heartbeat) record(now time.Time) {
	h.l.Lock()
	defer h.l.Unlock()

	var delay time.Duration

	if !h.previous.IsZero() {
		delay = max(now.Sub(h.previous)-tickInterval, 0)
	}

	h.previous = now

	start := now.Truncate(bucketDuration)

	if h.count > 0 {
		last := &h.buckets[(h.first+h.count-1)%historySize]

		if last.Start.Equal(start) {
			last.MaxDelay = max(last.MaxDelay, delay)

			return
		}
	}

	if h.count < historySize {
		h.buckets[(h.first+h.count)%historySize] = Bucket{Start: start, MaxDelay: delay}
		h.count++

		return
	}

	h.buckets[h.first] = Bucket{Start: start, MaxDelay: delay}
	h.first = (h.first + 1) % historySize
}

// MaxDelaySince returns the maximum delay recorded in the minutes from the one
// containing t to now, and the delay of the tick that is late right now.
// When t is older than the history, it covers the whole history.
func (h *Heartbeat) MaxDelaySince(t time.Time) time.Duration {
	return h.maxDelaySince(t, time.Now())
}

func (h *Heartbeat) maxDelaySince(t time.Time, now time.Time) time.Duration {
	h.l.Lock()
	defer h.l.Unlock()

	var result time.Duration

	if !h.previous.IsZero() {
		result = max(now.Sub(h.previous)-tickInterval, 0)
	}

	for i := range h.count {
		bucket := h.buckets[(h.first+i)%historySize]

		if bucket.Start.Add(bucketDuration).After(t) {
			result = max(result, bucket.MaxDelay)
		}
	}

	return result
}

// History returns the buckets of the last three hours, oldest first.
func (h *Heartbeat) History() []Bucket {
	h.l.Lock()
	defer h.l.Unlock()

	result := make([]Bucket, 0, h.count)

	for i := range h.count {
		result = append(result, h.buckets[(h.first+i)%historySize])
	}

	return result
}
