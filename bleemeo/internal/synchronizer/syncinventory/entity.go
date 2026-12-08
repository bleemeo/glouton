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
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/bleemeo/glouton/bleemeo/internal/synchronizer/types"
	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
	"github.com/bleemeo/glouton/logger"
	gloutonTypes "github.com/bleemeo/glouton/types"
)

// SyncInventory sends the software inventory to the agent's inventory endpoint.
type SyncInventory struct {
	// option is read by DiagnosticArchive, which runs outside of the executions.
	option types.Option
	// now is the clock the calls are recorded with.
	now func() time.Time

	currentExecution types.SynchronizationExecution
	// call is what NeedSynchronization decided, doc the document it is about.
	call action
	doc  *bleemeoTypes.InventoryDocument
}

// New returns the entity. now is the synchronizer's clock.
func New(option types.Option, now func() time.Time) *SyncInventory {
	return &SyncInventory{option: option, now: now}
}

func (s *SyncInventory) Name() types.EntityName {
	return types.EntityInventory
}

func (s *SyncInventory) EnabledInMaintenance() bool {
	return false
}

func (s *SyncInventory) EnabledInSuspendedMode() bool {
	return false
}

func (s *SyncInventory) PrepareExecution(_ context.Context, execution types.SynchronizationExecution) (types.EntitySynchronizerExecution, error) {
	s.currentExecution = execution

	return s, nil
}

// NeedSynchronization decides the call; a true answer alone makes the execution call the API.
func (s *SyncInventory) NeedSynchronization(_ context.Context) (bool, error) {
	if s.currentExecution == nil {
		return false, fmt.Errorf("%w: currentExecution is nil", types.ErrUnexpectedWorkflow)
	}

	option := s.currentExecution.Option()
	if option.Inventory == nil {
		return false, nil
	}

	agentID, _ := option.State.BleemeoCredentials()
	if agentID == "" {
		return false, nil
	}

	sent := forAgent(option.Cache.InventorySent(), agentID)
	accountEnabled := SendEnabled(option)

	// While the account has the feature off, the API purges the inventory after a while: the
	// next document is sent in full rather than trusted to a heartbeat. Only when the account
	// config is known to say so: it may be missing for a moment, e.g. during a refresh.
	if cfg, ok := option.Cache.CurrentAccountConfig(); ok && !cfg.SendInventory && sent.AcceptedHash != "" {
		sent.AcceptedHash = ""
		sent.AcceptedPendingUnknown = false
		sent.AcceptedAt = time.Time{}
		option.Cache.SetInventorySent(sent)
	}

	var doc *bleemeoTypes.InventoryDocument

	if latest, ok := option.Inventory.Latest(); ok {
		doc = &latest
	}

	s.call = decide(sent, option.Inventory.LocallyEnabled(), accountEnabled, doc, s.currentExecution.StartedAt())
	s.doc = doc

	return s.call != actionNone, nil
}

func (s *SyncInventory) RefreshCache(_ context.Context, _ types.SyncType) error {
	return nil
}

// SyncRemoteAndLocal makes the call NeedSynchronization chose. An execution may call it without,
// when every entity is requested: then there is nothing to do.
func (s *SyncInventory) SyncRemoteAndLocal(ctx context.Context, _ types.SyncType) error {
	if s.currentExecution == nil {
		return fmt.Errorf("%w: currentExecution is nil", types.ErrUnexpectedWorkflow)
	}

	if s.call == actionNone {
		return nil
	}

	option := s.currentExecution.Option()
	agentID, _ := option.State.BleemeoCredentials()
	client := s.currentExecution.BleemeoAPIClient()

	call := s.call

	for {
		var (
			contentHash    string
			pendingUnknown bool
		)

		if s.doc != nil {
			contentHash = s.doc.ContentHash
			pendingUnknown = s.doc.PendingUnknown
		}

		var (
			response types.InventoryResponse
			err      error
		)

		switch call {
		case actionPut:
			response, err = client.PutInventory(ctx, agentID, s.doc.Body)
		case actionHeartbeat:
			response, err = client.InventoryHeartbeat(ctx, agentID, heartbeatBody(*s.doc))
		case actionDelete:
			response, err = client.DeleteInventory(ctx, agentID)
		case actionNone:
			return nil
		}

		// When the answer came, not when the execution started: the delays run from it.
		now := s.now()
		sent := forAgent(option.Cache.InventorySent(), agentID)

		if err != nil {
			sent.PausedUntil = now.Add(failurePause)
			option.Cache.SetInventorySent(sent)

			return err
		}

		result := applyAnswer(sent, call, contentHash, pendingUnknown, response.StatusCode, response.RetryAfter, now)
		option.Cache.SetInventorySent(result.sent)

		logAnswer(call, response)

		// A heartbeat the API does not recognize: the full document, at once.
		if !result.sendNow || s.doc == nil {
			return nil
		}

		call = actionPut
	}
}

func logAnswer(call action, response types.InventoryResponse) {
	switch response.StatusCode {
	case http.StatusAccepted, http.StatusNoContent, http.StatusConflict:
		logger.V(2).Printf("Inventory %s: %d", call, response.StatusCode)
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		// A collector bug, or an API stricter than this Glouton: the document is not sent again
		// before refusedRetryInterval.
		logger.V(1).Printf("Bleemeo refused the inventory (%d): %s", response.StatusCode, response.Body)
	default:
		logger.V(1).Printf("Inventory %s answered %d: %s", call, response.StatusCode, response.Body)
	}
}

// heartbeatBody tells the API the document did not change, and keeps fresh what is outside of
// the hash: when the host last refreshed its repository metadata.
func heartbeatBody(doc bleemeoTypes.InventoryDocument) map[string]any {
	body := map[string]any{
		"schema_version": doc.SchemaVersion,
		"content_hash":   doc.ContentHash,
		"generated_at":   doc.GeneratedAt,
	}

	if doc.MetadataRefreshedAt != nil {
		body["metadata_refreshed_at"] = *doc.MetadataRefreshedAt
	}

	return body
}

func (s *SyncInventory) FinishExecution(_ context.Context) {
	s.currentExecution = nil
	s.call = actionNone
	s.doc = nil
}

// DiagnosticArchive writes how sending the inventory goes. The document itself is in the
// agent's inventory.json.
func (s *SyncInventory) DiagnosticArchive(_ context.Context, archive gloutonTypes.ArchiveWriter) error {
	file, err := archive.Create("bleemeo-inventory.json")
	if err != nil {
		return err
	}

	option := s.option
	agentID, _ := option.State.BleemeoCredentials()

	obj := struct {
		SendEnabled    bool                       `json:"send_enabled"`
		LocallyEnabled bool                       `json:"locally_enabled"`
		CurrentHash    string                     `json:"current_hash"`
		NextCall       string                     `json:"next_call"`
		Sent           bleemeoTypes.InventorySent `json:"sent"`
	}{
		SendEnabled: SendEnabled(option),
		Sent:        forAgent(option.Cache.InventorySent(), agentID),
	}

	if option.Inventory != nil {
		obj.LocallyEnabled = option.Inventory.LocallyEnabled()

		var doc *bleemeoTypes.InventoryDocument

		if latest, ok := option.Inventory.Latest(); ok {
			doc = &latest
			obj.CurrentHash = latest.ContentHash
		}

		obj.NextCall = decide(obj.Sent, obj.LocallyEnabled, obj.SendEnabled, doc, s.now()).String()
	}

	enc := json.NewEncoder(file)
	enc.SetIndent("", "  ")

	return enc.Encode(obj)
}

// SendEnabled tells whether Bleemeo allows sending the inventory for this account.
func SendEnabled(option types.Option) bool {
	cfg, ok := option.Cache.CurrentAccountConfig()

	return ok && cfg.SendInventory
}
