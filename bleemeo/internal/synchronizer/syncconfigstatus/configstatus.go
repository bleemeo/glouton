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

// Package syncconfigstatus builds the config status Glouton reports on its Agent object, so
// that Bleemeo can tell a user about the issues of the configuration through a health check.
package syncconfigstatus

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
	"unicode/utf8"

	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
	"github.com/bleemeo/glouton/config"
	"github.com/bleemeo/glouton/version"
)

const (
	// minSendInterval is how often, at most, a changed value is sent: some warnings are added
	// one by one while Glouton starts, or come and go with the monitors.
	minSendInterval = time.Minute
	// failedRetryInterval is how long to wait after a failed attempt, so that a refused value
	// is not re-sent on every synchronization.
	failedRetryInterval = 15 * time.Minute
	// unchangedSendInterval is how often an unchanged value is sent again, so that its
	// generated_at tells Bleemeo the value is still current.
	unchangedSendInterval = 24 * time.Hour

	// maxIssues and maxMessageLength bound the size of the value: a warning may quote a whole
	// configuration value.
	maxIssues        = 100
	maxMessageLength = 1000
)

// Payload is the config status as sent to Bleemeo, the value of the Agent's config_status field.
type Payload struct {
	// GloutonVersion is the version of the Glouton that built the value.
	GloutonVersion string `json:"glouton_version"`
	// GeneratedAt is when the value was built. It is not part of the hash, or each build would
	// differ: an unchanged value is only sent again unchangedSendInterval after the API accepted it.
	GeneratedAt time.Time `json:"generated_at"`
	// Status is the most severe of all issues, those the limits left out included.
	Status config.Severity `json:"status"`
	// Issues are the errors first, then the warnings, each in the order Glouton found them.
	Issues []config.Issue `json:"issues"`
	// IssuesTotal is how many issues there are, those the limits left out included.
	IssuesTotal int `json:"issues_total"`

	hash string
}

// NewPayload builds the payload of the configuration warnings, within the limits of the API.
func NewPayload(warnings []error) Payload {
	status := config.NewStatus(warnings)
	issues := status.Issues[:min(len(status.Issues), maxIssues)]

	for i := range issues {
		// After config.NewStatus dropped the repetitions: two long ones may only differ once cut.
		issues[i].Message = truncate(issues[i].Message, maxMessageLength)
	}

	payload := Payload{
		GloutonVersion: version.Version,
		Status:         status.Status,
		Issues:         issues,
		IssuesTotal:    len(status.Issues),
	}

	payload.hash = hashPayload(payload)

	return payload
}

// stampedPayload is the payload of these warnings, built at now.
func stampedPayload(warnings []error, now time.Time) Payload {
	payload := NewPayload(warnings)
	// In UTC and to the second, as read when troubleshooting.
	payload.GeneratedAt = now.UTC().Truncate(time.Second)

	return payload
}

// truncate cuts s to at most maxLength bytes, without splitting a rune. Only the rune the cut
// falls in is dropped: invalid bytes before it are kept, the JSON encoding replaces them.
func truncate(s string, maxLength int) string {
	if len(s) <= maxLength {
		return s
	}

	cut := maxLength

	for i := 0; i < utf8.UTFMax && cut > 0 && !utf8.RuneStart(s[cut]); i++ {
		cut--
	}

	return s[:cut]
}

// hashPayload identifies a payload from all it holds but GeneratedAt. The version is part of
// it, so that an upgraded Glouton sends its value again, in the format it knows.
func hashPayload(payload Payload) string {
	h := sha256.New()

	// %q, so that the version cannot be confused with what follows.
	_, _ = fmt.Fprintf(h, "version %q\x00status %s\x00total %d\x00", payload.GloutonVersion, payload.Status, payload.IssuesTotal)

	for _, issue := range payload.Issues {
		// %q, so that a message cannot be confused with the next issue.
		_, _ = fmt.Fprintf(h, "%s %q\x00", issue.Severity, issue.Message)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// NeedSend tells whether payload must be sent, given what was last sent to agentID:
//   - right away when nothing was attempted yet, or the clock went back before the last attempt;
//   - failedRetryInterval after a failed attempt;
//   - when it is what the API last accepted, unchangedSendInterval after the API accepted it;
//   - minSendInterval after the last attempt otherwise.
func NeedSend(last bleemeoTypes.ConfigStatusSent, payload Payload, agentID string, now time.Time) bool {
	last = forAgent(last, agentID)

	switch {
	case last.LastAttemptAt.IsZero():
		return true
	case now.Before(last.LastAttemptAt):
		return true
	}

	since := now.Sub(last.LastAttemptAt)

	switch {
	case last.LastAttemptFailed:
		return since >= failedRetryInterval
	case payload.hash == last.Hash:
		return now.Sub(last.AcceptedAt) >= unchangedSendInterval
	default:
		return since >= minSendInterval
	}
}

// forAgent returns what was sent to agentID: nothing when last was sent to another agent.
func forAgent(last bleemeoTypes.ConfigStatusSent, agentID string) bleemeoTypes.ConfigStatusSent {
	if last.AgentID != agentID {
		return bleemeoTypes.ConfigStatusSent{AgentID: agentID}
	}

	return last
}

// Sent is what to record once the API accepted payload for agentID, at now.
func Sent(payload Payload, agentID string, now time.Time) bleemeoTypes.ConfigStatusSent {
	return bleemeoTypes.ConfigStatusSent{
		AgentID:       agentID,
		Hash:          payload.hash,
		AcceptedAt:    now,
		LastAttemptAt: now,
	}
}

// SendFailed is what to record when sending to agentID failed or was refused, at now. What
// the API last accepted is kept: it still is what the API has.
func SendFailed(last bleemeoTypes.ConfigStatusSent, agentID string, now time.Time) bleemeoTypes.ConfigStatusSent {
	last = forAgent(last, agentID)
	last.LastAttemptAt = now
	last.LastAttemptFailed = true

	return last
}
