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
	"crypto/rand"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bleemeo/glouton/types"

	paho "github.com/eclipse/paho.mqtt.golang"
)

var (
	errNoToken         = errors.New("unable to get OAuth token")
	errConnectionReset = errors.New("connection reset by peer")
)

type fakePahoClient struct {
	paho.Client

	open         bool
	topics       []string
	payloads     [][]byte
	disconnected bool
}

func (c *fakePahoClient) IsConnectionOpen() bool {
	return c.open && !c.disconnected
}

func (c *fakePahoClient) Publish(topic string, _ byte, _ bool, payload any) paho.Token {
	c.topics = append(c.topics, topic)
	c.payloads = append(c.payloads, payload.([]byte)) //nolint:forcetypeassert

	return nil
}

func (c *fakePahoClient) Disconnect(uint) {
	c.disconnected = true
}

func TestPublishAsJSONAndDisconnect(t *testing.T) {
	t.Parallel()

	t.Run("nil client", func(t *testing.T) {
		t.Parallel()

		if err := PublishAsJSONAndDisconnect(nil, "topic", "payload", time.Second); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("connection not open", func(t *testing.T) {
		t.Parallel()

		cli := &fakePahoClient{}

		if err := PublishAsJSONAndDisconnect(cli, "topic", "payload", time.Second); err != nil {
			t.Fatal(err)
		}

		if len(cli.topics) != 0 || cli.disconnected {
			t.Errorf("published on %v, disconnected=%v: want nothing done", cli.topics, cli.disconnected)
		}
	})

	t.Run("publish then disconnect", func(t *testing.T) {
		t.Parallel()

		cli := &fakePahoClient{open: true}

		if err := PublishAsJSONAndDisconnect(cli, "topic", map[string]string{"key": "value"}, time.Second); err != nil {
			t.Fatal(err)
		}

		if len(cli.topics) != 1 || cli.topics[0] != "topic" {
			t.Fatalf("published topics = %v, want [topic]", cli.topics)
		}

		var got map[string]string

		if err := decode(cli.payloads[0], &got); err != nil {
			t.Fatal(err)
		}

		if got["key"] != "value" {
			t.Errorf("payload = %v, want map[key:value]", got)
		}

		if !cli.disconnected {
			t.Error("the client wasn't disconnected")
		}
	})

	t.Run("payload too large", func(t *testing.T) {
		t.Parallel()

		cli := &fakePahoClient{open: true}
		// Random bytes don't compress, so the encoded payload stays above the limit.
		payload := make([]byte, 2*types.MaxMQTTPayloadSize)
		_, _ = rand.Read(payload)

		err := PublishAsJSONAndDisconnect(cli, "topic", payload, time.Second)
		if !errors.Is(err, ErrPayloadTooLarge) {
			t.Fatalf("err = %v, want %v", err, ErrPayloadTooLarge)
		}

		if len(cli.topics) != 0 {
			t.Errorf("published on %v, want nothing published", cli.topics)
		}

		if !cli.disconnected {
			t.Error("the client wasn't disconnected after the error")
		}
	})
}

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
				rs := &stuckKeepaliveState{ReloadState: NewReloadState()}
				rs.stuck.Store(tt.stuckAfter == 0)

				var connections atomic.Int32

				opts := Options{
					OptionsFunc: fakeBrokerOptions(func() net.Conn {
						clientConn, brokerConn := net.Pipe()

						// The broker takes a few seconds to accept the connection, so that the
						// watchdog checks it before the first ping check of its keepalive.
						go fakeBroker(brokerConn, 7*time.Second)

						// Only the keepalive of the first connection gets stuck.
						if connections.Add(1) > 1 {
							rs.stuck.Store(false)
						}

						return clientConn
					}),
					ReloadState: rs,
					ID:          "Test",
				}

				var c *Client

				// start runs a new client on rs, as the agent does on each reload, and
				// returns the function that stops it.
				start := func() func() {
					ctx, cancel := context.WithCancel(t.Context())
					done := make(chan struct{})
					c = New(opts)

					go func() {
						defer close(done)

						c.Run(ctx)
					}()

					return func() {
						cancel()
						<-done
					}
				}

				stop := start()

				// Stop paho's goroutines even when the test fails, or the bubble never ends.
				defer func() {
					stop()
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

				// The connection is kept across a reload.
				stop()
				stop = start()

				time.Sleep(10 * time.Minute)

				if got := connections.Load(); got != 2 {
					t.Errorf("%d connections were made after a reload, want still 2", got)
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

// closedPahoClient is a paho client whose connection is closed.
type closedPahoClient struct {
	paho.Client

	disconnected atomic.Bool
}

func (c *closedPahoClient) IsConnectionOpen() bool { return false }

func (c *closedPahoClient) Disconnect(uint) { c.disconnected.Store(true) }

// TestClosedClientIsReplaced checks that a client whose connection is closed is
// replaced, even when no connection lost event arrives, as for a client kept from
// before a reload.
func TestClosedClientIsReplaced(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		closedClient := &closedPahoClient{}

		reloadState := NewReloadState()
		reloadState.SetClient(closedClient)

		var attempts atomic.Int32

		c := New(Options{
			OptionsFunc: func(context.Context) (*paho.ClientOptions, error) {
				attempts.Add(1)

				return nil, errNoToken
			},
			ReloadState: reloadState,
			ID:          "Test",
		})

		go c.connectionManager(ctx)

		synctest.Wait()

		if !closedClient.disconnected.Load() {
			t.Error("the closed client wasn't disconnected")
		}

		if attempts.Load() == 0 {
			t.Error("no attempt to connect was made")
		}

		if status := c.ConnectionStatus(); status.ConnectionLostAt.IsZero() || !errors.Is(status.ConnectionLostErr, errConnectionClosed) {
			t.Errorf("the loss isn't recorded: ConnectionLostAt=%v, ConnectionLostErr=%v", status.ConnectionLostAt, status.ConnectionLostErr)
		}
	})
}

// TestConnectionLostAfterStopDoesNotBlock checks that connection lost events
// handled after connectionManager returned don't block: receiveEvents may take one
// just before Run is stopped, and Run waits for receiveEvents.
func TestConnectionLostAfterStopDoesNotBlock(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		c := New(Options{
			OptionsFunc: func(context.Context) (*paho.ClientOptions, error) { return nil, errNoToken },
			ReloadState: NewReloadState(),
			ID:          "Test",
		})

		managerDone := make(chan struct{})

		go func() {
			defer close(managerDone)

			c.connectionManager(ctx)
		}()

		synctest.Wait()
		cancel()
		<-managerDone

		handled := make(chan struct{})

		go func() {
			defer close(handled)

			c.onConnectionLost(errConnectionReset)
			c.onConnectionLost(errConnectionReset)
		}()

		synctest.Wait()

		select {
		case <-handled:
		default:
			t.Fatal("onConnectionLost blocked after connectionManager returned")
		}
	})
}

// TestRunReturnsWhenConnectionLostWhileStopping checks that Run returns when a
// connection lost event comes as it stops, whether receiveEvents handles the event
// before or after connectionManager returned.
func TestRunReturnsWhenConnectionLostWhileStopping(t *testing.T) {
	t.Parallel()

	// The order in which the goroutines of Run handle the event and the stop varies between runs.
	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())

			reloadState := NewReloadState()

			c := New(Options{
				OptionsFunc: func(context.Context) (*paho.ClientOptions, error) { return nil, errNoToken },
				ReloadState: reloadState,
				ID:          "Test",
			})

			runDone := make(chan struct{})

			go func() {
				defer close(runDone)

				c.Run(ctx)
			}()

			synctest.Wait()

			reloadState.OnConnectionLost(nil, errConnectionReset)
			cancel()

			synctest.Wait()

			select {
			case <-runDone:
			default:
				t.Fatal("Run didn't return")
			}
		})
	}
}

// TestTooManyAttemptsTriesAgainAfterDisable checks that once MQTT was disabled for
// too many attempts, the client tries to connect again before it disables MQTT again.
func TestTooManyAttemptsTriesAgainAfterDisable(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		type disable struct {
			at    time.Time
			until time.Time
		}

		var (
			l        sync.Mutex
			attempts []time.Time
			disables []disable
			// How many attempts the diagnostic shows during each disable.
			shownDuringDisables []int
		)

		var c *Client

		c = New(Options{
			OptionsFunc: func(context.Context) (*paho.ClientOptions, error) {
				l.Lock()

				attempts = append(attempts, time.Now())

				l.Unlock()

				return nil, errNoToken
			},
			// Also called after the 5th failed attempt in a row, without a disable.
			TooManyErrorsHandler: func(context.Context) {
				if until := c.DisabledUntil(); until.After(time.Now()) {
					l.Lock()

					disables = append(disables, disable{at: time.Now(), until: until})

					l.Unlock()

					go func() {
						time.Sleep(time.Second)

						c.l.Lock()
						shown := len(c.lastConnectionTimes)
						c.l.Unlock()

						l.Lock()

						shownDuringDisables = append(shownDuringDisables, shown)

						l.Unlock()
					}()
				}
			},
			ReloadState: NewReloadState(),
			ID:          "Test",
		})

		go c.connectionManager(ctx)

		time.Sleep(30 * time.Minute)
		cancel()
		synctest.Wait()

		l.Lock()
		defer l.Unlock()

		if len(disables) == 0 {
			t.Fatal("MQTT didn't get disabled after too many attempts")
		}

		for i, d := range disables {
			nextDisableAt := time.Now()
			if i+1 < len(disables) {
				nextDisableAt = disables[i+1].at
			}

			tried := false

			for _, at := range attempts {
				if !at.Before(d.until) && at.Before(nextDisableAt) {
					tried = true

					break
				}
			}

			if !tried {
				t.Errorf("no attempt to connect between the end of disable #%d (%v) and %v", i+1, d.until, nextDisableAt)
			}
		}

		for i, shown := range shownDuringDisables {
			if shown < 7 {
				t.Errorf("the diagnostic shows %d attempts during disable #%d, want at least the 7 that caused it", shown, i+1)
			}
		}
	})
}
