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
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/bleemeo/glouton/types"

	paho "github.com/eclipse/paho.mqtt.golang"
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
