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

package agent

import (
	"testing"
	"time"
)

func TestWatchdogDecide(t *testing.T) {
	tests := []struct {
		name           string
		healthCheckAge time.Duration
		maxDelay       time.Duration
		failingCount   int
		wantAction     watchdogAction
		wantCount      int
	}{
		{
			name:           "recent health check",
			healthCheckAge: time.Minute,
			wantAction:     watchdogHealthy,
			wantCount:      0,
		},
		{
			name:           "recent health check resets the count",
			healthCheckAge: watchdogStaleDelay,
			failingCount:   2,
			wantAction:     watchdogHealthy,
			wantCount:      0,
		},
		{
			name:           "recent health check after a starvation",
			healthCheckAge: time.Minute,
			maxDelay:       40 * time.Minute,
			wantAction:     watchdogHealthy,
			wantCount:      0,
		},
		{
			name:           "stale, first run",
			healthCheckAge: 16 * time.Minute,
			maxDelay:       time.Millisecond,
			wantAction:     watchdogFailing,
			wantCount:      1,
		},
		{
			name:           "stale, third run",
			healthCheckAge: 18 * time.Minute,
			maxDelay:       time.Millisecond,
			failingCount:   2,
			wantAction:     watchdogFailing,
			wantCount:      3,
		},
		{
			name:           "stale, fourth run",
			healthCheckAge: 19 * time.Minute,
			maxDelay:       time.Millisecond,
			failingCount:   3,
			wantAction:     watchdogCrash,
			wantCount:      3,
		},
		{
			name:           "stale, delay just under the threshold",
			healthCheckAge: 19 * time.Minute,
			maxDelay:       starvationThreshold - time.Millisecond,
			failingCount:   3,
			wantAction:     watchdogCrash,
			wantCount:      3,
		},
		{
			name:           "stale and starved",
			healthCheckAge: 19 * time.Minute,
			maxDelay:       starvationThreshold,
			failingCount:   3,
			wantAction:     watchdogStarved,
			wantCount:      3,
		},
		{
			name:           "stale and starved, first run",
			healthCheckAge: 16 * time.Minute,
			maxDelay:       starvationThreshold,
			wantAction:     watchdogStarved,
			wantCount:      1,
		},
		{
			name:           "stale and starved for a long time",
			healthCheckAge: watchdogStarvedMaxWait,
			maxDelay:       40 * time.Minute,
			failingCount:   3,
			wantAction:     watchdogStarved,
			wantCount:      3,
		},
		{
			name:           "stale and starved for too long",
			healthCheckAge: watchdogStarvedMaxWait + time.Minute,
			maxDelay:       40 * time.Minute,
			failingCount:   3,
			wantAction:     watchdogRestart,
			wantCount:      3,
		},
		{
			name:           "first run after a freeze longer than the max wait",
			healthCheckAge: watchdogStarvedMaxWait + 30*time.Minute,
			maxDelay:       watchdogStarvedMaxWait + 30*time.Minute,
			wantAction:     watchdogStarved,
			wantCount:      1,
		},
		{
			name:           "third run after a freeze longer than the max wait",
			healthCheckAge: watchdogStarvedMaxWait + 32*time.Minute,
			maxDelay:       watchdogStarvedMaxWait + 30*time.Minute,
			failingCount:   2,
			wantAction:     watchdogStarved,
			wantCount:      3,
		},
		{
			name:           "stale for too long, not starved",
			healthCheckAge: watchdogStarvedMaxWait + time.Minute,
			maxDelay:       time.Millisecond,
			failingCount:   3,
			wantAction:     watchdogCrash,
			wantCount:      3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotAction, gotCount := watchdogDecide(tt.healthCheckAge, tt.maxDelay, tt.failingCount)
			if gotAction != tt.wantAction || gotCount != tt.wantCount {
				t.Errorf(
					"watchdogDecide() = %d, %d, want %d, %d",
					gotAction, gotCount, tt.wantAction, tt.wantCount,
				)
			}
		})
	}
}
