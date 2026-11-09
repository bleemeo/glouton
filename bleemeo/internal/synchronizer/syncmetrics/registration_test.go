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

package syncmetrics

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/bleemeo/bleemeo-go"
	"github.com/bleemeo/glouton/bleemeo/internal/cache"
	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/bleemeoapi"
	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/types"
	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
	gloutonTypes "github.com/bleemeo/glouton/types"
)

const (
	testAccountID   = "account-id"
	testOtherAgent  = "snmp-agent-id"
	bodyTooMany     = `{"label":["Too many metrics"]}`
	bodyTooManyCust = `{"label":["Too many non standard metrics"]}`
)

// registerClient registers up to limit metrics per agent, then refuses them with a 400 and body.
// Any other call panics.
type registerClient struct {
	types.Client

	limit   int
	body    string
	byAgent map[string]int
	calls   int
	refused int
}

func (c *registerClient) RegisterMetric(_ context.Context, payload bleemeoapi.MetricPayload) (bleemeoapi.MetricPayload, error) {
	c.calls++

	if c.byAgent[payload.AgentID] >= c.limit {
		c.refused++

		return bleemeoapi.MetricPayload{}, &bleemeo.APIError{StatusCode: http.StatusBadRequest, Response: []byte(c.body)}
	}

	c.byAgent[payload.AgentID]++
	payload.ID = strconv.Itoa(c.calls)

	return payload, nil
}

// otherAgentMetric is a metric of another agent than Glouton's.
func otherAgentMetric(name string) labelsMetric {
	return labelsMetric{
		lbls:        map[string]string{gloutonTypes.LabelName: name},
		annotations: gloutonTypes.MetricAnnotations{BleemeoAgentID: testOtherAgent},
	}
}

// newRegisterer returns a registerer whose account config is complete, which knows the other
// agent, and doesn't wait between the refused registrations.
func newRegisterer(client *registerClient, fails []bleemeoTypes.MetricRegistration) (*metricRegisterer, *cache.Cache) {
	c := &cache.Cache{}
	c.SetAccountID(testAccountID)
	c.SetAgentTypes([]bleemeoTypes.AgentType{{ID: "agent-type-id", Name: bleemeo.AgentType_Agent}})
	// The account config is only complete with a config of the agent's type.
	c.SetConfigs([]bleemeoTypes.Config{
		{ID: "allowlist-id", Type: bleemeoTypes.ConfigTypeAgentMetricsAllowlist, Account: testAccountID, AgentType: "agent-type-id"},
	})
	c.SetAgentList([]bleemeoTypes.Agent{{ID: testOtherAgent, AccountID: testAccountID}})
	c.SetMetricRegistrationsFail(fails)

	s, _ := newExecution(types.Option{Cache: c}, time.Time{})
	s.sleep = func(time.Duration) {}

	client.byAgent = make(map[string]int)

	return newMetricRegisterer(s, client), c
}

func metricsNamed(prefix string, count int) []gloutonTypes.Metric {
	metrics := make([]gloutonTypes.Metric, 0, count)

	for i := range count {
		metrics = append(metrics, fakeMetric{label: fmt.Sprintf("%s%03d", prefix, i)})
	}

	return metrics
}

// TestRegistrationTotalLimit checks the metrics of an agent are no longer sent once the API
// refused one with "Too many metrics", without failing the registration, while the metrics of
// other agents still register.
func TestRegistrationTotalLimit(t *testing.T) {
	t.Parallel()

	customKey := fmt.Sprintf(`__name__="metric005",instance_uuid=%q`, testAgentID)
	client := &registerClient{limit: 3, body: bodyTooMany}
	mr, c := newRegisterer(client, []bleemeoTypes.MetricRegistration{
		{LabelsText: customKey, LastFailAt: testNow().Add(-time.Hour), FailCounter: 1, LastFailKind: bleemeoTypes.FailureTooManyCustomMetrics},
	})
	// The custom metric is retried, like on a cache refresh.
	mr.s.retryableMetricFailure[bleemeoTypes.FailureTooManyCustomMetrics] = true

	metrics := append(
		metricsNamed("metric", 6),
		otherAgentMetric("ifInOctets"),
		otherAgentMetric("ifOutOctets"),
	)

	if err := mr.registerMetrics(t.Context(), metrics); err != nil {
		t.Fatalf("registerMetrics() = %v, want nil", err)
	}

	// agent_status and 2 metrics of Glouton's agent, 1 refused, the 2 metrics of the other agent.
	if client.calls != 6 || client.refused != 1 {
		t.Errorf("RegisterMetric called %d times, %d refused, want 6 and 1", client.calls, client.refused)
	}

	if client.byAgent[testOtherAgent] != 2 {
		t.Errorf("%d metrics of the other agent registered, want 2", client.byAgent[testOtherAgent])
	}

	fails := c.MetricRegistrationsFailByKey()
	if len(fails) != 4 {
		t.Fatalf("%d registration failures, want 4: %v", len(fails), fails)
	}

	refused := 0

	for key, fail := range fails {
		switch {
		case key == customKey:
			if fail.LastFailKind != bleemeoTypes.FailureTooManyCustomMetrics || fail.FailCounter != 1 {
				t.Errorf("%s: %v with %d failures, want it kept as too-many-custom-metrics", key, fail.LastFailKind, fail.FailCounter)
			}

			if !fail.LastFailAt.Equal(testNow()) {
				t.Errorf("%s: last failure at %v, want it refreshed so it doesn't expire", key, fail.LastFailAt)
			}
		case fail.LastFailKind != bleemeoTypes.FailureTooManyStandardMetrics:
			t.Errorf("%s: %v, want too-many-standard-metrics", key, fail.LastFailKind)
		default:
			refused += fail.FailCounter
		}
	}

	if refused != 1 {
		t.Errorf("%d refusals recorded, want 1: the others are recorded without asking the API", refused)
	}
}

// TestRegistrationCap checks a registration stops after 100 refusals: without error when the
// custom metric limit is reached, but with the next synchronization requested right away, and
// with the error for another refusal.
func TestRegistrationCap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "custom metric limit", body: bodyTooManyCust, wantErr: false},
		{name: "unknown refusal", body: `{"label":["Invalid metric"]}`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Only agent_status registers.
			client := &registerClient{limit: 1, body: tt.body}
			mr, c := newRegisterer(client, nil)

			err := mr.registerMetrics(t.Context(), metricsNamed("metric", 150))
			if (err != nil) != tt.wantErr {
				t.Errorf("registerMetrics() = %v, want an error: %v", err, tt.wantErr)
			}

			// agent_status, then 101 refusals: the other metrics are left for the next time.
			if client.calls != 102 {
				t.Errorf("RegisterMetric called %d times, want 102", client.calls)
			}

			if fails := len(c.MetricRegistrationsFail()); fails != 101 {
				t.Errorf("%d registration failures, want 101", fails)
			}

			// After the custom metric limit, the next synchronization tries the other metrics.
			// After an error, the synchronization is retried anyway.
			if retryNow := mr.s.metricRetryAt.Equal(testNow()); retryNow == tt.wantErr {
				t.Errorf("retry at %v, want it now: %v", mr.s.metricRetryAt, !tt.wantErr)
			}
		})
	}
}
