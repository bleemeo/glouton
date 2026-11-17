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

package mongodb

import (
	"errors"
	"fmt"
	"sync"

	"github.com/bleemeo/glouton/inputs/internal"

	"github.com/influxdata/telegraf"
	"github.com/influxdata/telegraf/models"
)

// Formats of the messages Telegraf's MongoDB input logs instead of returning an error. A
// Telegraf upgrade that words the ping's otherwise makes discovery's TestUnreachableDetected
// fail; the gather's needs a MongoDB to be checked.
const (
	// fmtGatherFailed is logged when a gather fails, such as serverStatus refused.
	fmtGatherFailed = "Failed to gather data: %s"
	// fmtPingFailed is logged, at debug level, when the ping before a gather fails with
	// disconnected_servers_behavior "skip".
	fmtPingFailed = "Failed to ping server: %s"
	// fmtStartPingFailed is logged when the ping of the start fails with
	// disconnected_servers_behavior "skip": the gathers report it.
	fmtStartPingFailed = "Unable to ping MongoDB: %s"
)

// telegrafInput is Telegraf's MongoDB input.
type telegrafInput interface {
	telegraf.ServiceInput
	telegraf.Initializer
}

// errorReporter returns, as the error of a gather, the errors Telegraf's MongoDB input only
// logs, so that they reach the service's status and Glouton's usual log naming the service.
type errorReporter struct {
	// Log is set by Glouton as for any Telegraf input: errorReporter declares its own, as
	// models.SetLoggerOnPlugin sets the Log field of the struct it is given.
	Log telegraf.Logger `toml:"-"`

	input   telegrafInput
	address string
	logger  *errorsLogger
}

func (r *errorReporter) SampleConfig() string {
	return r.input.SampleConfig()
}

// Init gives Telegraf's input a logger that records its errors, then initializes it.
func (r *errorReporter) Init() error {
	next := r.Log
	if next == nil {
		next = internal.NewLogger()
	}

	r.logger = &errorsLogger{Logger: next, address: r.address}
	models.SetLoggerOnPlugin(r.input, r.logger)

	return r.input.Init()
}

func (r *errorReporter) Start(acc telegraf.Accumulator) error {
	return r.input.Start(acc)
}

func (r *errorReporter) Stop() {
	r.input.Stop()
}

// Gather runs Telegraf's gather and returns the errors it logged meanwhile.
func (r *errorReporter) Gather(acc telegraf.Accumulator) error {
	if r.logger == nil {
		return r.input.Gather(acc)
	}

	r.logger.take()

	err := r.input.Gather(acc)

	return errors.Join(append([]error{err}, r.logger.take()...)...)
}

// errorsLogger records the errors Telegraf's MongoDB input logs about a gather, and passes every
// message on to Glouton's logger. The recorded errors are only logged at debug level: as for the
// other inputs, the registry logs the failed gather with the service's name.
type errorsLogger struct {
	telegraf.Logger

	address string

	l    sync.Mutex
	errs []error
}

func (l *errorsLogger) Errorf(format string, args ...any) {
	switch format {
	case fmtGatherFailed:
		l.record(format, args)
		l.debugWithAddress(format, args)
	case fmtStartPingFailed:
		l.Logger.Debugf(format, args...)
	default:
		l.Logger.Errorf(format, args...)
	}
}

func (l *errorsLogger) Debugf(format string, args ...any) {
	if format == fmtPingFailed {
		l.record(format, args)
		l.debugWithAddress(format, args)

		return
	}

	l.Logger.Debugf(format, args...)
}

func (l *errorsLogger) debugWithAddress(format string, args []any) {
	l.Logger.Debugf("MongoDB at %s: "+format, append([]any{l.address}, args...)...)
}

// record keeps the error of a message, as is so that it can be told whether the service
// answered.
func (l *errorsLogger) record(format string, args []any) {
	var err error

	if len(args) == 1 {
		err, _ = args[0].(error)
	}

	if err == nil {
		err = fmt.Errorf(format, args...) //nolint:err113
	}

	l.l.Lock()
	defer l.l.Unlock()

	l.errs = append(l.errs, err)
}

// take returns the errors recorded since the last call.
func (l *errorsLogger) take() []error {
	l.l.Lock()
	defer l.l.Unlock()

	errs := l.errs
	l.errs = nil

	return errs
}
