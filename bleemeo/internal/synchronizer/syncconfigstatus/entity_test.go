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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bleemeo/bleemeo-go"
	"github.com/bleemeo/glouton/bleemeo/internal/cache"
	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/types"
	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
	"github.com/bleemeo/glouton/config"
	"github.com/bleemeo/glouton/version"
)

var errTestAPI = errors.New("test API error")

// fakeState is a State holding nothing but the agent's credentials.
type fakeState struct {
	agentID string
}

func (fakeState) Set(string, any) error                           { return nil }
func (fakeState) Get(string, any) error                           { return nil }
func (fakeState) GetByPrefix(string, any) (map[string]any, error) { return map[string]any{}, nil }
func (fakeState) Delete(string) error                             { return nil }
func (s fakeState) BleemeoCredentials() (string, string)          { return s.agentID, "password" }
func (fakeState) SetBleemeoCredentials(string, string) error      { return nil }

// fakeClient records each config status sent. Any other call panics.
type fakeClient struct {
	types.Client

	ids    []string
	bodies []string
	err    error
}

func (c *fakeClient) UpdateAgentConfigStatus(_ context.Context, id string, status any) error {
	body, err := json.Marshal(status)
	if err != nil {
		return err
	}

	c.ids = append(c.ids, id)
	c.bodies = append(c.bodies, string(body))

	return c.err
}

// fakeExecution is an execution started at now. Any call it does not define panics.
type fakeExecution struct {
	types.SynchronizationExecution

	option types.Option
	client *fakeClient
	now    time.Time
}

func (e *fakeExecution) BleemeoAPIClient() types.Client { return e.client }
func (e *fakeExecution) Option() types.Option           { return e.option }
func (e *fakeExecution) StartedAt() time.Time           { return e.now }

type entityTest struct {
	entity    *SyncConfigStatus
	execution *fakeExecution
	warnings  []error
}

// newEntityTest returns an entity for agentID, allowed to send the config status.
func newEntityTest(agentID string) *entityTest {
	state := fakeState{agentID: agentID}
	test := &entityTest{
		execution: &fakeExecution{client: &fakeClient{}, now: t0},
	}

	test.execution.option.State = state
	test.execution.option.Cache = cache.Load(state)
	test.execution.option.ConfigWarnings = func() []error { return test.warnings }
	setSendConfigStatus(test.execution.option.Cache, true)
	test.entity = New(test.execution.option, func() time.Time { return test.execution.now })

	return test
}

// setSendConfigStatus gives the cache an account configuration whose GLOUTON_SEND_CONFIG_STATUS
// config is value, or has none when value is nil.
func setSendConfigStatus(c *cache.Cache, value any) {
	c.SetAccountID("account-id")
	c.SetAgentTypes([]bleemeoTypes.AgentType{{ID: "agent-type-id", Name: bleemeo.AgentType_Agent}})

	configs := []bleemeoTypes.Config{{
		ID:        "allowlist-id",
		Type:      bleemeoTypes.ConfigTypeAgentMetricsAllowlist,
		Account:   "account-id",
		AgentType: "agent-type-id",
		Value:     "",
	}}

	if value != nil {
		configs = append(configs, bleemeoTypes.Config{
			ID:      "send-config-status-id",
			Type:    bleemeoTypes.ConfigTypeGloutonSendConfigStatus,
			Account: "account-id",
			Value:   value,
		})
	}

	c.SetConfigs(configs)
}

// run does what Execution.run does with one entity, at now. It returns whether the entity
// asked for a synchronization.
func (e *entityTest) run(t *testing.T, now time.Time) (bool, error) {
	t.Helper()

	e.execution.now = now
	ctx := t.Context()

	execution, err := e.entity.PrepareExecution(ctx, e.execution)
	if err != nil {
		t.Fatal(err)
	}

	defer execution.FinishExecution(ctx)

	need, err := execution.NeedSynchronization(ctx)
	if err != nil || !need {
		return need, err
	}

	if err := execution.RefreshCache(ctx, types.SyncTypeNormal); err != nil {
		return need, err
	}

	return need, execution.SyncRemoteAndLocal(ctx, types.SyncTypeNormal)
}

// TestEntityGoldenPayload pins the config_status value sent to Bleemeo, which its health check reads.
func TestEntityGoldenPayload(t *testing.T) {
	test := newEntityTest(testAgent)
	test.warnings = []error{
		deprecationWarning(t),
		fmt.Errorf("%w: unable to read agent.cloudimage_creation_file /etc/x: permission denied", config.ErrInvalidValue),
	}

	if _, err := test.run(t, t0); err != nil {
		t.Fatal(err)
	}

	want := `{"glouton_version":"` + version.Version + `","generated_at":"2026-10-23T12:00:00Z","status":"error",` +
		`"issues":[` +
		`{"severity":"error","message":"invalid config value: unable to read agent.cloudimage_creation_file /etc/x: permission denied"},` +
		`{"severity":"warning","message":"testdata/deprecated.conf: setting is deprecated: jmx.enabled, use jmx.enable instead"}` +
		`],"issues_total":2}`

	if !slices.Equal(test.execution.client.ids, []string{testAgent}) {
		t.Fatalf("sent to %v, want %s", test.execution.client.ids, testAgent)
	}

	if test.execution.client.bodies[0] != want {
		t.Errorf("sent\n%s\nwant\n%s", test.execution.client.bodies[0], want)
	}
}

// TestEntityNoWarning checks that a configuration without issues is sent too, as an empty list:
// the health check must turn back to OK.
func TestEntityNoWarning(t *testing.T) {
	test := newEntityTest(testAgent)

	if _, err := test.run(t, t0); err != nil {
		t.Fatal(err)
	}

	if len(test.execution.client.bodies) != 1 || !strings.Contains(test.execution.client.bodies[0], `"status":"ok","issues":[],"issues_total":0`) {
		t.Errorf("sent %v, want an empty list", test.execution.client.bodies)
	}
}

// TestEntityGate checks that nothing is sent unless the account's config allows it, and
// before registration.
func TestEntityGate(t *testing.T) {
	tests := []struct {
		name    string
		agentID string
		value   any
	}{
		{name: "config missing", agentID: testAgent, value: nil},
		{name: "config false", agentID: testAgent, value: false},
		{name: "not registered", agentID: "", value: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := newEntityTest(tt.agentID)
			setSendConfigStatus(test.execution.option.Cache, tt.value)

			need, err := test.run(t, t0)
			if err != nil {
				t.Fatal(err)
			}

			if need || len(test.execution.client.ids) != 0 {
				t.Errorf("need = %v, sent %d values, want none", need, len(test.execution.client.ids))
			}

			if SendEnabled(test.execution.option) && tt.agentID != "" {
				t.Error("SendEnabled() = true, want false")
			}
		})
	}
}

// TestEntityTurnedOffByRefresh checks that nothing is sent when the execution's config refresh,
// between NeedSynchronization and SyncRemoteAndLocal, turned the feature off: the cache Glouton
// starts with may still allow it.
func TestEntityTurnedOffByRefresh(t *testing.T) {
	test := newEntityTest(testAgent)
	ctx := t.Context()

	execution, err := test.entity.PrepareExecution(ctx, test.execution)
	if err != nil {
		t.Fatal(err)
	}

	defer execution.FinishExecution(ctx)

	if need, err := execution.NeedSynchronization(ctx); err != nil || !need {
		t.Fatalf("NeedSynchronization() = %v, %v, want true", need, err)
	}

	setSendConfigStatus(test.execution.option.Cache, false)

	if err := execution.SyncRemoteAndLocal(ctx, types.SyncTypeNormal); err != nil {
		t.Fatal(err)
	}

	if len(test.execution.client.ids) != 0 {
		t.Errorf("sent %d values, want none", len(test.execution.client.ids))
	}

	if last := test.execution.option.Cache.ConfigStatusSent(); !last.LastAttemptAt.IsZero() {
		t.Errorf("an attempt is recorded: %+v", last)
	}
}

// TestEntityResend checks that a value is sent once, again when it changes, and that the
// cache remembers it.
func TestEntityResend(t *testing.T) {
	test := newEntityTest(testAgent)
	test.warnings = []error{deprecationWarning(t)}

	steps := []struct {
		at       time.Time
		warnings []error
		wantSent int
	}{
		{at: t0, warnings: test.warnings, wantSent: 1},
		{at: t0.Add(10 * time.Minute), warnings: test.warnings, wantSent: 1},
		{at: t0.Add(11 * time.Minute), warnings: nil, wantSent: 2},
		{at: t0.Add(11*time.Minute + unchangedSendInterval), warnings: nil, wantSent: 3},
	}

	for i, step := range steps {
		test.warnings = step.warnings

		if _, err := test.run(t, step.at); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}

		if got := len(test.execution.client.bodies); got != step.wantSent {
			t.Fatalf("step %d: %d values sent, want %d", i, got, step.wantSent)
		}
	}

	last := test.execution.option.Cache.ConfigStatusSent()
	if last.AgentID != testAgent || last.LastAttemptFailed || !last.AcceptedAt.Equal(steps[len(steps)-1].at) {
		t.Errorf("cache holds %+v", last)
	}
}

// TestEntityFailure checks that a refused value does not fail the synchronization, that
// another error does, and that both wait failedRetryInterval.
func TestEntityFailure(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{name: "refused", err: &bleemeo.APIError{StatusCode: http.StatusBadRequest, Err: errTestAPI}, wantErr: false},
		{name: "unavailable", err: errTestAPI, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := newEntityTest(testAgent)
			test.execution.client.err = tt.err

			_, err := test.run(t, t0)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tt.wantErr)
			}

			if !test.execution.option.Cache.ConfigStatusSent().LastAttemptFailed {
				t.Error("the failed attempt is not recorded")
			}

			test.execution.client.err = nil

			if need, _ := test.run(t, t0.Add(failedRetryInterval-time.Second)); need {
				t.Error("retried before failedRetryInterval")
			}

			if need, _ := test.run(t, t0.Add(failedRetryInterval)); !need {
				t.Error("not retried after failedRetryInterval")
			}
		})
	}
}

// bufferArchive is an archive holding a single file.
type bufferArchive struct {
	bytes.Buffer
}

func (a *bufferArchive) Create(string) (io.Writer, error) { return &a.Buffer, nil }
func (a *bufferArchive) CurrentFileName() string          { return "" }

// TestDiagnosticArchiveOtherAgent checks that a value accepted for a previous agent is not
// reported as accepted once Glouton registered again, as the cache outlives it.
func TestDiagnosticArchiveOtherAgent(t *testing.T) {
	test := newEntityTest(testAgent)

	if _, err := test.run(t, t0); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		agentID      string
		wantAccepted bool
	}{
		{agentID: testAgent, wantAccepted: true},
		{agentID: "new-agent-id", wantAccepted: false},
	} {
		test.entity.option.State = fakeState{agentID: tt.agentID}

		archive := &bufferArchive{}
		if err := test.entity.DiagnosticArchive(t.Context(), archive); err != nil {
			t.Fatal(err)
		}

		var got struct {
			CurrentAccepted bool      `json:"current_accepted"`
			LastAttemptAt   time.Time `json:"last_attempt_at"`
		}

		if err := json.Unmarshal(archive.Bytes(), &got); err != nil {
			t.Fatal(err)
		}

		if got.CurrentAccepted != tt.wantAccepted || got.LastAttemptAt.IsZero() != !tt.wantAccepted {
			t.Errorf("agent %s: archive holds %+v, want accepted: %v", tt.agentID, got, tt.wantAccepted)
		}
	}
}
