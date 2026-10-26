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

package syncconfigstatus

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
	"github.com/bleemeo/glouton/config"
	"github.com/google/go-cmp/cmp"
)

const testAgent = "agent-id"

var t0 = time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC) //nolint:gochecknoglobals

// deprecationWarning returns the warning config.Load gives for a deprecated setting.
func deprecationWarning(t *testing.T) error {
	t.Helper()

	_, _, warnings, err := config.Load(false, false, "testdata/deprecated.conf")
	if err != nil {
		t.Fatal(err)
	}

	if len(warnings) != 1 {
		t.Fatalf("expected one warning, got %v", warnings)
	}

	return warnings[0]
}

func TestSeverityOf(t *testing.T) {
	deprecated := deprecationWarning(t)

	tests := []struct {
		name string
		err  error
		want Severity
	}{
		{name: "deprecated setting", err: deprecated, want: SeverityWarning},
		{name: "invalid value", err: fmt.Errorf("%w: bad value", config.ErrInvalidValue), want: SeverityError},
		{name: "misconfiguration", err: fmt.Errorf("%w: conflicting settings", config.ErrMissconfiguration), want: SeverityError},
		{name: "unknown error", err: errors.New("unable to start receiver"), want: SeverityError}, //nolint:err113
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SeverityOf(tt.err); got != tt.want {
				t.Errorf("SeverityOf(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

func TestNewPayload(t *testing.T) {
	deprecated := deprecationWarning(t)
	invalid := fmt.Errorf("%w: bad value", config.ErrInvalidValue)
	unknown := errors.New("unable to start receiver") //nolint:err113

	tests := []struct {
		name       string
		warnings   []error
		wantStatus Severity
		wantIssues []Issue
	}{
		{
			name:       "no warning",
			wantStatus: SeverityOK,
			wantIssues: []Issue{},
		},
		{
			name:       "only deprecations",
			warnings:   []error{deprecated},
			wantStatus: SeverityWarning,
			wantIssues: []Issue{{Severity: SeverityWarning, Message: deprecated.Error()}},
		},
		{
			name:       "errors come first, each kind in order, repetitions dropped",
			warnings:   []error{deprecated, unknown, nil, invalid, unknown},
			wantStatus: SeverityError,
			wantIssues: []Issue{
				{Severity: SeverityError, Message: unknown.Error()},
				{Severity: SeverityError, Message: invalid.Error()},
				{Severity: SeverityWarning, Message: deprecated.Error()},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := NewPayload(tt.warnings)

			if payload.Status != tt.wantStatus {
				t.Errorf("Status = %q, want %q", payload.Status, tt.wantStatus)
			}

			if diff := cmp.Diff(tt.wantIssues, payload.Issues); diff != "" {
				t.Errorf("Issues mismatch (-want +got):\n%s", diff)
			}

			if payload.IssuesTotal != len(tt.wantIssues) {
				t.Errorf("IssuesTotal = %d, want %d", payload.IssuesTotal, len(tt.wantIssues))
			}
		})
	}
}

func TestTruncate(t *testing.T) {
	tests := []struct {
		name string
		s    string
		want string
	}{
		{name: "short enough", s: "abcdef", want: "abcdef"},
		{name: "ascii", s: "abcdefgh", want: "abcdef"},
		{name: "cut inside a rune", s: "abcdeé", want: "abcde"},
		{name: "cut after a rune", s: "abcdéfg", want: "abcdé"},
		// An invalid byte before the cut is kept: the message must not shrink to it.
		{name: "invalid byte before the cut", s: "a\xffcdefgh", want: "a\xffcdef"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := truncate(tt.s, 6); got != tt.want {
				t.Errorf("truncate(%q, 6) = %q, want %q", tt.s, got, tt.want)
			}
		})
	}
}

// TestNewPayloadLimits checks that a long list keeps its errors and its status, and that a long
// message is cut on a rune boundary.
func TestNewPayloadLimits(t *testing.T) {
	deprecated := deprecationWarning(t)
	warnings := make([]error, 0, maxIssues+2)

	for i := range maxIssues {
		warnings = append(warnings, fmt.Errorf("%w %d", deprecated, i))
	}

	warnings = append(warnings, fmt.Errorf("%w: %s", config.ErrInvalidValue, strings.Repeat("é", maxMessageLength)))

	payload := NewPayload(warnings)

	if payload.Status != SeverityError {
		t.Errorf("Status = %q, want %q", payload.Status, SeverityError)
	}

	if len(payload.Issues) != maxIssues || payload.IssuesTotal != maxIssues+1 {
		t.Fatalf("got %d issues out of %d, want %d out of %d", len(payload.Issues), payload.IssuesTotal, maxIssues, maxIssues+1)
	}

	message := payload.Issues[0].Message
	if payload.Issues[0].Severity != SeverityError || !strings.HasPrefix(message, config.ErrInvalidValue.Error()) {
		t.Errorf("first issue = %v, want the invalid value", payload.Issues[0])
	}

	if len(message) > maxMessageLength || len(message) < maxMessageLength-1 || !utf8.ValidString(message) {
		t.Errorf("message of %d bytes, valid UTF-8: %v; want up to %d bytes", len(message), utf8.ValidString(message), maxMessageLength)
	}
}

// TestNewPayloadLongMessagesDifferingOnceCut checks that two warnings are both counted when
// they only differ past maxMessageLength.
func TestNewPayloadLongMessagesDifferingOnceCut(t *testing.T) {
	prefix := strings.Repeat("x", maxMessageLength)
	payload := NewPayload([]error{
		fmt.Errorf("%w: %s first", config.ErrInvalidValue, prefix),
		fmt.Errorf("%w: %s second", config.ErrInvalidValue, prefix),
	})

	if len(payload.Issues) != 2 || payload.IssuesTotal != 2 {
		t.Errorf("got %d issues out of %d, want 2 out of 2", len(payload.Issues), payload.IssuesTotal)
	}
}

// TestPayloadHash checks that the hash ignores when the payload was built, but not its content.
func TestPayloadHash(t *testing.T) {
	invalid := fmt.Errorf("%w: bad value", config.ErrInvalidValue)

	first := stampedPayload([]error{invalid}, t0)
	later := stampedPayload([]error{invalid}, t0.Add(time.Hour))
	none := stampedPayload(nil, t0)

	if first.hash != later.hash {
		t.Error("the same warnings built at another time hash differently")
	}

	if first.hash == none.hash {
		t.Error("different warnings hash the same")
	}
}

func TestNeedSend(t *testing.T) {
	payload := NewPayload([]error{fmt.Errorf("%w: bad value", config.ErrInvalidValue)})
	other := NewPayload(nil)
	accepted := Sent(payload, testAgent, t0)

	tests := []struct {
		name    string
		last    bleemeoTypes.ConfigStatusSent
		payload Payload
		now     time.Time
		want    bool
	}{
		{name: "nothing sent yet", payload: payload, now: t0, want: true},
		{name: "sent to another agent", last: Sent(payload, "other-agent", t0), payload: payload, now: t0, want: true},
		{name: "clock went back", last: accepted, payload: payload, now: t0.Add(-time.Second), want: true},
		{name: "unchanged", last: accepted, payload: payload, now: t0.Add(time.Hour), want: false},
		{name: "unchanged for a day", last: accepted, payload: payload, now: t0.Add(unchangedSendInterval), want: true},
		{name: "changed too soon", last: accepted, payload: other, now: t0.Add(minSendInterval - time.Second), want: false},
		{name: "changed", last: accepted, payload: other, now: t0.Add(minSendInterval), want: true},
		{
			name:    "failed recently",
			last:    SendFailed(accepted, testAgent, t0.Add(time.Hour)),
			payload: other,
			now:     t0.Add(time.Hour + failedRetryInterval - time.Second),
			want:    false,
		},
		{
			name:    "failed a while ago",
			last:    SendFailed(accepted, testAgent, t0.Add(time.Hour)),
			payload: other,
			now:     t0.Add(time.Hour + failedRetryInterval),
			want:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NeedSend(tt.last, tt.payload, testAgent, tt.now); got != tt.want {
				t.Errorf("NeedSend() = %v, want %v", got, tt.want)
			}
		})
	}
}
