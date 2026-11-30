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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
	// unauthorized is how many calls are answered 401 first, as with a revoked token.
	unauthorized int
	// closeConnections closes every connection after its answer: a call sent again then goes
	// on a new connection, where the transport never rewinds a body it finds empty.
	closeConnections bool
	// padding lengthens the answers' body.
	padding int
	// connections counts the connections opened to the API.
	connections atomic.Int32
}

func (api *inventoryAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if api.closeConnections {
		w.Header().Set("Connection", "close")
	}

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

	if api.unauthorized > 0 {
		api.unauthorized--

		w.WriteHeader(http.StatusUnauthorized)

		return
	}

	if api.retryAfter != "" {
		w.Header().Set("Retry-After", api.retryAfter)
	}

	w.WriteHeader(api.status)
	_, _ = io.WriteString(w, `{"detail": "answer"}`+strings.Repeat(" ", api.padding))
}

func inventoryClient(t *testing.T, api *inventoryAPI) *wrapperClient {
	t.Helper()

	server := httptest.NewUnstartedServer(api)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			api.connections.Add(1)
		}
	}

	server.Start()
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

// TestInventoryCallAfterUnauthorized checks that the document is sent again in full when the
// token is refreshed after a 401.
func TestInventoryCallAfterUnauthorized(t *testing.T) {
	api := &inventoryAPI{status: http.StatusAccepted, unauthorized: 1, closeConnections: true}
	cl := inventoryClient(t, api)

	response, err := cl.PutInventory(t.Context(), "agent-id", []byte("gzip"))
	if err != nil || response.StatusCode != http.StatusAccepted {
		t.Fatalf("PutInventory() = %+v, %v", response, err)
	}

	if len(api.requests) != 2 {
		t.Fatalf("%d requests, want 2: %+v", len(api.requests), api.requests)
	}

	for i, got := range api.requests {
		if got.body != "gzip" {
			t.Errorf("request %d body = %q, want the document", i, got.body)
		}
	}
}

// TestInventoryCallReusesItsConnection checks that a long answer is read to its end, so that
// its connection serves the next call.
func TestInventoryCallReusesItsConnection(t *testing.T) {
	api := &inventoryAPI{status: http.StatusBadRequest, padding: 3 * inventoryResponseLimit}
	cl := inventoryClient(t, api)

	for range 3 {
		response, err := cl.PutInventory(t.Context(), "agent-id", []byte("gzip"))
		if err != nil || response.StatusCode != http.StatusBadRequest || len(response.Body) != inventoryResponseLimit {
			t.Fatalf("PutInventory() = %d, %d bytes, %v", response.StatusCode, len(response.Body), err)
		}
	}

	if got := api.connections.Load(); got != 1 {
		t.Errorf("%d connections, want 1", got)
	}
}
