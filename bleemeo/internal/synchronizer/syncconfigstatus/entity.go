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
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/types"
	"github.com/bleemeo/glouton/logger"
	gloutonTypes "github.com/bleemeo/glouton/types"
)

// SyncConfigStatus sends the configuration warnings to the Agent's config_status field.
type SyncConfigStatus struct {
	// option is read by DiagnosticArchive, which runs outside of the executions.
	option types.Option
	// now is the clock a send is recorded with.
	now func() time.Time

	currentExecution types.SynchronizationExecution
	// payload is what NeedSynchronization decided to send, nil when nothing is to be sent.
	payload *Payload
}

// New returns the entity. now is the synchronizer's clock.
func New(option types.Option, now func() time.Time) *SyncConfigStatus {
	return &SyncConfigStatus{option: option, now: now}
}

func (s *SyncConfigStatus) Name() types.EntityName {
	return types.EntityConfigStatus
}

func (s *SyncConfigStatus) EnabledInMaintenance() bool {
	return false
}

func (s *SyncConfigStatus) EnabledInSuspendedMode() bool {
	return false
}

func (s *SyncConfigStatus) PrepareExecution(_ context.Context, execution types.SynchronizationExecution) (types.EntitySynchronizerExecution, error) {
	s.currentExecution = execution

	return s, nil
}

// NeedSynchronization builds the payload and tells whether to send it. It is built here
// because a true answer alone makes the execution call the API (see Execution.hadWork).
// Unlike most entities, it also runs on an essential-only execution: the value is small, and
// the configuration may well be why Glouton has troubles.
func (s *SyncConfigStatus) NeedSynchronization(_ context.Context) (bool, error) {
	if s.currentExecution == nil {
		return false, fmt.Errorf("%w: currentExecution is nil", types.ErrUnexpectedWorkflow)
	}

	option := s.currentExecution.Option()

	agentID, _ := option.State.BleemeoCredentials()
	if agentID == "" || !SendEnabled(option) {
		return false, nil
	}

	now := s.currentExecution.StartedAt()
	payload := stampedPayload(option.ConfigWarnings(), now)

	if !NeedSend(option.Cache.ConfigStatusSent(), payload, agentID, now) {
		return false, nil
	}

	s.payload = &payload

	return true, nil
}

func (s *SyncConfigStatus) RefreshCache(_ context.Context, _ types.SyncType) error {
	return nil
}

// SyncRemoteAndLocal sends the payload NeedSynchronization chose. An execution may call it
// without, when every entity is requested: then there is nothing to send.
func (s *SyncConfigStatus) SyncRemoteAndLocal(ctx context.Context, _ types.SyncType) error {
	if s.currentExecution == nil {
		return fmt.Errorf("%w: currentExecution is nil", types.ErrUnexpectedWorkflow)
	}

	if s.payload == nil {
		return nil
	}

	option := s.currentExecution.Option()

	// NeedSynchronization read the account configs from the cache, before this execution
	// refreshed them: Bleemeo may have turned the feature off meanwhile, as Glouton starts.
	if !SendEnabled(option) {
		return nil
	}

	agentID, _ := option.State.BleemeoCredentials()
	// When the send happens, not when the execution started: the delays before the next send
	// run from it, and an execution can last long.
	now := s.now()

	err := s.currentExecution.BleemeoAPIClient().UpdateAgentConfigStatus(ctx, agentID, s.payload)
	if err != nil {
		option.Cache.SetConfigStatusSent(SendFailed(option.Cache.ConfigStatusSent(), agentID, now))

		// A refused value is retried after failedRetryInterval. Failing the execution would
		// also back off the whole synchronization, for a value that would be refused again.
		if types.IsRefusedValue(err) {
			logger.V(1).Printf("Bleemeo refused the config status: %v", err)

			return nil
		}

		return err
	}

	option.Cache.SetConfigStatusSent(Sent(*s.payload, agentID, now))

	return nil
}

func (s *SyncConfigStatus) FinishExecution(_ context.Context) {
	s.currentExecution = nil
	s.payload = nil
}

// DiagnosticArchive writes how sending the config status goes. The status itself is in the
// agent's config-status.json.
func (s *SyncConfigStatus) DiagnosticArchive(_ context.Context, archive gloutonTypes.ArchiveWriter) error {
	file, err := archive.Create("bleemeo-config-status.json")
	if err != nil {
		return err
	}

	option := s.option

	// What was sent to the current agent only: the cache outlives registering again.
	agentID, _ := option.State.BleemeoCredentials()
	last := forAgent(option.Cache.ConfigStatusSent(), agentID)

	obj := struct {
		SendEnabled bool `json:"send_enabled"`
		// CurrentAccepted tells whether the current warnings are the value the API last accepted.
		CurrentAccepted   bool      `json:"current_accepted"`
		AcceptedAt        time.Time `json:"accepted_at"`
		LastAttemptAt     time.Time `json:"last_attempt_at"`
		LastAttemptFailed bool      `json:"last_attempt_failed"`
	}{
		SendEnabled:       SendEnabled(option),
		AcceptedAt:        last.AcceptedAt,
		LastAttemptAt:     last.LastAttemptAt,
		LastAttemptFailed: last.LastAttemptFailed,
	}

	if option.ConfigWarnings != nil {
		obj.CurrentAccepted = last.Hash != "" && NewPayload(option.ConfigWarnings()).hash == last.Hash
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")

	return enc.Encode(obj)
}

// SendEnabled tells whether Bleemeo allows sending the config status.
func SendEnabled(option types.Option) bool {
	if option.ConfigWarnings == nil {
		return false
	}

	cfg, ok := option.Cache.CurrentAccountConfig()

	return ok && cfg.SendConfigStatus
}
