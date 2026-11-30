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

package client

import (
	"context"
	"errors"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
)

var errNoToken = errors.New("unable to get OAuth token")

// TestConnectionStatusRecordsAttempts checks that ConnectionStatus tells when the client
// last tried to connect, why it failed, and when it will try again, including while
// MQTT is disabled after too many attempts.
func TestConnectionStatusRecordsAttempts(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		t.Helper()

		ctx, cancel := context.WithCancel(t.Context())

		c := &Client{
			opts: Options{
				// Fails like when the synchronizer refuses to give a token: before any network call.
				OptionsFunc: func(context.Context) (*paho.ClientOptions, error) { return nil, errNoToken },
				ID:          "Test",
			},
			stats:          newMQTTStats(),
			disableNotify:  make(chan any),
			connectionLost: make(chan any),
		}

		start := time.Now()

		go c.connectionManager(ctx)

		synctest.Wait()

		status := c.ConnectionStatus()

		if !status.LastAttemptAt.Equal(start) {
			t.Errorf("LastAttemptAt = %v, want %v", status.LastAttemptAt, start)
		}

		if !errors.Is(status.LastAttemptErr, errNoToken) {
			t.Errorf("LastAttemptErr = %v, want %v", status.LastAttemptErr, errNoToken)
		}

		if status.AttemptInProgress {
			t.Error("AttemptInProgress = true, want false")
		}

		// The first retry delay is 5s, with a 10% jitter.
		if retryIn := status.NextAttemptAt.Sub(start); retryIn < 4*time.Second || retryIn > 6*time.Second {
			t.Errorf("next attempt in %v, want about 5s", retryIn)
		}

		// Every attempt fails, so the client ends up disabling itself for about 5 minutes.
		var disabledStatus bool

		for range 30 {
			time.Sleep(10 * time.Second)
			synctest.Wait()

			status = c.ConnectionStatus()
			if status.DisabledUntil.After(time.Now()) {
				disabledStatus = true

				break
			}
		}

		if !disabledStatus {
			t.Fatal("MQTT didn't get disabled after too many attempts")
		}

		if disabledFor := time.Until(status.DisabledUntil); disabledFor < 3*time.Minute || disabledFor > 7*time.Minute {
			t.Errorf("disabled for %v, want about 5 minutes", disabledFor)
		}

		// Once the disable is over, the client tries again and the status follows.
		lastAttemptAt := status.LastAttemptAt

		time.Sleep(time.Until(status.DisabledUntil) + 15*time.Minute)
		synctest.Wait()

		status = c.ConnectionStatus()
		if !status.LastAttemptAt.After(lastAttemptAt) {
			t.Errorf("LastAttemptAt = %v, want after %v", status.LastAttemptAt, lastAttemptAt)
		}

		if !status.NextAttemptAt.After(status.LastAttemptAt) {
			t.Errorf("NextAttemptAt = %v, want after the last attempt %v", status.NextAttemptAt, status.LastAttemptAt)
		}

		cancel()
		synctest.Wait()
	})
}

// TestInvalidBrokerAddress checks that a broker address paho can't parse fails the
// attempt to connect, instead of crashing the connection manager.
func TestInvalidBrokerAddress(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		c := New(Options{
			OptionsFunc: func(context.Context) (*paho.ClientOptions, error) {
				opts := paho.NewClientOptions()
				opts.AddBroker("tcp://my broker:1883")

				return opts, nil
			},
			ReloadState: NewReloadState(),
			ID:          "Test",
		})

		go c.connectionManager(ctx)

		synctest.Wait()

		if err := c.ConnectionStatus().LastAttemptErr; !errors.Is(err, errNoValidBroker) {
			t.Errorf("LastAttemptErr = %v, want %v", err, errNoValidBroker)
		}

		cancel()
		synctest.Wait()
	})
}

// stuckKeepaliveState is a reload state that ignores the ping checks while stuck is
// set, as if paho's keepalive goroutine was stuck.
type stuckKeepaliveState struct {
	*ReloadState

	stuck atomic.Bool
}

func (s *stuckKeepaliveState) PingChecked() {
	if !s.stuck.Load() {
		s.ReloadState.PingChecked()
	}
}

// TestWatchdogReconnectsOnStuckKeepalive checks that a connection whose keepalive
// goroutine is stuck is replaced, and that the new connection is kept.
func TestWatchdogReconnectsOnStuckKeepalive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// How long the keepalive of the first connection runs before getting stuck.
		stuckAfter time.Duration
	}{
		{name: "stuck after some checks", stuckAfter: 30 * time.Second},
		{name: "stuck before the first check", stuckAfter: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())

				rs := &stuckKeepaliveState{ReloadState: NewReloadState()}
				rs.stuck.Store(tt.stuckAfter == 0)

				var connections atomic.Int32

				c := New(Options{
					OptionsFunc: func(context.Context) (*paho.ClientOptions, error) {
						opts := paho.NewClientOptions()
						opts.AddBroker("tcp://fake-broker:1883")
						opts.SetCustomOpenConnectionFn(func(*url.URL, paho.ClientOptions) (net.Conn, error) {
							clientConn, brokerConn := net.Pipe()

							// The broker takes a few seconds to accept the connection, so that the
							// watchdog checks it before the first ping check of its keepalive.
							go fakeBroker(brokerConn, 7*time.Second)

							// Only the keepalive of the first connection gets stuck.
							if connections.Add(1) > 1 {
								rs.stuck.Store(false)
							}

							return clientConn, nil
						})

						return opts, nil
					},
					ReloadState: rs,
					ID:          "Test",
				})

				done := make(chan struct{})

				go func() {
					defer close(done)

					c.Run(ctx)
				}()

				// Stop paho's goroutines even when the test fails, or the bubble never ends.
				defer func() {
					cancel()
					<-done
					rs.Close()
				}()

				if tt.stuckAfter > 0 {
					time.Sleep(tt.stuckAfter)
					rs.stuck.Store(true)
				}

				time.Sleep(10 * time.Minute)

				if got := connections.Load(); got != 2 {
					t.Errorf("%d connections were made, want 2: the stuck one, then one that is kept", got)
				}

				if !c.IsConnectionOpen() {
					t.Error("the connection isn't open")
				}
			})
		})
	}
}

func TestRetryDelay(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 20, 10, 34, 21, 0, time.UTC)
	nextAttemptAt := now.Add(40 * time.Second)

	tests := []struct {
		name          string
		disabledUntil time.Time
		want          time.Duration
	}{
		{
			name: "not disabled",
			want: 40 * time.Second,
		},
		{
			name:          "disable over before the next attempt",
			disabledUntil: now.Add(10 * time.Second),
			want:          40 * time.Second,
		},
		{
			name:          "disabled after the next attempt",
			disabledUntil: now.Add(4*time.Hour + 29*time.Minute),
			want:          4*time.Hour + 29*time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &Client{disabledUntil: tt.disabledUntil}

			if got := c.retryDelay(nextAttemptAt.Add(-300*time.Millisecond), now); got != tt.want {
				t.Errorf("retryDelay() = %v, want %v", got, tt.want)
			}
		})
	}
}
