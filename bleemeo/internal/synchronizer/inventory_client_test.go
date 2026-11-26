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
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bleemeo/bleemeo-go"
)

// inventoryRequest is what the inventory API received.
type inventoryRequest struct {
	method, path, contentType, contentEncoding, authorization, body string
}

// inventoryAPI answers the inventory calls with status, and records them.
type inventoryAPI struct {
	requests   []inventoryRequest
	status     int
	retryAfter string
}

func (api *inventoryAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/o/token/" {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"token","token_type":"Bearer","refresh_token":"refresh","expires_in":3600}`)

		return
	}

	body, _ := io.ReadAll(r.Body)

	api.requests = append(api.requests, inventoryRequest{
		method:          r.Method,
		path:            r.URL.Path,
		contentType:     r.Header.Get("Content-Type"),
		contentEncoding: r.Header.Get("Content-Encoding"),
		authorization:   r.Header.Get("Authorization"),
		body:            string(body),
	})

	if api.retryAfter != "" {
		w.Header().Set("Retry-After", api.retryAfter)
	}

	w.WriteHeader(api.status)
	_, _ = io.WriteString(w, `{"detail": "answer"}`)
}

func inventoryClient(t *testing.T, api *inventoryAPI) *wrapperClient {
	t.Helper()

	server := httptest.NewServer(api)
	t.Cleanup(server.Close)

	client, err := bleemeo.NewClient(
		bleemeo.WithCredentials("user", "password"),
		bleemeo.WithOAuthClient(gloutonOAuthClientID, ""),
		bleemeo.WithEndpoint(server.URL),
	)
	if err != nil {
		t.Fatal(err)
	}

	return &wrapperClient{client: client}
}

// TestInventoryCalls checks the requests sent, and that refusals are answers, not errors.
func TestInventoryCalls(t *testing.T) {
	api := &inventoryAPI{status: http.StatusAccepted}
	cl := inventoryClient(t, api)

	response, err := cl.PutInventory(t.Context(), "agent-id", []byte("gzip"))
	if err != nil || response.StatusCode != http.StatusAccepted {
		t.Fatalf("PutInventory() = %+v, %v", response, err)
	}

	api.status = http.StatusConflict

	response, err = cl.InventoryHeartbeat(t.Context(), "agent-id", map[string]string{"content_hash": "sha256:a"})
	if err != nil || response.StatusCode != http.StatusConflict {
		t.Fatalf("InventoryHeartbeat() = %+v, %v", response, err)
	}

	api.status = http.StatusTooManyRequests
	api.retryAfter = "120"

	response, err = cl.DeleteInventory(t.Context(), "agent-id")
	if err != nil || response.StatusCode != http.StatusTooManyRequests || response.RetryAfter != 2*time.Minute {
		t.Fatalf("DeleteInventory() = %+v, %v", response, err)
	}

	if response.Body != `{"detail": "answer"}` {
		t.Errorf("body = %q", response.Body)
	}

	want := []inventoryRequest{
		{method: http.MethodPut, path: "/v1/agent/agent-id/inventory/", contentType: "application/json", contentEncoding: "gzip", body: "gzip"},
		{method: http.MethodPost, path: "/v1/agent/agent-id/inventory/heartbeat/", contentType: "application/json", body: `{"content_hash":"sha256:a"}`},
		{method: http.MethodDelete, path: "/v1/agent/agent-id/inventory/"},
	}

	if len(api.requests) != len(want) {
		t.Fatalf("%d requests, want %d: %+v", len(api.requests), len(want), api.requests)
	}

	for i, got := range api.requests {
		if got.authorization != "Bearer token" {
			t.Errorf("request %d not authenticated as the agent: %q", i, got.authorization)
		}

		got.authorization = ""
		if got != want[i] {
			t.Errorf("request %d = %+v, want %+v", i, got, want[i])
		}
	}
}
