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
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/bleemeo/bleemeo-go"
	"github.com/bleemeo/glouton/bleemeo/internal/cache"
	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/bleemeoapi"
	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/types"
	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
	gloutonTypes "github.com/bleemeo/glouton/types"

	"github.com/google/go-cmp/cmp"
)

const (
	testAccountID   = "account-id"
	testOtherAgent  = "snmp-agent-id"
	bodyTooMany     = `{"label":["Too many metrics"]}`
	bodyTooManyCust = `{"label":["Too many non standard metrics"]}`
)

// registerClient registers up to limit metrics per agent, then refuses them with a 400 and body,
// except the metrics named in standard. Any other call panics.
type registerClient struct {
	types.Client

	limit    int
	body     string
	standard map[string]bool
	byAgent  map[string]int
	calls    int
	refused  int
	sent     []string
}

func (c *registerClient) RegisterMetric(_ context.Context, payload bleemeoapi.MetricPayload) (bleemeoapi.MetricPayload, error) {
	c.calls++
	c.sent = append(c.sent, payload.Name)

	if c.byAgent[payload.AgentID] >= c.limit && !c.standard[payload.Name] {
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
		metrics []gloutonTypes.Metric
		wantErr bool
	}{
		{
			// Only the API knows which metrics are custom: they're still sent after the first
			// refusal.
			name:    "custom metric limit",
			body:    bodyTooManyCust,
			metrics: metricsNamed("metric", 150),
			wantErr: false,
		},
		{name: "unknown refusal", body: `{"label":["Invalid metric"]}`, metrics: metricsNamed("metric", 150), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Only agent_status registers.
			client := &registerClient{limit: 1, body: tt.body}
			mr, c := newRegisterer(client, nil)

			err := mr.registerMetrics(t.Context(), tt.metrics)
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

// TestRegistrationCustomLimit checks that once the API refused a metric of an agent with "Too many
// non standard metrics", the agent's other metrics are still sent: only the API knows which ones
// are custom. Each custom one is refused once, without failing the registration. On a retry, after
// a new refusal, the metrics the API already refused as custom are no longer sent during this
// registration.
func TestRegistrationCustomLimit(t *testing.T) {
	t.Parallel()

	// Only agent_status registers, then the API accepts its standard metrics only.
	client := &registerClient{
		limit:    1,
		body:     bodyTooManyCust,
		standard: map[string]bool{"cpu_used": true, "mem_used": true},
	}
	mr, c := newRegisterer(client, nil)

	metrics := []gloutonTypes.Metric{
		fakeMetric{label: "custom1"},
		fakeMetric{label: "cpu_used"},
		fakeMetric{label: "custom2"},
		fakeMetric{label: "mysql_queries"},
		fakeMetric{label: "mem_used"},
		fakeMetric{label: "custom3"},
		otherAgentMetric("custom4"),
	}
	// On retry, a metric the API didn't refuse yet.
	retryMetrics := append(slices.Clone(metrics), fakeMetric{label: "custom5"})

	if err := mr.registerMetrics(t.Context(), metrics); err != nil {
		t.Fatalf("registerMetrics() = %v, want nil", err)
	}

	wantSent := []string{
		types.AgentStatusName, "custom1", "cpu_used", "custom2", "mysql_queries", "mem_used", "custom3", "custom4",
	}
	if diff := cmp.Diff(wantSent, client.sent); diff != "" {
		t.Errorf("metrics sent mismatch (-want +got)\n%s", diff)
	}

	wantFailures := map[string]int{"custom1": 1, "custom2": 1, "mysql_queries": 1, "custom3": 1}
	gotFailures := make(map[string]int)

	for key, fail := range c.MetricRegistrationsFailByKey() {
		if fail.LastFailKind != bleemeoTypes.FailureTooManyCustomMetrics {
			t.Errorf("%s: %v, want too-many-custom-metrics", key, fail.LastFailKind)
		}

		if !fail.LastFailAt.Equal(testNow()) {
			t.Errorf("%s: last failure at %v, want now", key, fail.LastFailAt)
		}

		gotFailures[fail.LabelsText] = fail.FailCounter
	}

	for name, counter := range wantFailures {
		key := fmt.Sprintf(`__name__=%q,instance_uuid=%q`, name, testAgentID)

		got, ok := gotFailures[key]
		if !ok || got != counter {
			t.Errorf("%s: recorded %v with %d refusals, want %d refusals", name, ok, got, counter)
		}
	}

	if len(gotFailures) != len(wantFailures) {
		t.Errorf("%d registration failures, want %d: %v", len(gotFailures), len(wantFailures), gotFailures)
	}

	// A metric was deactivated: the API accepts one more custom metric, and the metrics refused as
	// custom are retried.
	client.limit = client.byAgent[testAgentID] + 1
	mr.s.retryableMetricFailure[bleemeoTypes.FailureTooManyCustomMetrics] = true
	mr.s.now = func() time.Time { return testNow().Add(time.Hour) }
	sentBefore := len(client.sent)

	if err := newMetricRegisterer(mr.s, client).registerMetrics(t.Context(), retryMetrics); err != nil {
		t.Fatalf("on retry: registerMetrics() = %v, want nil", err)
	}

	// custom1 registers, custom2 is refused: mysql_queries and custom3, already refused as custom,
	// aren't sent. custom5 isn't known as custom yet: it's sent.
	wantSent = []string{"custom1", "custom2", "custom5"}
	if diff := cmp.Diff(wantSent, client.sent[sentBefore:]); diff != "" {
		t.Errorf("on retry: metrics sent mismatch (-want +got)\n%s", diff)
	}

	wantFailures = map[string]int{"custom2": 2, "mysql_queries": 1, "custom3": 1, "custom5": 1}
	fails := c.MetricRegistrationsFailByKey()

	for name, counter := range wantFailures {
		fail, ok := fails[fmt.Sprintf(`__name__=%q,instance_uuid=%q`, name, testAgentID)]
		if !ok || fail.FailCounter != counter || fail.LastFailKind != bleemeoTypes.FailureTooManyCustomMetrics {
			t.Errorf("on retry: %s: recorded %v as %v with %d refusals, want %d", name, ok, fail.LastFailKind, fail.FailCounter, counter)
		}
	}

	if len(fails) != len(wantFailures) {
		t.Errorf("on retry: %d registration failures, want %d: %v", len(fails), len(wantFailures), fails)
	}
}

// TestRegistrationStatusOfLimit checks the status of a metric which isn't registered because of a
// limit gets the metric's failure, without failing the registration, whether it comes before or
// after its metric.
func TestRegistrationStatusOfLimit(t *testing.T) {
	t.Parallel()

	statusOf := func(name string) labelsMetric {
		return labelsMetric{
			lbls:        map[string]string{gloutonTypes.LabelName: name + "_status"},
			annotations: gloutonTypes.MetricAnnotations{StatusOf: name},
		}
	}

	tests := []struct {
		name string
		body string
		kind bleemeoTypes.FailureKind
		// refused holds the metrics the API refused: the others aren't sent.
		refused []string
	}{
		{name: "total limit", body: bodyTooMany, kind: bleemeoTypes.FailureTooManyStandardMetrics, refused: []string{"custom1"}},
		{
			// The agent's other metrics are still sent after a custom metric refusal.
			name:    "custom limit",
			body:    bodyTooManyCust,
			kind:    bleemeoTypes.FailureTooManyCustomMetrics,
			refused: []string{"custom1", "custom2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Only agent_status registers.
			client := &registerClient{limit: 1, body: tt.body}
			mr, c := newRegisterer(client, nil)

			metrics := []gloutonTypes.Metric{
				fakeMetric{label: "custom1"},
				statusOf("custom1"),
				statusOf("custom2"),
				fakeMetric{label: "custom2"},
			}

			if err := mr.registerMetrics(t.Context(), metrics); err != nil {
				t.Fatalf("registerMetrics() = %v, want nil", err)
			}

			// agent_status, then the refused metrics. A status isn't sent without its metric.
			if client.calls != 1+len(tt.refused) {
				t.Errorf("RegisterMetric called %d times, want %d", client.calls, 1+len(tt.refused))
			}

			wantFailures := map[string]int{"custom1": 0, "custom1_status": 0, "custom2": 0, "custom2_status": 0}
			for _, name := range tt.refused {
				wantFailures[name] = 1
			}

			fails := c.MetricRegistrationsFailByKey()

			for name, counter := range wantFailures {
				fail, ok := fails[fmt.Sprintf(`__name__=%q,instance_uuid=%q`, name, testAgentID)]
				if !ok || fail.FailCounter != counter || fail.LastFailKind != tt.kind {
					t.Errorf("%s: recorded %v as %v with %d refusals, want %v with %d", name, ok, fail.LastFailKind, fail.FailCounter, tt.kind, counter)
				}
			}

			if len(fails) != len(wantFailures) {
				t.Errorf("%d registration failures, want %d: %v", len(fails), len(wantFailures), fails)
			}

			// Once the limit is raised, a cache refresh registers the metrics and their status.
			client.limit = 100
			mr.s.retryableMetricFailure[tt.kind] = true
			mr.s.now = func() time.Time { return testNow().Add(time.Hour) }
			callsBefore := client.calls

			if err := newMetricRegisterer(mr.s, client).registerMetrics(t.Context(), metrics); err != nil {
				t.Fatalf("after the limit: registerMetrics() = %v, want nil", err)
			}

			if calls := client.calls - callsBefore; calls != 4 {
				t.Errorf("after the limit: RegisterMetric called %d times, want 4", calls)
			}

			if fails := c.MetricRegistrationsFail(); len(fails) != 0 {
				t.Errorf("after the limit: %d registration failures, want 0: %v", len(fails), fails)
			}
		})
	}
}
