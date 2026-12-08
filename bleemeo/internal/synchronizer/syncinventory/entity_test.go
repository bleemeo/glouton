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

package syncinventory

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/bleemeo/bleemeo-go"
	"github.com/bleemeo/glouton/bleemeo/internal/cache"
	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/types"
	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
)

const testAgent = "agent-id"

func t0() time.Time { return time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC) }

var errNetwork = errors.New("connection reset")

type fakeState struct{ agentID string }

func (fakeState) Set(string, any) error                           { return nil }
func (fakeState) Get(string, any) error                           { return nil }
func (fakeState) GetByPrefix(string, any) (map[string]any, error) { return map[string]any{}, nil }
func (fakeState) Delete(string) error                             { return nil }
func (s fakeState) BleemeoCredentials() (string, string)          { return s.agentID, "password" }
func (fakeState) SetBleemeoCredentials(string, string) error      { return nil }

// fakeClient records the inventory calls and answers them from answers, in order; once they
// run out, with success. Any other call panics.
type fakeClient struct {
	types.Client

	calls   []string
	bodies  [][]byte
	answers []types.InventoryResponse
	err     error
}

func (c *fakeClient) answer(call string, success int) (types.InventoryResponse, error) {
	c.calls = append(c.calls, call)

	if c.err != nil {
		return types.InventoryResponse{}, c.err
	}

	if len(c.answers) > 0 {
		response := c.answers[0]
		c.answers = c.answers[1:]

		return response, nil
	}

	return types.InventoryResponse{StatusCode: success}, nil
}

func (c *fakeClient) PutInventory(_ context.Context, agentID string, body []byte) (types.InventoryResponse, error) {
	c.bodies = append(c.bodies, body)

	return c.answer("put "+agentID, http.StatusAccepted)
}

func (c *fakeClient) InventoryHeartbeat(_ context.Context, agentID string, _ any) (types.InventoryResponse, error) {
	return c.answer("heartbeat "+agentID, http.StatusNoContent)
}

func (c *fakeClient) DeleteInventory(_ context.Context, agentID string) (types.InventoryResponse, error) {
	return c.answer("delete "+agentID, http.StatusNoContent)
}

type fakeExecution struct {
	types.SynchronizationExecution

	option types.Option
	client *fakeClient
	now    time.Time
}

func (e *fakeExecution) BleemeoAPIClient() types.Client { return e.client }
func (e *fakeExecution) Option() types.Option           { return e.option }
func (e *fakeExecution) StartedAt() time.Time           { return e.now }

// fakeSource is the agent's inventory.
type fakeSource struct {
	enabled bool
	doc     *bleemeoTypes.InventoryDocument
}

func (s *fakeSource) LocallyEnabled() bool { return s.enabled }

func (s *fakeSource) Latest() (bleemeoTypes.InventoryDocument, bool) {
	if s.doc == nil {
		return bleemeoTypes.InventoryDocument{}, false
	}

	return *s.doc, true
}

type entityTest struct {
	entity    *SyncInventory
	execution *fakeExecution
	source    *fakeSource
}

func document(hash string) *bleemeoTypes.InventoryDocument {
	return &bleemeoTypes.InventoryDocument{
		Body: []byte("gzip of " + hash), ContentHash: hash, SchemaVersion: "1.0", GeneratedAt: t0(),
	}
}

func newEntityTest(t *testing.T) *entityTest {
	t.Helper()

	state := fakeState{agentID: testAgent}
	test := &entityTest{
		execution: &fakeExecution{client: &fakeClient{}, now: t0()},
		source:    &fakeSource{enabled: true, doc: document("sha256:a")},
	}

	test.execution.option.State = state
	test.execution.option.Cache = cache.Load(state)
	test.execution.option.Inventory = test.source
	setSendInventory(test.execution.option.Cache, true)
	test.entity = New(test.execution.option, func() time.Time { return test.execution.now })

	return test
}

// setSendInventory gives the cache an account configuration whose GLOUTON_SEND_INVENTORY
// config is value, or has none when value is nil.
func setSendInventory(c *cache.Cache, value any) {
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
			ID:      "send-inventory-id",
			Type:    bleemeoTypes.ConfigTypeGloutonSendInventory,
			Account: "account-id",
			Value:   value,
		})
	}

	c.SetConfigs(configs)
}

// run does what Execution.run does with one entity, at now, and answers the calls made.
func (e *entityTest) run(t *testing.T, now time.Time) ([]string, error) {
	t.Helper()

	e.execution.now = now
	e.execution.client.calls = nil
	ctx := t.Context()

	execution, err := e.entity.PrepareExecution(ctx, e.execution)
	if err != nil {
		t.Fatal(err)
	}

	defer execution.FinishExecution(ctx)

	need, err := execution.NeedSynchronization(ctx)
	if err != nil || !need {
		return e.execution.client.calls, err
	}

	if err := execution.RefreshCache(ctx, types.SyncTypeNormal); err != nil {
		return e.execution.client.calls, err
	}

	err = execution.SyncRemoteAndLocal(ctx, types.SyncTypeNormal)

	return e.execution.client.calls, err
}

func (e *entityTest) expect(t *testing.T, now time.Time, want ...string) {
	t.Helper()

	got, err := e.run(t, now)
	if err != nil {
		t.Fatalf("at %s: %v", now.Sub(t0()), err)
	}

	if !slices.Equal(got, want) {
		t.Fatalf("at %s: calls %q, want %q", now.Sub(t0()), got, want)
	}
}

func TestSendsThenHeartbeats(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)

	test.expect(t, t0(), "put "+testAgent)

	if string(test.execution.client.bodies[0]) != "gzip of sha256:a" {
		t.Errorf("body %q", test.execution.client.bodies[0])
	}

	// Unchanged: nothing until the daily heartbeat.
	test.expect(t, t0().Add(time.Hour))
	test.expect(t, t0().Add(24*time.Hour), "heartbeat "+testAgent)
	test.expect(t, t0().Add(25*time.Hour))
	test.expect(t, t0().Add(48*time.Hour), "heartbeat "+testAgent)

	// Changed: sent at once.
	test.source.doc = document("sha256:b")
	test.expect(t, t0().Add(49*time.Hour), "put "+testAgent)
}

func TestPendingUnknownNeverReplacesADocumentThatToldThem(t *testing.T) {
	t.Parallel()

	unknown := func(hash string) *bleemeoTypes.InventoryDocument {
		doc := document(hash)
		doc.PendingUnknown = true

		return doc
	}

	// A host that never knew its pending updates still has its inventory, kept up to date.
	test := newEntityTest(t)
	test.source.doc = unknown("sha256:a")
	test.expect(t, t0(), "put "+testAgent)
	test.expect(t, t0().Add(24*time.Hour), "heartbeat "+testAgent)

	test.source.doc = unknown("sha256:b")
	test.expect(t, t0().Add(25*time.Hour), "put "+testAgent)

	// It knows them now.
	test.source.doc = document("sha256:c")
	test.expect(t, t0().Add(26*time.Hour), "put "+testAgent)

	// It lost them (dnf clean all), and Glouton restarted, losing the document it kept: the
	// API would read the new one as every update applied. Nothing is sent, heartbeats included.
	test.source.doc = unknown("sha256:d")
	test.expect(t, t0().Add(27*time.Hour))
	test.expect(t, t0().Add(72*time.Hour))

	// Until it knows them again.
	test.source.doc = document("sha256:e")
	test.expect(t, t0().Add(73*time.Hour), "put "+testAgent)

	// The API lost its document (409 to the heartbeat): there is nothing left to protect.
	test.execution.client.answers = []types.InventoryResponse{{StatusCode: http.StatusConflict}}
	test.source.doc = unknown("sha256:e")
	test.expect(t, t0().Add(97*time.Hour), "heartbeat "+testAgent, "put "+testAgent)
}

func TestChangesAreSpaced(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.expect(t, t0(), "put "+testAgent)

	test.source.doc = document("sha256:b")
	test.expect(t, t0().Add(5*time.Minute))
	test.expect(t, t0().Add(minPutInterval), "put "+testAgent)
}

func TestNothingBeforeTheFirstDocumentNorWithoutTheAccount(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.source.doc = nil
	test.expect(t, t0())

	test.source.doc = document("sha256:a")

	for _, value := range []any{nil, false, "true", 1} {
		setSendInventory(test.execution.option.Cache, value)
		test.expect(t, t0())
	}

	setSendInventory(test.execution.option.Cache, true)
	test.expect(t, t0(), "put "+testAgent)
}

func TestTurnedOffOnTheAccountSendsInFullAfter(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.expect(t, t0(), "put "+testAgent)

	// Off, then on again: the API may have purged the inventory meanwhile.
	setSendInventory(test.execution.option.Cache, false)
	test.expect(t, t0().Add(time.Hour))
	setSendInventory(test.execution.option.Cache, true)
	test.expect(t, t0().Add(2*time.Hour), "put "+testAgent)
}

func TestConflictSendsTheDocumentAtOnce(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.expect(t, t0(), "put "+testAgent)

	// The processing failed on the API's side: the heartbeat gets a 409.
	test.execution.client.answers = []types.InventoryResponse{{StatusCode: http.StatusConflict}}
	test.expect(t, t0().Add(24*time.Hour), "heartbeat "+testAgent, "put "+testAgent)
	test.expect(t, t0().Add(25*time.Hour))
}

func TestRefusedDocumentIsNotSentAgain(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.execution.client.answers = []types.InventoryResponse{{StatusCode: http.StatusBadRequest, Body: `{"errors": []}`}}
	test.expect(t, t0(), "put "+testAgent)
	test.expect(t, t0().Add(time.Hour))

	// Another document is sent; the refused one again only after a day.
	test.source.doc = document("sha256:b")
	test.expect(t, t0().Add(2*time.Hour), "put "+testAgent)
}

func TestPauses(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		response types.InventoryResponse
		pause    time.Duration
	}{
		{"too many requests", types.InventoryResponse{StatusCode: http.StatusTooManyRequests, RetryAfter: 300 * time.Second}, 5 * time.Minute},
		{"too many requests without delay", types.InventoryResponse{StatusCode: http.StatusTooManyRequests}, defaultRetryAfter},
		{"forbidden", types.InventoryResponse{StatusCode: http.StatusForbidden}, forbiddenPause},
		{"an API without the endpoint", types.InventoryResponse{StatusCode: http.StatusNotFound}, forbiddenPause},
		{"server error", types.InventoryResponse{StatusCode: http.StatusBadGateway}, failurePause},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			test := newEntityTest(t)
			test.execution.client.answers = []types.InventoryResponse{tc.response}
			test.expect(t, t0(), "put "+testAgent)
			test.expect(t, t0().Add(tc.pause-time.Second))
			test.expect(t, t0().Add(tc.pause), "put "+testAgent)
		})
	}
}

func TestNetworkFailureFailsTheExecution(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.execution.client.err = errNetwork

	if _, err := test.run(t, t0()); !errors.Is(err, errNetwork) {
		t.Errorf("err = %v, want the network error", err)
	}

	test.execution.client.err = nil
	test.expect(t, t0().Add(time.Minute))
	test.expect(t, t0().Add(failurePause), "put "+testAgent)
}

func TestLocalOptOut(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.expect(t, t0(), "put "+testAgent)

	// The host opts out: one deletion, even with the feature off on the account, then nothing.
	test.source.enabled = false
	setSendInventory(test.execution.option.Cache, false)
	test.expect(t, t0().Add(time.Hour), "delete "+testAgent)
	test.expect(t, t0().Add(2*time.Hour))
	test.expect(t, t0().Add(48*time.Hour))

	// Back in: the document is sent in full.
	test.source.enabled = true
	setSendInventory(test.execution.option.Cache, true)
	test.expect(t, t0().Add(49*time.Hour), "put "+testAgent)
}

func TestAnotherAgentStartsAfresh(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.expect(t, t0(), "put "+testAgent)

	// state.json deleted, registered again: the cache remembers the previous agent's sends.
	test.execution.option.State = fakeState{agentID: "new-agent"}
	test.expect(t, t0().Add(time.Hour), "put new-agent")
}

func TestWithoutInventory(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.execution.option.Inventory = nil
	test.expect(t, t0())
}

func TestLocalOptOutWhileMarkedDuplicated(t *testing.T) {
	t.Parallel()

	// The API refuses the deletion (403) to an agent marked duplicated, for a day: the host asks
	// again after the pause, until its inventory is deleted.
	test := newEntityTest(t)
	test.source.enabled = false
	test.execution.client.answers = []types.InventoryResponse{{StatusCode: http.StatusForbidden}}
	test.expect(t, t0(), "delete "+testAgent)
	test.expect(t, t0().Add(forbiddenPause-time.Second))
	test.expect(t, t0().Add(forbiddenPause), "delete "+testAgent)
	test.expect(t, t0().Add(48*time.Hour))
}

func TestUnknownAccountConfigKeepsTheAcceptedDocument(t *testing.T) {
	t.Parallel()

	test := newEntityTest(t)
	test.expect(t, t0(), "put "+testAgent)

	// The account config is missing for a moment: the document the API holds is still trusted
	// to a heartbeat.
	test.execution.option.Cache.SetAccountID("")
	test.expect(t, t0().Add(time.Hour))

	setSendInventory(test.execution.option.Cache, true)
	test.expect(t, t0().Add(heartbeatInterval), "heartbeat "+testAgent)
}
