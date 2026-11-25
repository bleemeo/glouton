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

package config

import (
	"errors"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestSeverityOf(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want Severity
	}{
		{name: "deprecated setting", err: fmt.Errorf("%w: old, use new instead", errSettingsDeprecated), want: SeverityWarning},
		{name: "deprecated environment variable", err: fmt.Errorf("%w: OLD, use NEW instead", errDeprecatedEnv), want: SeverityWarning},
		{name: "invalid value", err: fmt.Errorf("%w: bad value", ErrInvalidValue), want: SeverityError},
		{name: "misconfiguration", err: fmt.Errorf("%w: conflicting settings", ErrMissconfiguration), want: SeverityError},
		{name: "unknown error", err: errors.New("unable to start receiver"), want: SeverityError}, //nolint:err113
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := SeverityOf(tt.err); got != tt.want {
				t.Errorf("SeverityOf(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

func TestNewStatus(t *testing.T) {
	t.Parallel()

	deprecated := fmt.Errorf("%w: old, use new instead", errSettingsDeprecated)
	invalid := fmt.Errorf("%w: bad value", ErrInvalidValue)
	unknown := errors.New("unable to start receiver") //nolint:err113

	tests := []struct {
		name     string
		warnings []error
		want     Status
	}{
		{
			name: "no warning",
			want: Status{Status: SeverityOK, Issues: []Issue{}},
		},
		{
			name:     "only deprecations",
			warnings: []error{deprecated},
			want:     Status{Status: SeverityWarning, Issues: []Issue{{Severity: SeverityWarning, Message: deprecated.Error()}}},
		},
		{
			name:     "errors come first, each kind in order, repetitions dropped",
			warnings: []error{deprecated, unknown, nil, invalid, unknown},
			want: Status{
				Status: SeverityError,
				Issues: []Issue{
					{Severity: SeverityError, Message: unknown.Error()},
					{Severity: SeverityError, Message: invalid.Error()},
					{Severity: SeverityWarning, Message: deprecated.Error()},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if diff := cmp.Diff(tt.want, NewStatus(tt.warnings)); diff != "" {
				t.Errorf("NewStatus() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
