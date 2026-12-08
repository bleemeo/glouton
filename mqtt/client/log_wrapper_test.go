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
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bleemeo/glouton/logger"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
)

func TestPahoLogHandlerTracksPingCheck(t *testing.T) {
	t.Parallel()

	pingChecks := 0
	slogger := slog.New(newPahoLogHandler(func() { pingChecks++ }))

	slogger.Debug("keepalive starting")
	slogger.Debug("ping check", slog.Float64("secondsSinceLastSent", 1.5))

	// The tracking must be kept by the handlers returned by WithAttrs and WithGroup.
	slogger.With("client", "test").Debug("ping check")
	slogger.WithGroup("grp").Debug("ping check", slog.String("component", "pinger"))

	// Only the message matters, not the attributes nor how they are formatted.
	slogger.Debug("keepalive sending ping", slog.String("msg", "ping check"))

	if pingChecks != 3 {
		t.Errorf("pingChecks = %d, want 3", pingChecks)
	}
}

func TestPahoLogHandlerOutput(t *testing.T) {
	t.Parallel()

	slogger := slog.New(newPahoLogHandler(func() {}))

	// The marker makes the line unique in the global log buffer, shared with other tests.
	slogger.Debug("ping check", slog.String("marker", "a2f9c1e7"))

	content := logger.Buffer()
	want := []byte(`level=DEBUG msg="ping check" marker=a2f9c1e7` + "\n")

	idx := bytes.Index(content, want)
	if idx < 0 {
		t.Fatalf("line %q not found in the log buffer:\n%s", want, content)
	}

	// Glouton's logger already adds the time, and the newline.
	if lineStart := bytes.LastIndexByte(content[:idx], '\n') + 1; bytes.Contains(content[lineStart:idx], []byte("time=")) {
		t.Errorf("the line contains the time added by slog: %q", content[lineStart:idx+len(want)])
	}

	if bytes.HasPrefix(content[idx+len(want):], []byte("\n")) {
		t.Error("the line is followed by an empty line")
	}
}

// TestPingCheckIsRecorded runs a paho client against a fake broker, and checks
// that the ping checks of its keepalive goroutine are recorded in the reload state.
// That's what the watchdog in connectionManager relies on to detect a stuck keepalive.
func TestPingCheckIsRecorded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		clientConn, brokerConn := net.Pipe()

		go fakeBroker(brokerConn, 0)

		rs := NewReloadState()
		c := New(Options{
			OptionsFunc: fakeBrokerOptions(func() net.Conn { return clientConn }),
			ReloadState: rs,
			ID:          "Test",
		})

		mqtt, err := c.setupMQTT(t.Context())
		if err != nil {
			t.Fatal(err)
		}

		// Stop paho's goroutines even when the test fails, or the bubble never ends.
		defer mqtt.Disconnect(0)

		token := mqtt.Connect()
		if !token.WaitTimeout(10*time.Second) || token.Error() != nil {
			t.Fatalf("connection failed: %v", token.Error())
		}

		if got := rs.LastPingCheckAt(); !got.IsZero() {
			t.Fatalf("LastPingCheckAt() = %v before the first ping check, want the zero time", got)
		}

		// With the keepalive set by setupMQTT, paho checks the connection every 5 seconds.
		time.Sleep(6 * time.Second)

		firstCheck := rs.LastPingCheckAt()
		if firstCheck.IsZero() {
			t.Fatal("no ping check was recorded")
		}

		time.Sleep(time.Minute)

		if got := rs.LastPingCheckAt(); time.Since(got) > maxDelayWithoutPing || !got.After(firstCheck) {
			t.Errorf("LastPingCheckAt() = %v, want a recent ping check after %v", got, firstCheck)
		}
	})
}

// fakeBrokerOptions returns an OptionsFunc for a fake broker, whose connections
// are made by openConn.
func fakeBrokerOptions(openConn func() net.Conn) func(context.Context) (*paho.ClientOptions, error) {
	return func(context.Context) (*paho.ClientOptions, error) {
		opts := paho.NewClientOptions()
		opts.AddBroker("tcp://fake-broker:1883")
		opts.SetCustomOpenConnectionFn(func(*url.URL, paho.ClientOptions) (net.Conn, error) {
			return openConn(), nil
		})

		return opts, nil
	}
}

// fakeBroker accepts the connection after connackDelay and answers the pings on conn,
// until the client disconnects.
func fakeBroker(conn net.Conn, connackDelay time.Duration) {
	defer conn.Close()

	for {
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			return
		}

		var response packets.ControlPacket

		switch packet.(type) {
		case *packets.ConnectPacket:
			time.Sleep(connackDelay)

			response = packets.NewControlPacket(packets.Connack)
		case *packets.PingreqPacket:
			response = packets.NewControlPacket(packets.Pingresp)
		case *packets.DisconnectPacket:
			return
		}

		if response != nil {
			if err := response.Write(conn); err != nil {
				return
			}
		}
	}
}
