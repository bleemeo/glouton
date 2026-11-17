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
	"strings"
	"testing"

	"github.com/bleemeo/glouton/inputs/internal"

	"github.com/influxdata/telegraf"
	"github.com/influxdata/telegraf/plugins/inputs/mongodb"
)

var (
	errUnauthorized = errors.New("(Unauthorized) Command serverStatus requires authentication")
	errPing         = errors.New("server selection error: context deadline exceeded")
)

// fakeInput logs like Telegraf's MongoDB input does on each gather.
type fakeInput struct {
	Log telegraf.Logger

	logs func(telegraf.Logger)
}

func (f *fakeInput) SampleConfig() string             { return "" }
func (f *fakeInput) Init() error                      { return nil }
func (f *fakeInput) Start(telegraf.Accumulator) error { return nil }
func (f *fakeInput) Stop()                            {}
func (f *fakeInput) Gather(telegraf.Accumulator) error {
	f.logs(f.Log)

	return nil
}

// recordingLogger keeps the messages logged at error and debug level.
type recordingLogger struct {
	telegraf.Logger

	errors []string
	debugs []string
}

func (l *recordingLogger) Errorf(format string, args ...any) {
	l.errors = append(l.errors, fmt.Sprintf(format, args...))
}

func (l *recordingLogger) Debugf(format string, args ...any) {
	l.debugs = append(l.debugs, fmt.Sprintf(format, args...))
}

// TestErrorReporter checks the errors Telegraf only logs are returned by the gather that logged
// them, as they are, and only logged at debug level, as the registry logs the failed gather. The
// other messages keep their level.
func TestErrorReporter(t *testing.T) {
	cases := []struct {
		name      string
		logs      func(telegraf.Logger)
		wantErrs  []error
		wantDebug string
		wantError string
	}{
		{
			name:      "gather failed",
			logs:      func(l telegraf.Logger) { l.Errorf(fmtGatherFailed, errUnauthorized) },
			wantErrs:  []error{errUnauthorized},
			wantDebug: "MongoDB at 172.20.0.2:27017: Failed to gather data: (Unauthorized)",
		},
		{
			name:      "ping failed",
			logs:      func(l telegraf.Logger) { l.Debugf(fmtPingFailed, errPing) },
			wantErrs:  []error{errPing},
			wantDebug: "MongoDB at 172.20.0.2:27017: Failed to ping server: server selection error",
		},
		{
			name:      "start ping failed",
			logs:      func(l telegraf.Logger) { l.Errorf(fmtStartPingFailed, errPing) },
			wantDebug: "Unable to ping MongoDB: server selection error",
		},
		{
			name: "other errors",
			logs: func(l telegraf.Logger) {
				l.Error("unable to get oplog stats: mongo: no documents in result")
				l.Errorf("Error getting db stats from %q: %v", "local", errUnauthorized)
			},
			wantError: `Error getting db stats from "local"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logger := &recordingLogger{Logger: internal.NewLogger()}
			fake := &fakeInput{logs: tc.logs}
			reporter := &errorReporter{Log: logger, input: fake, address: "172.20.0.2:27017"}

			if err := reporter.Init(); err != nil {
				t.Fatal(err)
			}

			err := reporter.Gather(nil)

			if len(tc.wantErrs) == 0 && err != nil {
				t.Errorf("Gather() = %v, want no error", err)
			}

			for _, want := range tc.wantErrs {
				if !errors.Is(err, want) {
					t.Errorf("Gather() = %v, want %v", err, want)
				}
			}

			if tc.wantDebug != "" && !strings.Contains(strings.Join(logger.debugs, "\n"), tc.wantDebug) {
				t.Errorf("logged at debug level %q, want %q", logger.debugs, tc.wantDebug)
			}

			if tc.wantError == "" && len(logger.errors) > 0 {
				t.Errorf("logged at error level %q, want nothing", logger.errors)
			}

			if !strings.Contains(strings.Join(logger.errors, "\n"), tc.wantError) {
				t.Errorf("logged at error level %q, want %q", logger.errors, tc.wantError)
			}

			// The next gather doesn't report the errors of the previous one.
			fake.logs = func(telegraf.Logger) {}

			if err := reporter.Gather(nil); err != nil {
				t.Errorf("second Gather() = %v, want no error", err)
			}
		})
	}
}

// TestNew checks the input doesn't fail to start when mongod doesn't answer, as it would not be
// created again until the service changes, and logs the address without the credentials.
func TestNew(t *testing.T) {
	input, err := New("mongodb://user:secret@127.0.0.1:27017/?directConnection=true")
	if err != nil {
		t.Fatal(err)
	}

	wrapper, ok := input.(*internal.Input)
	if !ok {
		t.Fatalf("input is %T, want an internal.Input", input)
	}

	reporter, ok := wrapper.Input.(*errorReporter)
	if !ok {
		t.Fatalf("input is %T, want an errorReporter", wrapper.Input)
	}

	telegrafInput, ok := reporter.input.(*mongodb.MongoDB)
	if !ok {
		t.Fatalf("Telegraf input is %T, want a mongodb.MongoDB", reporter.input)
	}

	if got := telegrafInput.DisconnectedServersBehavior; got != "skip" {
		t.Errorf("disconnected_servers_behavior = %q, want skip", got)
	}

	if reporter.address != "127.0.0.1:27017" {
		t.Errorf("address = %q, want the host without the credentials", reporter.address)
	}
}
