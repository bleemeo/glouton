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
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bleemeo/glouton/inputs/internal"

	"github.com/influxdata/telegraf"
	"github.com/influxdata/telegraf/models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/x/mongo/driver/auth"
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

// codeUnauthorized is the code of MongoDB's Unauthorized error: a command refused to a client
// that didn't authenticate, or to a user without the privilege.
const codeUnauthorized = 13

const (
	// helloTimeout bounds asking mongod whether it is an arbiter.
	helloTimeout = 2 * time.Second
	// arbiterTTL is how long the answer is kept: a member not initiated yet when first asked can
	// be added as an arbiter later.
	arbiterTTL = 10 * time.Minute
)

// The causes of a refused gather, which the driver's errors don't tell.
var (
	errCredentialsRefused = errors.New("MongoDB refused the username and password of the service's configuration")
	errAuthRequired       = errors.New("MongoDB requires authentication: set username and password in the service's configuration")
	errMissingRole        = errors.New("the MongoDB user of the service's configuration lacks the clusterMonitor role")
	errArbiter            = errors.New("this mongod is a replica set arbiter: arbiters hold no data and can't be monitored when authentication is enabled")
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

	input telegrafInput
	// address is mongod's host and port, for the logs.
	address string
	// hasCredentials tells whether the input authenticates.
	hasCredentials bool
	// isArbiter asks mongod whether it is a replica set arbiter.
	isArbiter func(ctx context.Context) (bool, error)
	logger    *errorsLogger

	l sync.Mutex
	// arbiter is isArbiter's last answer, asked at arbiterAt.
	arbiter   bool
	arbiterAt time.Time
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

	gatherErr := r.input.Gather(acc)

	errs := r.logger.take()
	for i, err := range errs {
		errs[i] = r.explain(err)
	}

	return errors.Join(append([]error{gatherErr}, errs...)...)
}

// explain adds the cause of a refused gather to its error, which stays wrapped: it tells
// whether mongod answered.
func (r *errorReporter) explain(err error) error {
	if errors.As(err, new(*auth.Error)) {
		return explainedError{cause: errCredentialsRefused, err: err}
	}

	var cmdErr mongo.CommandError
	if !errors.As(err, &cmdErr) || !cmdErr.HasErrorCode(codeUnauthorized) {
		return err
	}

	// Asked first, as credentials don't help: the driver never authenticates to an arbiter,
	// which has no users anyway.
	switch {
	case r.askArbiter():
		return explainedError{cause: errArbiter, err: err}
	case !r.hasCredentials:
		return explainedError{cause: errAuthRequired, err: err}
	default:
		return explainedError{cause: errMissingRole, err: err}
	}
}

// explainedError is the cause of a refused gather, then the driver's error. Its text names the
// command the driver's error quotes, without the rest of the command document: the session's
// lsid and $clusterTime in it change on every gather, and so would the service's error.
type explainedError struct {
	cause error
	err   error
}

func (e explainedError) Error() string {
	text := e.err.Error()

	// "not authorized on admin to execute command { serverStatus: 1, recordStats: 0, lsid: …".
	if before, document, ok := strings.Cut(text, " { "); ok {
		command, _, _ := strings.Cut(document, ":")
		text = before + " " + command
	}

	return e.cause.Error() + ": " + text
}

func (e explainedError) Unwrap() []error {
	return []error{e.cause, e.err}
}

// askArbiter tells whether mongod is a replica set arbiter, asking it at most once per
// arbiterTTL. A failure to ask reads as not an arbiter, and is asked again on the next gather.
func (r *errorReporter) askArbiter() bool {
	r.l.Lock()
	defer r.l.Unlock()

	if !r.arbiterAt.IsZero() && time.Since(r.arbiterAt) < arbiterTTL {
		return r.arbiter
	}

	if r.isArbiter == nil {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), helloTimeout)
	defer cancel()

	arbiter, err := r.isArbiter(ctx)
	if err != nil {
		r.logger.Logger.Debugf("Unable to ask MongoDB at %s whether it is an arbiter: %v", r.address, err)

		return false
	}

	r.arbiter = arbiter
	r.arbiterAt = time.Now()

	return arbiter
}

// helloArbiter asks the mongod of helloURL, which has no credentials, whether it is a replica set
// arbiter. hello needs no authentication, and an arbiter answers it.
func helloArbiter(ctx context.Context, helloURL string) (bool, error) {
	opts := options.Client().ApplyURI(helloURL).SetServerSelectionTimeout(helloTimeout).SetConnectTimeout(helloTimeout)

	client, err := mongo.Connect(ctx, opts)
	if err != nil {
		return false, err
	}

	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), helloTimeout)
		defer cancel()

		_ = client.Disconnect(ctx)
	}()

	var answer struct {
		ArbiterOnly bool `bson:"arbiterOnly"`
	}

	err = client.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&answer)

	return answer.ArbiterOnly, err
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
