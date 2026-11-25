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
			wantAction:     watchdogFailing,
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
			wantAction:     watchdogFailing,
			wantCount:      1,
		},
		{
			name:           "third run after a freeze longer than the max wait",
			healthCheckAge: watchdogStarvedMaxWait + 32*time.Minute,
			maxDelay:       watchdogStarvedMaxWait + 30*time.Minute,
			failingCount:   2,
			wantAction:     watchdogFailing,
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

func TestStarvationWindowStart(t *testing.T) {
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name            string
		lastHealthCheck time.Time
		want            time.Time
	}{
		{name: "recent health check", lastHealthCheck: now.Add(-5 * time.Minute), want: now.Add(-5 * time.Minute)},
		{name: "old health check", lastHealthCheck: now.Add(-time.Hour), want: now.Add(-watchdogStaleDelay)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := starvationWindowStart(now, tt.lastHealthCheck); !got.Equal(tt.want) {
				t.Errorf("starvationWindowStart() = %v, want %v", got, tt.want)
			}
		})
	}
}

// runCheck runs state.check and returns the exit code it called exit with
// (-1 if not called) and the value it panicked with (nil if it didn't).
func runCheck(state *watchdogState, in watchdogInput) (exitCode int, panicValue any) {
	exitCode = -1

	defer func() {
		panicValue = recover()
	}()

	state.check(in, func(code int) { exitCode = code })

	return exitCode, panicValue
}

func TestWatchdogCheck(t *testing.T) {
	stuck := func(age time.Duration, maxDelay time.Duration) watchdogInput {
		return watchdogInput{
			healthCheckAge:  age,
			lastHealthCheck: time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC),
			stepName:        "gatherer registry",
			stepSince:       time.Date(2026, 11, 18, 10, 1, 0, 0, time.UTC),
			maxDelay:        maxDelay,
		}
	}

	t.Run("crash", func(t *testing.T) {
		state := watchdogState{failingCount: watchdogMaxFailingCount}

		exitCode, panicValue := runCheck(&state, stuck(20*time.Minute, 0))
		if exitCode != -1 {
			t.Errorf("exit called with %d, want no exit", exitCode)
		}

		if panicValue != healthCheckStuckMessage("gatherer registry") {
			t.Errorf("panic value = %v, want %q", panicValue, healthCheckStuckMessage("gatherer registry"))
		}
	})

	t.Run("restart", func(t *testing.T) {
		state := watchdogState{failingCount: watchdogMaxFailingCount}

		exitCode, panicValue := runCheck(&state, stuck(watchdogStarvedMaxWait+time.Minute, time.Minute))
		if exitCode != 1 || panicValue != nil {
			t.Errorf("exit code = %d, panic value = %v, want exit 1 and no panic", exitCode, panicValue)
		}
	})

	t.Run("starved then healthy", func(t *testing.T) {
		state := watchdogState{}

		// Three failing runs, then the wait: no exit, no panic.
		for i := range watchdogMaxFailingCount + 2 {
			exitCode, panicValue := runCheck(&state, stuck(16*time.Minute+time.Duration(i)*time.Minute, time.Minute))
			if exitCode != -1 || panicValue != nil {
				t.Fatalf("run %d: exit code = %d, panic value = %v, want neither", i, exitCode, panicValue)
			}

			wantLogged := i >= watchdogMaxFailingCount
			if state.starvedLogged != wantLogged {
				t.Errorf("run %d: starvedLogged = %v, want %v", i, state.starvedLogged, wantLogged)
			}
		}

		if _, panicValue := runCheck(&state, stuck(time.Minute, time.Minute)); panicValue != nil {
			t.Fatalf("panic value = %v, want no panic", panicValue)
		}

		if state != (watchdogState{}) {
			t.Errorf("state after a healthy run = %+v, want reset", state)
		}
	})
}
