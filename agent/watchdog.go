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

import "time"

const (
	// watchdogStaleDelay is the age from which the last health check is stale.
	watchdogStaleDelay = 15 * time.Minute
	// watchdogMaxFailingCount is the number of watchdog runs that see a stale
	// health check before the one that kills or restarts Glouton.
	watchdogMaxFailingCount = 3
	// watchdogStarvedMaxWait is the age of the last health check from which
	// Glouton restarts even though it was starved.
	watchdogStarvedMaxWait = 2 * time.Hour
	// starvationThreshold is the heartbeat delay from which Glouton is starved.
	starvationThreshold = 30 * time.Second
)

type watchdogAction int

const (
	// watchdogHealthy: the last health check is recent.
	watchdogHealthy watchdogAction = iota
	// watchdogFailing: the last health check is stale, not for enough runs yet,
	// and Glouton wasn't starved since it.
	watchdogFailing
	// watchdogStarved: the last health check is stale and Glouton was starved
	// since it, not for long enough to restart.
	watchdogStarved
	// watchdogCrash: the health check is stuck while Glouton wasn't starved.
	watchdogCrash
	// watchdogRestart: the health check is stuck for too long while Glouton
	// was starved.
	watchdogRestart
)

// watchdogDecide returns what the watchdog does, and the new failing count.
// healthCheckAge is the age of the last health check, maxDelay the maximum
// heartbeat delay since it, and failingCount the number of previous runs in a
// row that saw a stale health check.
func watchdogDecide(healthCheckAge time.Duration, maxDelay time.Duration, failingCount int) (watchdogAction, int) {
	if healthCheckAge <= watchdogStaleDelay {
		return watchdogHealthy, 0
	}

	starved := maxDelay >= starvationThreshold

	switch {
	case failingCount < watchdogMaxFailingCount && starved:
		return watchdogStarved, failingCount + 1
	case failingCount < watchdogMaxFailingCount:
		return watchdogFailing, failingCount + 1
	case !starved:
		return watchdogCrash, failingCount
	case healthCheckAge > watchdogStarvedMaxWait:
		return watchdogRestart, failingCount
	default:
		return watchdogStarved, failingCount
	}
}
