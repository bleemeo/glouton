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

// Package syncinventory sends the host's software inventory to Bleemeo (inventory contract §3):
// the full document when it changed, a daily heartbeat otherwise, and a deletion when the host
// opts out.
package syncinventory

import (
	"net/http"
	"time"

	bleemeoTypes "github.com/bleemeo/glouton/bleemeo/types"
)

const (
	// minPutInterval is the least time between two full documents: the collection already
	// spaces them, this guards against a loop of 409s.
	minPutInterval = 10 * time.Minute
	// heartbeatInterval is how often the API is told an unchanged document is still current,
	// so that it does not mark the inventory stale.
	heartbeatInterval = 24 * time.Hour
	// refusedRetryInterval is how long a document the API refused is not sent again: the same
	// document would be refused again, a newer Glouton or API may accept it.
	refusedRetryInterval = 24 * time.Hour
	// forbiddenPause is how long calls stop after a 403 (feature off for the account, agent
	// marked duplicated) or a 404 (an API without the endpoint).
	forbiddenPause = 6 * time.Hour
	// failurePause is how long calls stop after an unexpected answer.
	failurePause = 15 * time.Minute
	// defaultRetryAfter is the pause after a 429 without Retry-After.
	defaultRetryAfter = 10 * time.Minute
)

type action int

const (
	actionNone action = iota
	actionPut
	actionHeartbeat
	actionDelete
)

func (a action) String() string {
	switch a {
	case actionPut:
		return "put"
	case actionHeartbeat:
		return "heartbeat"
	case actionDelete:
		return "delete"
	case actionNone:
		return "none"
	}

	return "unknown"
}

// decide tells which call is due, given what was sent and the current document (nil before the
// first collection).
func decide(
	sent bleemeoTypes.InventorySent,
	localEnabled, accountEnabled bool,
	doc *bleemeoTypes.InventoryDocument,
	now time.Time,
) action {
	if now.Before(sent.PausedUntil) {
		return actionNone
	}

	// The host has the last word, even when the account has the feature off: a purge is never
	// refused.
	if !localEnabled {
		if sent.OptOutDone {
			return actionNone
		}

		return actionDelete
	}

	if !accountEnabled || doc == nil {
		return actionNone
	}

	if doc.ContentHash != sent.AcceptedHash {
		// The host no longer knows its pending updates, and the API holds a document that told
		// them: it would read this one as every update applied. Nothing is sent, heartbeats
		// included, until the host knows again: the API's document goes stale, as it is.
		if doc.PendingUnknown && sent.AcceptedHash != "" && !sent.AcceptedPendingUnknown {
			return actionNone
		}

		if doc.ContentHash == sent.RefusedHash && now.Before(sent.RefusedRetryAt) {
			return actionNone
		}

		if !sent.AcceptedAt.IsZero() && now.Sub(sent.AcceptedAt) >= 0 && now.Sub(sent.AcceptedAt) < minPutInterval {
			return actionNone
		}

		return actionPut
	}

	last := sent.AcceptedAt
	if sent.LastHeartbeatAt.After(last) {
		last = sent.LastHeartbeatAt
	}

	// A clock gone back before the last call counts as due.
	if now.Sub(last) >= heartbeatInterval || now.Before(last) {
		return actionHeartbeat
	}

	return actionNone
}

// forAgent returns what was sent to agentID: nothing when it was sent to another agent.
func forAgent(sent bleemeoTypes.InventorySent, agentID string) bleemeoTypes.InventorySent {
	if sent.AgentID != agentID {
		return bleemeoTypes.InventorySent{AgentID: agentID}
	}

	return sent
}

// outcome is what the API's answer to a call means for what is remembered.
type outcome struct {
	sent bleemeoTypes.InventorySent
	// sendNow is true when the answer asks for the full document at once: a 409 to a
	// heartbeat.
	sendNow bool
	// unexpected is set when the answer is neither a success nor a documented refusal.
	unexpected bool
}

// applyAnswer updates what is remembered after the API answered statusCode to the call.
func applyAnswer(
	sent bleemeoTypes.InventorySent,
	call action,
	contentHash string,
	pendingUnknown bool,
	statusCode int,
	retryAfter time.Duration,
	now time.Time,
) outcome {
	switch {
	case call == actionPut && statusCode == http.StatusAccepted:
		sent.AcceptedHash = contentHash
		sent.AcceptedPendingUnknown = pendingUnknown
		sent.AcceptedAt = now
		sent.RefusedHash = ""
		sent.OptOutDone = false
	case call == actionPut && (statusCode == http.StatusBadRequest || statusCode == http.StatusRequestEntityTooLarge):
		sent.RefusedHash = contentHash
		sent.RefusedRetryAt = now.Add(refusedRetryInterval)
	case call == actionHeartbeat && statusCode == http.StatusNoContent:
		sent.LastHeartbeatAt = now
	case call == actionHeartbeat && statusCode == http.StatusConflict:
		// The API does not hold this document: lost, purged, or its processing failed.
		sent.AcceptedHash = ""
		sent.AcceptedPendingUnknown = false
		sent.AcceptedAt = time.Time{}

		return outcome{sent: sent, sendNow: true}
	case call == actionDelete && (statusCode == http.StatusNoContent || statusCode == http.StatusNotFound):
		// Not a 403: the API accepts the deletion even when the account has the feature off,
		// and refuses it only to an agent marked duplicated, for a day. Paused like any 403,
		// the host asks again once that is over: final, its inventory would stay against its
		// request.
		sent = bleemeoTypes.InventorySent{AgentID: sent.AgentID, OptOutDone: true}
	case statusCode == http.StatusTooManyRequests:
		if retryAfter <= 0 {
			retryAfter = defaultRetryAfter
		}

		sent.PausedUntil = now.Add(retryAfter)
	case statusCode == http.StatusForbidden || statusCode == http.StatusNotFound:
		sent.PausedUntil = now.Add(forbiddenPause)
	default:
		sent.PausedUntil = now.Add(failurePause)

		return outcome{sent: sent, unexpected: true}
	}

	return outcome{sent: sent}
}
