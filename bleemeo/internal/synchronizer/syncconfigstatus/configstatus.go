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
// that Bleemeo can tell a user about the issues of the configuration through a health check,
// rather than through the agent_config_warning metric.
package syncconfigstatus

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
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

// Severity tells how much an issue matters.
type Severity string

const (
	// SeverityOK is only used as the Payload's Status, when there is no issue.
	SeverityOK Severity = "ok"
	// SeverityWarning is an issue that breaks nothing, such as a deprecated setting.
	SeverityWarning Severity = "warning"
	// SeverityError is an issue that keeps part of the configuration from being applied, such
	// as an unreadable file or an invalid value.
	SeverityError Severity = "error"
)

// Issue is one configuration warning.
type Issue struct {
	Severity Severity `json:"severity"`
	Message  string   `json:"message"`
}

// Payload is the config status as sent to Bleemeo, the value of the Agent's config_status field.
type Payload struct {
	// GloutonVersion is the version of the Glouton that built the value.
	GloutonVersion string `json:"glouton_version"`
	// GeneratedAt is when the value was built. It is not part of the hash, or each build would
	// differ: an unchanged value is only sent again unchangedSendInterval after the API accepted it.
	GeneratedAt time.Time `json:"generated_at"`
	// Status is the most severe of all issues, those the limits left out included.
	Status Severity `json:"status"`
	// Issues are the errors first, then the warnings, each in the order Glouton found them.
	Issues []Issue `json:"issues"`
	// IssuesTotal is how many issues there are, those the limits left out included.
	IssuesTotal int `json:"issues_total"`

	hash string
}

// SeverityOf returns the severity of a configuration warning: only a deprecation breaks nothing.
func SeverityOf(err error) Severity {
	if config.IsDeprecation(err) {
		return SeverityWarning
	}

	return SeverityError
}

// NewPayload builds the payload of the configuration warnings. A warning repeated is only listed once.
func NewPayload(warnings []error) Payload {
	issues := make([]Issue, 0, len(warnings))
	seen := make(map[Issue]bool, len(warnings))
	status := SeverityOK

	for _, warning := range warnings {
		if warning == nil {
			continue
		}

		// Repetitions are dropped on the whole message: two long ones may only differ once cut.
		issue := Issue{Severity: SeverityOf(warning), Message: warning.Error()}
		if seen[issue] {
			continue
		}

		seen[issue] = true

		issue.Message = truncate(issue.Message, maxMessageLength)
		issues = append(issues, issue)

		if issue.Severity == SeverityError || status == SeverityOK {
			status = issue.Severity
		}
	}

	slices.SortStableFunc(issues, func(a, b Issue) int {
		return severityRank(a.Severity) - severityRank(b.Severity)
	})

	payload := Payload{
		GloutonVersion: version.Version,
		Status:         status,
		Issues:         issues[:min(len(issues), maxIssues)],
		IssuesTotal:    len(issues),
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

// severityRank orders the errors before the warnings.
func severityRank(severity Severity) int {
	if severity == SeverityError {
		return 0
	}

	return 1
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
