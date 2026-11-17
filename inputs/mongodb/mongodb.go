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
	"net/url"

	"github.com/bleemeo/glouton/inputs"
	"github.com/bleemeo/glouton/inputs/internal"

	"github.com/influxdata/telegraf"
	telegraf_inputs "github.com/influxdata/telegraf/plugins/inputs"
	"github.com/influxdata/telegraf/plugins/inputs/mongodb"
)

var errInvalidURL = errors.New("invalid MongoDB URL")

// New initialise mongodb.Input.
func New(mongoURL string) (telegraf.Input, error) {
	input, ok := telegraf_inputs.Inputs["mongodb"]
	if !ok {
		return nil, inputs.ErrDisabledInput
	}

	mongodbInput, ok := input().(*mongodb.MongoDB)
	if !ok {
		return nil, inputs.ErrUnexpectedType
	}

	mongodbInput.Servers = []string{mongoURL}
	// Don't fail the start when mongod doesn't answer: the input would not be created again
	// until the service changes. Each gather pings it instead, and errorReporter returns the
	// failure.
	mongodbInput.DisconnectedServersBehavior = "skip"

	u, err := url.Parse(mongoURL)
	if err != nil {
		// Not err, which holds the URL with its password.
		return nil, errInvalidURL
	}

	hasCredentials := u.User != nil
	// Asking whether mongod is an arbiter needs no authentication: don't send the password.
	u.User = nil
	helloURL := u.String()

	reporter := &errorReporter{
		input:          mongodbInput,
		address:        u.Host,
		hasCredentials: hasCredentials,
		isArbiter: func(ctx context.Context) (bool, error) {
			return helloArbiter(ctx, helloURL)
		},
	}

	return &internal.Input{
		Input:       reporter,
		Accumulator: newAccumulator(),
		Name:        "mongodb",
	}, nil
}

// newAccumulator derives the network counters, which transformMetrics renames.
func newAccumulator() internal.Accumulator {
	return internal.Accumulator{
		DifferentiatedMetrics: []string{"net_in_bytes_count", "net_out_bytes_count"},
		TransformMetrics:      transformMetrics,
	}
}

func transformMetrics(currentContext internal.GatherContext, fields map[string]float64, originalFields map[string]any) map[string]float64 {
	_ = currentContext
	_ = originalFields
	newFields := make(map[string]float64)

	for metricName, value := range fields {
		switch metricName {
		case "open_connections", "queued_reads", "queued_writes", "active_reads", "active_writes":
			newFields[metricName] = value
		case "net_in_bytes_count":
			newFields["net_in_bytes"] = value
		case "net_out_bytes_count":
			newFields["net_out_bytes"] = value
		case "queries_per_sec":
			newFields["queries"] = value
		}
	}

	return newFields
}
