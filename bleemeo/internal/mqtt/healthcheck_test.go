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

package mqtt

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bleemeo/glouton/mqtt/client"
	"github.com/bleemeo/glouton/types"

	paho "github.com/eclipse/paho.mqtt.golang"
)

var (
	errTokenRefused = errors.New("unable to get OAuth token: bleemeo connector is disabled until 2026-11-13T22:14:13Z: authentication error with Bleemeo API")
	errLost         = errors.New("EOF")
)

func TestDisconnectedMessage(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 9, 8, 30, 0, 0, time.UTC)

	tests := []struct {
		name              string
		status            types.MQTTConnectionStatus
		failedPointsCount int
		want              string
	}{
		{
			name: "never tried",
			want: "no attempt to connect yet; next attempt soon",
		},
		{
			name: "last attempt failed",
			status: types.MQTTConnectionStatus{
				LastAttemptAt:  now.Add(-3 * time.Minute),
				LastAttemptErr: errTokenRefused,
				NextAttemptAt:  now.Add(7 * time.Minute),
			},
			want: "last attempt to connect at 2026-11-09T08:27:00Z (3m0s ago) failed: " + errTokenRefused.Error() +
				"; next attempt at 2026-11-09T08:37:00Z (in 7m0s)",
		},
		{
			name: "disabled after the next attempt date",
			status: types.MQTTConnectionStatus{
				LastAttemptAt:  now.Add(-time.Minute),
				LastAttemptErr: errTokenRefused,
				NextAttemptAt:  now.Add(time.Minute),
				DisabledUntil:  now.Add(5 * time.Minute),
			},
			want: "last attempt to connect at 2026-11-09T08:29:00Z (1m0s ago) failed: " + errTokenRefused.Error() +
				"; connection is disabled, next attempt at 2026-11-09T08:35:00Z (in 5m0s)",
		},
		{
			name: "disable over before the next attempt",
			status: types.MQTTConnectionStatus{
				LastAttemptAt:  now.Add(-time.Minute),
				LastAttemptErr: errTokenRefused,
				NextAttemptAt:  now.Add(9 * time.Minute),
				DisabledUntil:  now.Add(time.Minute),
			},
			want: "last attempt to connect at 2026-11-09T08:29:00Z (1m0s ago) failed: " + errTokenRefused.Error() +
				"; next attempt at 2026-11-09T08:39:00Z (in 9m0s)",
		},
		{
			name: "connection lost",
			status: types.MQTTConnectionStatus{
				LastAttemptAt:     now.Add(-time.Hour),
				ConnectionLostAt:  now.Add(-10 * time.Second),
				ConnectionLostErr: errLost,
				NextAttemptAt:     now.Add(5 * time.Second),
			},
			want: "connection lost at 2026-11-09T08:29:50Z (10s ago): EOF; next attempt at 2026-11-09T08:30:05Z (in 5s)",
		},
		{
			name: "attempt in progress after a failure",
			status: types.MQTTConnectionStatus{
				LastAttemptAt:     now.Add(-10 * time.Minute),
				LastAttemptErr:    errLost,
				AttemptInProgress: true,
			},
			want: "last attempt to connect at 2026-11-09T08:20:00Z (10m0s ago) failed: EOF; an attempt to connect is in progress",
		},
		{
			name: "closed by Glouton",
			status: types.MQTTConnectionStatus{
				LastAttemptAt: now.Add(-time.Hour),
			},
			want: "connection established at 2026-11-09T07:30:00Z (1h0m0s ago) was closed by Glouton; next attempt soon",
		},
		{
			name: "points waiting",
			status: types.MQTTConnectionStatus{
				LastAttemptAt:  now.Add(-time.Minute),
				LastAttemptErr: errLost,
				NextAttemptAt:  now.Add(time.Minute),
			},
			failedPointsCount: 2000,
			want: "last attempt to connect at 2026-11-09T08:29:00Z (1m0s ago) failed: EOF; next attempt at 2026-11-09T08:31:00Z (in 1m0s). " +
				"2000 points are waiting to be sent to the Bleemeo Cloud platform",
		},
		{
			name: "points dropped",
			status: types.MQTTConnectionStatus{
				LastAttemptAt:  now.Add(-time.Minute),
				LastAttemptErr: errLost,
				NextAttemptAt:  now.Add(time.Minute),
			},
			failedPointsCount: maxPendingPoints,
			want: "last attempt to connect at 2026-11-09T08:29:00Z (1m0s ago) failed: EOF; next attempt at 2026-11-09T08:31:00Z (in 1m0s). " +
				"100000 points are waiting to be sent to the Bleemeo Cloud platform. Older points are being dropped",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := disconnectedMessage(tt.status, tt.failedPointsCount, now); got != tt.want {
				t.Errorf("disconnectedMessage() =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestShouldLogDisconnected(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 9, 8, 30, 0, 0, time.UTC)
	logged := types.MQTTConnectionStatus{
		LastAttemptAt:  now.Add(-5 * time.Minute),
		LastAttemptErr: errTokenRefused,
		NextAttemptAt:  now.Add(5 * time.Minute),
	}

	tests := []struct {
		name      string
		lastLogAt time.Time
		status    types.MQTTConnectionStatus
		want      bool
	}{
		{
			name:   "first time since connected",
			status: logged,
			want:   true,
		},
		{
			name:      "nothing changed",
			lastLogAt: now.Add(-time.Minute),
			status:    logged,
			want:      false,
		},
		{
			name:      "nothing changed for long",
			lastLogAt: now.Add(-disconnectedLogInterval),
			status:    logged,
			want:      true,
		},
		{
			name:      "new attempt",
			lastLogAt: now.Add(-time.Minute),
			status: types.MQTTConnectionStatus{
				LastAttemptAt:  now.Add(-10 * time.Second),
				LastAttemptErr: errTokenRefused,
				NextAttemptAt:  now.Add(10 * time.Minute),
			},
			want: true,
		},
		{
			name:      "new disable deadline",
			lastLogAt: now.Add(-time.Minute),
			status: types.MQTTConnectionStatus{
				LastAttemptAt:  logged.LastAttemptAt,
				LastAttemptErr: errTokenRefused,
				NextAttemptAt:  logged.NextAttemptAt,
				DisabledUntil:  now.Add(5 * time.Minute),
			},
			want: true,
		},
		{
			name:      "connection lost",
			lastLogAt: now.Add(-time.Minute),
			status: types.MQTTConnectionStatus{
				LastAttemptAt:    logged.LastAttemptAt,
				LastAttemptErr:   errTokenRefused,
				ConnectionLostAt: now.Add(-time.Second),
			},
			want: true,
		},
		{
			name:      "attempt started",
			lastLogAt: now.Add(-time.Minute),
			status: types.MQTTConnectionStatus{
				LastAttemptAt:     logged.LastAttemptAt,
				LastAttemptErr:    errTokenRefused,
				AttemptInProgress: true,
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := shouldLogDisconnected(tt.lastLogAt, logged, tt.status, now); got != tt.want {
				t.Errorf("shouldLogDisconnected() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestHealthCheckDisconnected checks the health check reports MQTT as unhealthy every time,
// but logs it again only when something changed, and starts over once reconnected.
func TestHealthCheckDisconnected(t *testing.T) {
	t.Parallel()

	c := mockClient(t)
	mock, _ := c.mqtt.(*mockMQTTClient)

	mock.disconnected = true
	mock.status = types.MQTTConnectionStatus{
		LastAttemptAt:  time.Now().Add(-time.Minute),
		LastAttemptErr: errTokenRefused,
		NextAttemptAt:  time.Now().Add(9 * time.Minute),
	}

	if c.HealthCheck() {
		t.Fatal("HealthCheck() = true while disconnected")
	}

	firstLogAt := c.lastDisconnectedLogAt
	if firstLogAt.IsZero() {
		t.Fatal("the first health check while disconnected didn't log")
	}

	if c.HealthCheck() {
		t.Fatal("HealthCheck() = true while disconnected")
	}

	if !c.lastDisconnectedLogAt.Equal(firstLogAt) {
		t.Error("the health check logged again while nothing changed")
	}

	mock.status.LastAttemptAt = time.Now()

	c.HealthCheck()

	if c.lastDisconnectedLogAt.Equal(firstLogAt) {
		t.Error("the health check didn't log a new attempt")
	}

	mock.disconnected = false

	if !c.HealthCheck() {
		t.Fatal("HealthCheck() = false while connected")
	}

	if !c.lastDisconnectedLogAt.IsZero() {
		t.Error("the next disconnection wouldn't be logged at once")
	}
}

// TestDisconnectedLogsDuringLongOutage replays an outage where MQTT can't
// get a token for hours. The health check runs every minute against the real MQTT client,
// and must log each attempt and each disable, but not every minute.
func TestDisconnectedLogsDuringLongOutage(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		t.Helper()

		ctx, cancel := context.WithCancel(t.Context())

		reloadState := client.NewReloadState()
		mqttClient := client.New(client.Options{
			OptionsFunc: func(context.Context) (*paho.ClientOptions, error) {
				return nil, errTokenRefused
			},
			ReloadState: reloadState,
			ID:          "Bleemeo",
		})

		done := make(chan struct{})

		go func() {
			mqttClient.Run(ctx)
			close(done)
		}()

		const outage = 3 * time.Hour

		var (
			lastLogAt time.Time
			logged    types.MQTTConnectionStatus
			lines     []string
			loggedAt  []time.Duration
		)

		start := time.Now()

		for time.Since(start) < outage {
			time.Sleep(time.Minute)
			synctest.Wait()

			now := time.Now()
			status := mqttClient.ConnectionStatus()

			if shouldLogDisconnected(lastLogAt, logged, status, now) {
				line := now.Sub(start).String() + ": " + disconnectedMessage(status, 99631, now)
				lines = append(lines, line)
				loggedAt = append(loggedAt, now.Sub(start))
				lastLogAt = now
				logged = status
			}
		}

		cancel()
		<-done
		reloadState.Close()

		t.Logf("%d lines logged over %v:\n%s", len(lines), outage, strings.Join(lines, "\n"))

		// Every minute would be 180 lines. Once the retry delay reached its maximum,
		// there is about one attempt every 10 minutes, so one line every 10 minutes.
		if len(lines) > 30 {
			t.Errorf("%d lines logged over %v, want at most 30", len(lines), outage)
		}

		// Once the retry delay reached its maximum, each attempt gets one line, not two.
		for i := 1; i < len(loggedAt); i++ {
			if loggedAt[i-1] > time.Hour && loggedAt[i]-loggedAt[i-1] < 5*time.Minute {
				t.Errorf("lines logged at %v and %v, want one line per attempt", loggedAt[i-1], loggedAt[i])
			}
		}

		for _, line := range lines {
			if !strings.Contains(line, "last attempt to connect at") || !strings.Contains(line, "next attempt") {
				t.Errorf("line doesn't tell when the last and next attempts are: %s", line)
			}
		}
	})
}
