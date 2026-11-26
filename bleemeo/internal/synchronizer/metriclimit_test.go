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

package synchronizer

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/bleemeoapi"
	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/types"
	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
	gloutonTypes "github.com/bleemeo/glouton/types"

	"github.com/prometheus/prometheus/model/labels"
)

// refuseOverLimit makes the API mock refuse the creation and the activation of a metric with
// "Too many metrics" once its agent has *limit active metrics, like the API's per agent limit.
// It returns a function which puts the previous hooks back.
func refuseOverLimit(helper *syncTestHelper, limit *int) (restore func()) {
	resource := &helper.wrapperClientMock.resources.metrics
	previousCreate, previousPatch := resource.createHook, resource.patchHook

	hook := func(metric *bleemeoapi.MetricPayload) error {
		if !metric.DeactivatedAt.IsZero() {
			return nil
		}

		active := resource.filterResources(func(m bleemeoapi.MetricPayload) bool {
			return m.AgentID == metric.AgentID && m.DeactivatedAt.IsZero() && m.ID != metric.ID
		})

		if len(active) >= *limit {
			return clientError{body: `{"label":["Too many metrics"]}`, statusCode: http.StatusBadRequest}
		}

		return nil
	}

	resource.createHook = hook
	resource.patchHook = hook

	return func() {
		resource.createHook, resource.patchHook = previousCreate, previousPatch
	}
}

func namedMetrics(names ...string) []labels.Labels {
	result := make([]labels.Labels, 0, len(names))

	for _, name := range names {
		result = append(result, labels.New(labels.Label{Name: gloutonTypes.LabelName, Value: name}))
	}

	return result
}

// checkLimitFailures checks there are want registration failures, all of them for the total
// limit, and how many of them the API actually refused (refused): the others weren't sent.
func checkLimitFailures(t *testing.T, helper *syncTestHelper, want int, refused int) {
	t.Helper()

	fails := helper.s.option.Cache.MetricRegistrationsFail()
	if len(fails) != want {
		t.Errorf("%d registration failures, want %d: %v", len(fails), want, fails)
	}

	gotRefused := 0

	for _, fail := range fails {
		if fail.LastFailKind != bleemeoTypes.FailureTooManyStandardMetrics {
			t.Errorf("%s: %v, want too-many-standard-metrics", fail.LabelsText, fail.LastFailKind)
		}

		gotRefused += fail.FailCounter
	}

	if gotRefused != refused {
		t.Errorf("%d refusals recorded, want %d", gotRefused, refused)
	}
}

// TestMetricTotalLimit checks Glouton stops creating its metrics once the API refused one with
// "Too many metrics", without failing the synchronization, and registers them once the limit
// is raised.
func TestMetricTotalLimit(t *testing.T) {
	helper := newHelper(t)
	defer helper.Close()

	helper.preregisterAgent(t)
	helper.initSynchronizer(t)

	limit := 3
	refuseOverLimit(helper, &limit)

	points := namedMetrics("metric1", "metric2", "metric3", "metric4", "metric5", "metric6")

	helper.AddTime(time.Minute)
	helper.pushPoints(t, points)

	if err := helper.runOnceWithResult(t).CheckMethodWithFull(types.EntityMetric); err != nil {
		t.Fatal(err)
	}

	// agent_status and 2 metrics, then 1 refused: the 3 others aren't sent.
	if got := helper.wrapperClientMock.methodCounts["RegisterMetric"]; got != 4 {
		t.Errorf("RegisterMetric called %d times, want 4", got)
	}

	if got := len(helper.MetricsFromAPI()); got != 3 {
		t.Errorf("%d metrics on the API, want 3", got)
	}

	checkLimitFailures(t, helper, 4, 1)

	for _, step := range []struct {
		name         string
		limit        int
		refresh      bool
		wantRegister int
		wantAPI      int
		wantFails    int
		wantRefused  int
	}{
		// The refused metrics are retried on a cache refresh only.
		{name: "limit still reached", limit: 3, wantRegister: 0, wantAPI: 3, wantFails: 4, wantRefused: 1},
		// One is refused again, the others aren't sent.
		{name: "refresh, limit still reached", limit: 3, refresh: true, wantRegister: 1, wantAPI: 3, wantFails: 4, wantRefused: 2},
		{name: "refresh, limit raised", limit: 100, refresh: true, wantRegister: 4, wantAPI: 7, wantFails: 0, wantRefused: 0},
	} {
		limit = step.limit

		helper.AddTime(2 * time.Minute)
		helper.pushPoints(t, points)

		helper.s.l.Lock()
		helper.s.requestSynchronizationLocked(types.EntityMetric, step.refresh)
		helper.s.l.Unlock()

		if err := helper.runOnceWithResult(t).Check(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}

		if got := helper.wrapperClientMock.methodCounts["RegisterMetric"]; got != step.wantRegister {
			t.Errorf("%s: RegisterMetric called %d times, want %d", step.name, got, step.wantRegister)
		}

		if got := len(helper.MetricsFromAPI()); got != step.wantAPI {
			t.Errorf("%s: %d metrics on the API, want %d", step.name, got, step.wantAPI)
		}

		checkLimitFailures(t, helper, step.wantFails, step.wantRefused)
	}
}

// TestMetricTotalLimitActivation checks Glouton stops both activating and creating its metrics
// once the API refused one with "Too many metrics": whichever is refused first, an activation
// or a creation, the other kind isn't sent either.
func TestMetricTotalLimitActivation(t *testing.T) {
	helper := newHelper(t)
	defer helper.Close()

	helper.preregisterAgent(t)

	agentID, _ := helper.state.BleemeoCredentials()
	deactivatedAt := helper.Now().Add(-time.Hour)

	apiMetric := func(id string, name string, deactivatedAt time.Time) bleemeoapi.MetricPayload {
		return bleemeoapi.MetricPayload{
			ID:            id,
			AgentID:       agentID,
			LabelsText:    fmt.Sprintf(`__name__=%q,instance_uuid=%q`, name, agentID),
			DeactivatedAt: deactivatedAt,
			Name:          name,
		}
	}

	helper.SetAPIMetrics(
		apiMetric("a", "metricA", time.Time{}),
		apiMetric("b", "metricB", deactivatedAt),
		apiMetric("c", "metricC", deactivatedAt),
	)

	helper.initSynchronizer(t)

	// agent_status and metricA.
	limit := 2
	refuseOverLimit(helper, &limit)

	helper.AddTime(time.Minute)
	// metricB and metricC need an activation, metricD a creation.
	helper.pushPoints(t, namedMetrics("metricA", "metricB", "metricC", "metricD"))

	if err := helper.runOnceWithResult(t).CheckMethodWithFull(types.EntityMetric); err != nil {
		t.Fatal(err)
	}

	// agent_status registered, then one activation or creation refused: the 2 others aren't sent.
	activations := helper.wrapperClientMock.methodCounts["SetMetricActive"]
	creations := helper.wrapperClientMock.methodCounts["RegisterMetric"]

	if activations+creations != 2 {
		t.Errorf("SetMetricActive called %d times and RegisterMetric %d times, want 2 calls in all", activations, creations)
	}

	for _, m := range helper.MetricsFromAPI() {
		if (m.ID == "b" || m.ID == "c") && m.DeactivatedAt.IsZero() {
			t.Errorf("metric %s is active, want it deactivated", m.Name)
		}

		if m.Name == "metricD" {
			t.Errorf("metric %s is registered, want it refused", m.Name)
		}
	}

	checkLimitFailures(t, helper, 3, 1)
}
