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

import "slices"

// Severity tells how much a configuration issue matters.
type Severity string

const (
	// SeverityOK is only used as the Status's Status, when there is no issue.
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

// Status sums up the configuration warnings.
type Status struct {
	// Status is the most severe of all issues.
	Status Severity `json:"status"`
	// Issues are the errors first, then the warnings, each in the order Glouton found them.
	Issues []Issue `json:"issues"`
}

// SeverityOf returns the severity of a configuration warning: only a deprecation breaks nothing.
func SeverityOf(err error) Severity {
	if IsDeprecation(err) {
		return SeverityWarning
	}

	return SeverityError
}

// NewStatus builds the status of the configuration warnings. A warning repeated is only listed once.
func NewStatus(warnings []error) Status {
	issues := make([]Issue, 0, len(warnings))
	seen := make(map[Issue]bool, len(warnings))
	status := SeverityOK

	for _, warning := range warnings {
		if warning == nil {
			continue
		}

		issue := Issue{Severity: SeverityOf(warning), Message: warning.Error()}
		if seen[issue] {
			continue
		}

		seen[issue] = true
		issues = append(issues, issue)

		if issue.Severity == SeverityError || status == SeverityOK {
			status = issue.Severity
		}
	}

	slices.SortStableFunc(issues, func(a, b Issue) int {
		return severityRank(a.Severity) - severityRank(b.Severity)
	})

	return Status{Status: status, Issues: issues}
}

// severityRank orders the errors before the warnings.
func severityRank(severity Severity) int {
	if severity == SeverityError {
		return 0
	}

	return 1
}
