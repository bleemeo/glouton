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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bleemeo/glouton/crashreport"
	"github.com/bleemeo/glouton/delay"
	"github.com/bleemeo/glouton/logger"
	"github.com/bleemeo/glouton/types"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
)

const (
	// The minimum duration to wait before reconnecting.
	minimalDelayBetweenConnect = 5 * time.Second
	// The maximum duration to wait before reconnecting.
	maximalDelayBetweenConnect = 10 * time.Minute
	// The maximum number of messages to keep while MQTT is unreachable.
	maxPendingMessages = 1000
	// If we stayed connected to MQTT for more stableConnection, the connection is considered stable,
	// and we won't wait long to reconnect in case of a disconnection.
	stableConnection    = 5 * time.Minute
	maxDelayWithoutPing = 90 * time.Second
	// How long we wait for the CONNACK. paho defaults to 30 seconds, which is too
	// short when every agent reconnects at once (e.g. a certificate rotation): the
	// broker then takes longer to answer, we give up on a connection it has already
	// accepted, and reconnecting doubles its load precisely when it is struggling.
	connectTimeout = 90 * time.Second
	// Backstop for a CONNECT token that never completes at all. connectTimeout is
	// the one that should normally fire, so this must stay above it.
	connectDeadline = 2 * time.Minute
	// After losing a stable connection, wait for a random duration in [0, maxReconnectSpread[
	// before reconnecting.
	// When every agent gets disconnected at the same time (e.g. a broker restart or a certificate
	// renewal), they would otherwise all reconnect within the same instant, and each reconnection
	// costs an authentication and a few authorizations on the server side.
	// This must stay well below the delay after which a disconnected agent is reported as such.
	maxReconnectSpread = 15 * time.Second
)

var (
	ErrPayloadTooLarge   = errors.New("payload is too large")
	errConnectionTimeout = errors.New("timed out waiting for the broker to accept the connection")
	errNoValidBroker     = errors.New("no valid broker address, check the MQTT host in the configuration")
	errConnectionClosed  = errors.New("connection closed")
)

type Client struct {
	opts           Options
	connectionLost chan any
	stats          *mqttStats
	disableNotify  chan any
	encoder        *encoder

	l    sync.Mutex
	mqtt paho.Client

	lastConnectionTimes []time.Time
	currentConnectDelay time.Duration
	consecutiveErrors   int
	lastReport          time.Time
	disabledUntil       time.Time

	// Those fields describe the attempts to connect, see ConnectionStatus().
	lastAttemptAt     time.Time
	lastAttemptErr    error
	attemptInProgress bool
	connectionLostAt  time.Time
	connectionLostErr error
	nextAttemptAt     time.Time
}

type Options struct {
	// OptionsFunc returns the options to use when connecting to MQTT.
	OptionsFunc func(ctx context.Context) (*paho.ClientOptions, error)
	// Keep a state between reloads.
	ReloadState types.MQTTReloadState
	// Function called when too many errors happened.
	TooManyErrorsHandler func(ctx context.Context)
	// Function called when the broker refused our credentials.
	AuthenticationErrorHandler func(ctx context.Context)
	// A unique identifier for this client.
	ID string
}

// New creates a new client.
func New(opts Options) *Client {
	client := &Client{
		opts:           opts,
		mqtt:           opts.ReloadState.Client(),
		stats:          newMQTTStats(),
		disableNotify:  make(chan any),
		connectionLost: make(chan any, 1),
		encoder:        &encoder{},
	}

	return client
}

func (c *Client) Run(ctx context.Context) {
	var wg sync.WaitGroup

	wg.Add(1)

	go func() {
		defer crashreport.ProcessPanic()
		defer wg.Done()

		c.connectionManager(ctx)
	}()

	wg.Add(1)

	go func() {
		defer crashreport.ProcessPanic()
		defer wg.Done()

		c.ackManager(ctx)
	}()

	wg.Go(func() {
		defer crashreport.ProcessPanic()

		c.receiveEvents(ctx)
	})

	wg.Wait()

	// Keep the client during reloads to avoid closing the connection.
	c.opts.ReloadState.SetClient(c.mqtt)
}

func (c *Client) setupMQTT(ctx context.Context) (paho.Client, error) {
	opts, err := c.opts.OptionsFunc(ctx)
	if err != nil {
		return nil, err
	}

	// paho's AddBroker skips an address it can't parse, without returning an error.
	if len(opts.Servers) == 0 {
		return nil, errNoValidBroker
	}

	// Allow for slightly larger timeout value, to avoid disconnection
	// with bad network connection.
	opts.SetPingTimeout(20 * time.Second)
	opts.SetKeepAlive(45 * time.Second)
	opts.SetConnectTimeout(connectTimeout)

	// We use our own automatic reconnection logic which is more reliable.
	opts.SetAutoReconnect(false)
	opts.SetConnectionLostHandler(c.opts.ReloadState.OnConnectionLost)
	opts.SetLogger(slog.New(newPahoLogHandler(c.opts.ReloadState.PingChecked)))

	return paho.NewClient(opts), err
}

// PublishAsJSON sends the payload to MQTT on the given topic after encoding it as JSON.
// If retry is set to true and MQTT is currently unreachable, the client will
// retry to send the message later, else it will be dropped.
func (c *Client) PublishAsJSON(topic string, payload any, retry bool) error {
	payloadBuffer, err := c.encoder.EncodeObject(payload)
	if err != nil {
		c.encoder.PutBuffer(payloadBuffer)

		return err
	}

	return c.publishWrapper(context.Background(), topic, payloadBuffer, retry)
}

// PublishBytes sends the payload to MQTT on the given topic.
// If retry is set to true and MQTT is currently unreachable, the client will
// retry to send the message later, else it will be dropped.
func (c *Client) PublishBytes(ctx context.Context, topic string, payload []byte, retry bool) error {
	payloadBuffer, err := c.encoder.EncodeBytes(payload)
	if err != nil {
		c.encoder.PutBuffer(payloadBuffer)

		return err
	}

	return c.publishWrapper(ctx, topic, payloadBuffer, retry)
}

// PublishAsJSONAndDisconnect sends the payload encoded as JSON on the given topic,
// then disconnects cli, waiting up to timeout for the message to be sent.
// It does nothing when cli is nil or its connection isn't open.
//
// It takes the paho client rather than a Client: it's meant for after the Client
// that connected cli stopped (e.g. at shutdown), and a Client built only to
// send this message would lack the options its methods may rely on.
func PublishAsJSONAndDisconnect(cli paho.Client, topic string, payload any, timeout time.Duration) error {
	if cli == nil || !cli.IsConnectionOpen() {
		return nil
	}

	defer cli.Disconnect(uint(timeout.Milliseconds())) //nolint:gosec // timeout is always non-negative

	payloadBuffer, err := (&encoder{}).EncodeObject(payload)
	if err != nil {
		return err
	}

	if err := checkPayloadSize(payloadBuffer); err != nil {
		return err
	}

	cli.Publish(topic, 1, false, payloadBuffer)

	return nil
}

func checkPayloadSize(payload []byte) error {
	if len(payload) > types.MaxMQTTPayloadSize {
		return fmt.Errorf("%w: size is %d which is > %d", ErrPayloadTooLarge, len(payload), types.MaxMQTTPayloadSize)
	}

	return nil
}

func (c *Client) publishWrapper(ctx context.Context, topic string, payloadBuffer []byte, retry bool) error {
	if err := checkPayloadSize(payloadBuffer); err != nil {
		c.encoder.PutBuffer(payloadBuffer)

		return err
	}

	msg, ok := c.publish(topic, payloadBuffer, retry)

	if ok {
		c.opts.ReloadState.AddPendingMessage(ctx, msg, true)
	} else {
		c.encoder.PutBuffer(payloadBuffer)
	}

	return nil
}

func (c *Client) publish(topic string, payload []byte, retry bool) (types.Message, bool) {
	c.l.Lock()
	mqtt := c.mqtt
	c.l.Unlock()

	msg := types.Message{
		Retry:   retry,
		Payload: payload,
		Topic:   topic,
	}

	if mqtt == nil && !retry {
		return msg, false
	}

	if mqtt != nil {
		msg.Token = mqtt.Publish(topic, 1, false, payload)
		c.stats.messagePublished(msg.Token, time.Now())
	}

	return msg, true
}

// isAuthenticationError tells whether the broker refused the connection because of our credentials.
func isAuthenticationError(err error) bool {
	return errors.Is(err, packets.ErrorRefusedNotAuthorised) || errors.Is(err, packets.ErrorRefusedBadUsernameOrPassword)
}

func (c *Client) onConnectionLost(err error) {
	logger.Printf("%s MQTT connection lost: %v", c.opts.ID, err)

	c.l.Lock()
	c.connectionLostAt = time.Now()
	c.connectionLostErr = err
	c.l.Unlock()

	// Wakes up connectionManager, which checks the connection itself. One pending
	// wake-up is enough, and nothing reads them once connectionManager returned.
	select {
	case c.connectionLost <- nil:
	default:
	}
}

// attemptStarted records that an attempt to connect is running.
func (c *Client) attemptStarted() {
	c.l.Lock()
	defer c.l.Unlock()

	c.attemptInProgress = true
	c.nextAttemptAt = time.Time{}
}

// attemptFinished records the outcome of the attempt to connect started at startedAt.
// nextAttemptAt is when the next attempt may start, it's ignored when the attempt succeeded.
func (c *Client) attemptFinished(startedAt time.Time, err error, nextAttemptAt time.Time) {
	c.l.Lock()
	defer c.l.Unlock()

	c.lastAttemptAt = startedAt
	c.lastAttemptErr = err
	c.attemptInProgress = false

	if err == nil {
		c.nextAttemptAt = time.Time{}
	} else {
		c.nextAttemptAt = nextAttemptAt
	}
}

// retryDelay returns the delay from now until the next attempt to connect: nextAttemptAt,
// or the end of the disable when it's later. It's rounded to the second.
func (c *Client) retryDelay(nextAttemptAt time.Time, now time.Time) time.Duration {
	c.l.Lock()
	defer c.l.Unlock()

	if c.disabledUntil.After(nextAttemptAt) {
		nextAttemptAt = c.disabledUntil
	}

	return nextAttemptAt.Sub(now).Round(time.Second)
}

// setNextAttempt records when the next attempt to connect may start.
func (c *Client) setNextAttempt(nextAttemptAt time.Time) {
	c.l.Lock()
	defer c.l.Unlock()

	c.nextAttemptAt = nextAttemptAt
}

func (c *Client) connectionManager(ctx context.Context) { //nolint:maintidx
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	var lastConnectionTimes []time.Time

	// Only the attempts made since this time count toward a disable for too many attempts.
	var attemptsCountedFrom time.Time

	currentConnectDelay := minimalDelayBetweenConnect / 2
	consecutiveError := 0
	pingMissingConsecutive := 0
	// When the current connection was established. A connection kept from before
	// a reload is given the start of this run instead.
	connectedAt := time.Now()

mainLoop:
	for ctx.Err() == nil {
		c.l.Lock()
		c.lastConnectionTimes = lastConnectionTimes
		c.currentConnectDelay = currentConnectDelay
		c.consecutiveErrors = consecutiveError

		mqtt := c.mqtt
		disabledUntil := c.disabledUntil
		c.l.Unlock()

		switch {
		case time.Now().Before(disabledUntil):
			c.l.Lock()

			if c.mqtt != nil {
				c.mqtt.Disconnect(0)

				c.mqtt = nil
			}

			c.l.Unlock()
		case mqtt == nil:
			countedTimes := lastConnectionTimes
			for len(countedTimes) > 0 && countedTimes[0].Before(attemptsCountedFrom) {
				countedTimes = countedTimes[1:]
			}

			length := len(countedTimes)

			if length >= 7 && time.Since(countedTimes[length-7]) < 10*time.Minute {
				disableDuration := delay.JitterDelay(5*time.Minute, 0.25).Round(time.Second)

				c.Disable(time.Now().Add(disableDuration))
				logger.Printf("Too many attempts to connect to %s MQTT were made in the last 10 minutes. Disabling MQTT for %v", c.opts.ID, disableDuration)

				attemptsCountedFrom = time.Now()

				if c.opts.TooManyErrorsHandler != nil {
					c.opts.TooManyErrorsHandler(ctx)
				}

				continue
			}

			if length == 0 || time.Since(countedTimes[length-1]) > currentConnectDelay {
				attemptAt := time.Now()
				lastConnectionTimes = append(lastConnectionTimes, attemptAt)

				if len(lastConnectionTimes) > 20 {
					lastConnectionTimes = lastConnectionTimes[len(lastConnectionTimes)-20:]
				}

				if currentConnectDelay < maximalDelayBetweenConnect {
					consecutiveError++

					currentConnectDelay = delay.JitterDelay(
						delay.Exponential(minimalDelayBetweenConnect, 1.55, consecutiveError, maximalDelayBetweenConnect),
						0.1,
					)
					if consecutiveError == 5 {
						if c.opts.TooManyErrorsHandler != nil {
							c.opts.TooManyErrorsHandler(ctx)
						}
					}
				}

				c.attemptStarted()

				mqtt, err := c.setupMQTT(ctx)
				if err != nil {
					c.attemptFinished(attemptAt, err, attemptAt.Add(currentConnectDelay))

					delay := c.retryDelay(attemptAt.Add(currentConnectDelay), time.Now())
					logger.V(1).Printf("Unable to connect to %s MQTT (retry in %v): %v", c.opts.ID, delay, err)

					continue
				}

				optionReader := mqtt.OptionsReader()
				logger.V(2).Printf("Connecting to %s MQTT broker %v", c.opts.ID, optionReader.Servers()[0])

				var connectionTimeout bool

				deadline := time.Now().Add(connectDeadline)
				token := mqtt.Connect()

				for !token.WaitTimeout(1 * time.Second) {
					if ctx.Err() != nil {
						break mainLoop
					}

					if time.Now().After(deadline) {
						connectionTimeout = true

						break
					}
				}

				if token.Error() != nil || connectionTimeout {
					err := token.Error()
					if err == nil {
						err = errConnectionTimeout
					}

					c.attemptFinished(attemptAt, err, attemptAt.Add(currentConnectDelay))

					delay := c.retryDelay(attemptAt.Add(currentConnectDelay), time.Now())

					logger.V(1).Printf("Unable to connect to %s MQTT (retry in %v): %v", c.opts.ID, delay, err)

					if isAuthenticationError(err) && c.opts.AuthenticationErrorHandler != nil {
						c.opts.AuthenticationErrorHandler(ctx)
					}

					// we must disconnect to stop paho gorouting that otherwise will be
					// started multiple time for each Connect()
					mqtt.Disconnect(0)
				} else {
					c.l.Lock()
					c.mqtt = mqtt
					c.l.Unlock()

					c.attemptFinished(attemptAt, nil, time.Time{})

					connectedAt = time.Now()
					pingMissingConsecutive = 0

					logger.Printf("%s MQTT connection established", c.opts.ID)
				}
			}
		case mqtt != nil && mqtt.IsConnectionOpen():
			// The keepalive goroutine of the connection runs as long as it checks the connection.
			// Its first check comes a few seconds after the connection, and until then the last
			// check may be one of a previous connection, so the delay starts at the connection.
			lastPingCheckAt := c.opts.ReloadState.LastPingCheckAt()
			if lastPingCheckAt.Before(connectedAt) {
				lastPingCheckAt = connectedAt
			}

			if time.Since(lastPingCheckAt) > maxDelayWithoutPing {
				pingMissingConsecutive++

				if pingMissingConsecutive >= 2 {
					logger.V(1).Printf("%s MQTT ping check seems blocked, forcing a disconnection", c.opts.ID)

					c.l.Lock()

					if c.mqtt != nil {
						c.mqtt.Disconnect(100)
					}

					c.mqtt = nil

					c.l.Unlock()

					pingMissingConsecutive = 0
				}
			} else {
				pingMissingConsecutive = 0
			}
		default:
			// The connection was lost. This also covers a client kept from before a
			// reload whose connection was lost during the reload.
			// The connection lost event of paho, when it comes, logs the loss and records its error.
			logger.V(2).Printf("%s MQTT connection is closed", c.opts.ID)

			c.l.Lock()

			// When c.mqtt changed, Glouton closed this client itself.
			if c.mqtt == mqtt {
				c.mqtt.Disconnect(0)
				c.mqtt = nil

				if c.connectionLostAt.Before(connectedAt) {
					c.connectionLostAt = time.Now()
					c.connectionLostErr = errConnectionClosed
				}
			}

			c.l.Unlock()

			length := len(lastConnectionTimes)
			if length > 0 && time.Since(lastConnectionTimes[length-1]) > stableConnection {
				logger.V(2).Printf("%s MQTT connection was stable, reset delay to %v", c.opts.ID, minimalDelayBetweenConnect)
				currentConnectDelay = minimalDelayBetweenConnect
				consecutiveError = 0

				// The connection was stable, so the next iteration would reconnect at once.
				// Wait a bit first, so that agents disconnected together don't reconnect together.
				spread := delay.JitterMs(maxReconnectSpread/2, 1)
				logger.V(2).Printf("Reconnecting to %s MQTT in %v", c.opts.ID, spread)

				c.setNextAttempt(time.Now().Add(spread))

				select {
				case <-time.After(spread):
				case <-ctx.Done():
				}
			} else if length > 0 {
				c.setNextAttempt(lastConnectionTimes[length-1].Add(currentConnectDelay))

				delay := currentConnectDelay - time.Since(lastConnectionTimes[len(lastConnectionTimes)-1])
				if delay > 0 {
					logger.V(1).Printf("Retry to connection to %s MQTT in %v", c.opts.ID, delay)
				}
			}

			continue
		}

		select {
		case <-ctx.Done():
		case <-c.connectionLost:
		case <-c.disableNotify:
		case <-ticker.C:
		}
	}
}

func (c *Client) ackManager(ctx context.Context) {
	var lastErrShowed time.Time

	for ctx.Err() == nil {
		msg, open := c.opts.ReloadState.PendingMessage(ctx)
		if !open {
			logger.V(2).Println("MQTT messages queue has been closed.")

			<-ctx.Done()

			break
		}

		err := c.ackOne(msg, 10*time.Second)
		if err != nil {
			if time.Since(lastErrShowed) > time.Minute {
				logger.V(2).Printf(
					"%s MQTT publish on %s failed: %v (%d pending messages)",
					c.opts.ID, msg.Topic, err, c.opts.ReloadState.PendingMessagesCount(),
				)

				lastErrShowed = time.Now()
			}
		}
	}
}

func (c *Client) ackOne(msg types.Message, timeout time.Duration) error {
	var err error

	// The token is nil when publishing failed.
	shouldWaitForACKAgain := false
	if msg.Token != nil {
		shouldWaitForACKAgain = !msg.Token.WaitTimeout(timeout)

		err = msg.Token.Error()
		if err != nil {
			c.stats.ackFailed(msg.Token)
		}
	}

	// Retry publishing the message if there was an error.
	if msg.Token == nil || msg.Token.Error() != nil {
		if !msg.Retry {
			c.encoder.PutBuffer(msg.Payload)

			return err
		}

		c.l.Lock()
		mqtt := c.mqtt
		c.l.Unlock()

		if mqtt != nil {
			msg.Token = mqtt.Publish(msg.Topic, 1, false, msg.Payload)
		}

		publishFailed := mqtt == nil || msg.Token.Error() != nil

		// The Token will be awaited later.
		shouldWaitForACKAgain = true

		// It's possible for Publish to return instantly with an error,
		// in this case we need to wait a bit to avoid consuming too much resources.
		if publishFailed {
			msg.Token = nil

			time.Sleep(time.Second)
		}
	}

	if shouldWaitForACKAgain { // Note: we don't care about the context here: we won't wait anyway.
		ok := c.opts.ReloadState.AddPendingMessage(context.Background(), msg, false)

		if !ok {
			logger.V(1).Printf("%s: MQTT pending message queue is full, message on topic %s is dropped", c.opts.ID, msg.Topic)
		}

		return err
	}

	now := time.Now()

	c.encoder.PutBuffer(msg.Payload)
	c.stats.ackReceived(msg.Token, now)

	c.l.Lock()
	defer c.l.Unlock()

	c.lastReport = now

	return nil
}

func (c *Client) receiveEvents(ctx context.Context) {
	for {
		select {
		case err := <-c.opts.ReloadState.ConnectionLostChannel():
			c.onConnectionLost(err)
		case <-ctx.Done():
			return
		}
	}
}

func (c *Client) IsConnectionOpen() bool {
	c.l.Lock()
	defer c.l.Unlock()

	return c.isConnectionOpen()
}

func (c *Client) isConnectionOpen() bool {
	if c.mqtt == nil {
		return false
	}

	return c.mqtt.IsConnectionOpen()
}

// DiagnosticArchive add to a zipfile useful diagnostic information.
func (c *Client) DiagnosticArchive(_ context.Context, archive types.ArchiveWriter) error {
	c.l.Lock()
	defer c.l.Unlock()

	fileID := strings.ToLower(strings.ReplaceAll(c.opts.ID, " ", "-"))

	file, err := archive.Create(fileID + "-mqtt-stats.txt")
	if err != nil {
		return err
	}

	fmt.Fprintf(file, "%s", c.stats)

	file, err = archive.Create(fileID + "-mqtt-client.json")
	if err != nil {
		return err
	}

	obj := struct {
		ConnectionOpen      bool
		PendingMessageCount int
		LastConnectionTimes []time.Time
		CurrentConnectDelay string
		ConsecutiveErrors   int
		LastReport          time.Time
		DisabledUntil       time.Time
		LastAttemptAt       time.Time
		LastAttemptError    string
		AttemptInProgress   bool
		ConnectionLostAt    time.Time
		ConnectionLostError string
		NextAttemptAt       time.Time
		PahoLastPingCheckAt time.Time
	}{
		ConnectionOpen:      c.isConnectionOpen(),
		PendingMessageCount: c.opts.ReloadState.PendingMessagesCount(),
		LastConnectionTimes: c.lastConnectionTimes,
		CurrentConnectDelay: c.currentConnectDelay.String(),
		ConsecutiveErrors:   c.consecutiveErrors,
		LastReport:          c.lastReport,
		DisabledUntil:       c.disabledUntil,
		LastAttemptAt:       c.lastAttemptAt,
		LastAttemptError:    errorString(c.lastAttemptErr),
		AttemptInProgress:   c.attemptInProgress,
		ConnectionLostAt:    c.connectionLostAt,
		ConnectionLostError: errorString(c.connectionLostErr),
		NextAttemptAt:       c.nextAttemptAt,
		PahoLastPingCheckAt: c.opts.ReloadState.LastPingCheckAt(),
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")

	return enc.Encode(obj)
}

// errorString returns the message of err, or an empty string when err is nil.
func errorString(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

// LastReport returns the date of last acknowledgment received.
func (c *Client) LastReport() time.Time {
	c.l.Lock()
	defer c.l.Unlock()

	return c.lastReport
}

// Disable will disable the MQTT connection until given time.
// To re-enable use ClearDisable().
func (c *Client) Disable(until time.Time) {
	c.l.Lock()
	defer c.l.Unlock()

	c.disabledUntil = until

	if c.disableNotify != nil {
		select {
		case c.disableNotify <- nil:
		default:
		}
	}
}

// ForceReconnect drops the current connection so that the client establishes a
// new one. Used when the server certificate changed: the connection is still
// usable, but it is pinned to the old certificate, and Envoy will close it for
// us at the end of its drain period - every connection at the same moment.
// Reconnecting on request lets that be spread out instead.
//
// The connection manager re-reads c.mqtt on every iteration, so clearing it here
// is enough: the reconnection happens on the next tick.
func (c *Client) ForceReconnect() {
	c.l.Lock()
	defer c.l.Unlock()

	if c.mqtt == nil {
		return
	}

	logger.V(1).Printf("%s MQTT reconnection requested", c.opts.ID)

	c.mqtt.Disconnect(100)
	c.mqtt = nil
}

func (c *Client) DisabledUntil() time.Time {
	c.l.Lock()
	defer c.l.Unlock()

	return c.disabledUntil
}

// ConnectionStatus tells when the client last tried to connect and when it will try again.
func (c *Client) ConnectionStatus() types.MQTTConnectionStatus {
	c.l.Lock()
	defer c.l.Unlock()

	return types.MQTTConnectionStatus{
		LastAttemptAt:     c.lastAttemptAt,
		LastAttemptErr:    c.lastAttemptErr,
		AttemptInProgress: c.attemptInProgress,
		ConnectionLostAt:  c.connectionLostAt,
		ConnectionLostErr: c.connectionLostErr,
		NextAttemptAt:     c.nextAttemptAt,
		DisabledUntil:     c.disabledUntil,
	}
}

func (c *Client) Disconnect(timeout time.Duration) {
	c.l.Lock()
	defer c.l.Unlock()

	if c.mqtt != nil {
		c.mqtt.Disconnect(uint(timeout.Milliseconds())) //nolint:gosec // timeout is always non-negative
	}

	c.mqtt = nil
}
