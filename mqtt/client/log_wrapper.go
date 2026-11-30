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

	"github.com/bleemeo/glouton/logger"
)

// pingCheckMessage is the message paho's keepalive goroutine logs each time it checks the connection.
const pingCheckMessage = "ping check"

// pahoLogHandler is the slog.Handler given to each paho client.
//
// It forwards paho's logs to Glouton's logger, and calls onPingCheck each time
// paho's keepalive goroutine checks the connection. This tells whether this goroutine
// is still running: when it gets stuck, the connection looks open but nothing is
// sent or received anymore. See maxDelayWithoutPing.
//
// Paho also sends each record to its global loggers (paho.DEBUG & co), so those
// must be left to their default no-op loggers, or each line would be logged twice.
type pahoLogHandler struct {
	text        slog.Handler
	onPingCheck func()
}

func newPahoLogHandler(onPingCheck func()) *pahoLogHandler {
	return &pahoLogHandler{
		text: slog.NewTextHandler(pahoLogWriter{}, &slog.HandlerOptions{
			Level:       slog.LevelDebug,
			ReplaceAttr: removeTime,
		}),
		onPingCheck: onPingCheck,
	}
}

// Enabled always returns true: the ping check is logged at the debug level, and
// Glouton's logger keeps the lines it doesn't print in its buffer.
func (h *pahoLogHandler) Enabled(context.Context, slog.Level) bool {
	return true
}

func (h *pahoLogHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == pingCheckMessage {
		h.onPingCheck()
	}

	return h.text.Handle(ctx, record)
}

func (h *pahoLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &pahoLogHandler{
		text:        h.text.WithAttrs(attrs),
		onPingCheck: h.onPingCheck,
	}
}

func (h *pahoLogHandler) WithGroup(name string) slog.Handler {
	return &pahoLogHandler{
		text:        h.text.WithGroup(name),
		onPingCheck: h.onPingCheck,
	}
}

// removeTime removes the time from the lines, Glouton's logger already adds it.
func removeTime(groups []string, attr slog.Attr) slog.Attr {
	if len(groups) == 0 && attr.Key == slog.TimeKey {
		return slog.Attr{}
	}

	return attr
}

// pahoLogWriter writes the lines of the text handler to Glouton's logger.
type pahoLogWriter struct{}

func (pahoLogWriter) Write(p []byte) (int, error) {
	// The text handler ends each line with a newline, which Glouton's logger already adds.
	logger.V(2).Printf("%s", bytes.TrimSuffix(p, []byte("\n")))

	return len(p), nil
}
