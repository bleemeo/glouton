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
	"testing"
	"testing/synctest"
	"time"

	"github.com/bleemeo/glouton/types"

	paho "github.com/eclipse/paho.mqtt.golang"
)

var errNoToken = errors.New("unable to get OAuth token")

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
