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
	"fmt"
	"runtime"
	"time"

	"github.com/bleemeo/glouton/logger"
)

const (
	// watchdogStaleDelay is the age from which the last health check is stale.
	// It is also how far back the watchdog looks for a starvation.
	watchdogStaleDelay = 15 * time.Minute
	// watchdogMaxFailingCount is the number of watchdog runs that see a stale
	// health check before the one that kills or restarts Glouton.
	watchdogMaxFailingCount = 3
	// watchdogStarvedMaxWait is the age of the last health check from which
	// Glouton restarts even though it is starved.
	watchdogStarvedMaxWait = 2 * time.Hour
	// starvationThreshold is the heartbeat delay from which Glouton is starved.
	starvationThreshold = 30 * time.Second
)

type watchdogAction int

const (
	// watchdogHealthy: the last health check is recent.
	watchdogHealthy watchdogAction = iota
	// watchdogFailing: the last health check is stale, not for enough runs yet.
	watchdogFailing
	// watchdogStarved: the health check is stuck and Glouton is starved, not
	// for long enough to restart.
	watchdogStarved
	// watchdogCrash: the health check is stuck and Glouton isn't starved.
	watchdogCrash
	// watchdogRestart: the health check is stuck for too long and Glouton is
	// starved.
	watchdogRestart
)

// watchdogDecide returns what the watchdog does, and the new failing count.
// healthCheckAge is the age of the last health check, maxDelay the maximum
// heartbeat delay in the starvation window (see starvationWindowStart), and
// failingCount the number of previous runs in a row that saw a stale health
// check.
func watchdogDecide(healthCheckAge time.Duration, maxDelay time.Duration, failingCount int) (watchdogAction, int) {
	switch {
	case healthCheckAge <= watchdogStaleDelay:
		return watchdogHealthy, 0
	case failingCount < watchdogMaxFailingCount:
		return watchdogFailing, failingCount + 1
	case maxDelay < starvationThreshold:
		return watchdogCrash, failingCount
	case healthCheckAge > watchdogStarvedMaxWait:
		return watchdogRestart, failingCount
	default:
		return watchdogStarved, failingCount
	}
}

// starvationWindowStart returns from when the watchdog looks for a
// starvation: the last health check, or watchdogStaleDelay ago if it is older.
func starvationWindowStart(now time.Time, lastHealthCheck time.Time) time.Time {
	windowStart := now.Add(-watchdogStaleDelay)
	if lastHealthCheck.After(windowStart) {
		return lastHealthCheck
	}

	return windowStart
}

// watchdogInput is what the watchdog knows at one of its runs.
type watchdogInput struct {
	healthCheckAge  time.Duration
	lastHealthCheck time.Time
	stepName        string
	stepSince       time.Time
	// maxDelay is the maximum heartbeat delay in the starvation window.
	maxDelay time.Duration
}

// watchdogState is what the watchdog keeps between its runs.
type watchdogState struct {
	failingCount  int
	starvedLogged bool
}

// check runs one watchdog check: it logs, panics when the health check is
// stuck, or calls exit(1) when the health check is stuck for too long on a
// starved Glouton.
func (s *watchdogState) check(in watchdogInput, exit func(code int)) {
	var action watchdogAction

	action, s.failingCount = watchdogDecide(in.healthCheckAge, in.maxDelay, s.failingCount)

	stuckMsg := fmt.Sprintf(
		"Healthcheck are no longer running. Last run was at %s, step %q since %s",
		in.lastHealthCheck.Format(time.RFC3339), in.stepName, in.stepSince.Format(time.RFC3339),
	)
	starvedMsg := fmt.Sprintf(
		"Glouton was starved of CPU in the last %s (scheduling delay up to %s), the host seems overloaded",
		watchdogStaleDelay, in.maxDelay.Round(time.Second),
	)

	switch action {
	case watchdogHealthy:
		s.starvedLogged = false
	case watchdogFailing:
		logger.V(2).Printf("%s. Max scheduling delay in the last %s: %s", stuckMsg, watchdogStaleDelay, in.maxDelay)
	case watchdogStarved:
		msg := fmt.Sprintf(
			"%s. %s: Glouton restarts if the health check doesn't run for %s",
			stuckMsg, starvedMsg, watchdogStarvedMaxWait,
		)

		if s.starvedLogged {
			logger.V(2).Printf("%s", msg)
		} else {
			logger.Printf("%s", msg)

			s.starvedLogged = true
		}
	case watchdogCrash:
		logger.Printf("%s", stuckMsg)
		logGoroutines()
		logger.Printf("Glouton seems unhealthy, killing myself")
		panic(healthCheckStuckMessage(in.stepName))
	case watchdogRestart:
		logger.Printf("%s. %s", stuckMsg, starvedMsg)
		logGoroutines()
		// An exit without panic leaves no crash report; the service manager
		// restarts Glouton.
		logger.Printf("Glouton seems unhealthy on an overloaded host, restarting")
		exit(1)
	}
}

// healthCheckStuckMessage returns the message of the watchdog panic.
func healthCheckStuckMessage(stepName string) string {
	return fmt.Sprintf(
		"Glouton seems unhealthy (health check is no longer running, stuck in step %q), killing myself",
		stepName,
	)
}

// logGoroutines logs the stack of all goroutines.
func logGoroutines() {
	// We don't know how big the buffer needs to be to collect
	// all the goroutines. Use 2MB buffer which hopefully is enough
	buffer := make([]byte, 1<<21)

	n := runtime.Stack(buffer, true)
	logger.Printf("%s", string(buffer[:n]))
}
