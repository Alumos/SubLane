package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWebsocketConfiguredRequestBodyLimit(t *testing.T) {
	const limit = 1024
	var calls atomic.Int32
	fixture := newForwardingFixture(t, "codex", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"output\":[]}}\n\n")
	}, false, limit)
	for _, size := range []int{limit - 1, limit, limit + 1} {
		func() {
			conn, _, err := websocket.DefaultDialer.Dial(strings.Replace(fixture.server.URL, "http://", "ws://", 1)+"/v1/responses", http.Header{"Authorization": {"Bearer " + fixture.secret}})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			raw := `{"type":"response.create","model":"synthetic-model","input":[]}`
			raw += strings.Repeat(" ", size-len(raw))
			if err := conn.WriteMessage(websocket.TextMessage, []byte(raw)); err != nil {
				t.Fatal(err)
			}
			for {
				_, data, err := conn.ReadMessage()
				if size > limit {
					if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
						t.Fatalf("oversized websocket message: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				var event struct {
					Type string `json:"type"`
				}
				if err := json.Unmarshal(data, &event); err != nil {
					t.Fatal(err)
				}
				if event.Type == "error" {
					t.Fatal("request within websocket limit rejected")
				}
				if event.Type == "response.completed" {
					return
				}
			}
		}()
	}
	if calls.Load() != 2 {
		t.Fatalf("oversized websocket message reached upstream: calls=%d", calls.Load())
	}
}

func TestWebsocketPrewarmAndPerTurnKeyRevocation(t *testing.T) {
	buffer := captureLogs(t, slog.LevelInfo)
	var calls atomic.Int32
	fixture := newForwardFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_test\",\"output\":[]}}\n\n")
	})
	conn, response, err := websocket.DefaultDialer.Dial(strings.Replace(fixture.server.URL, "http://", "ws://", 1)+"/v1/responses", http.Header{"Authorization": {"Bearer " + fixture.secret}})
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		t.Fatalf("websocket upgrade: %d %v", status, err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	read := func(want string) map[string]any {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			var event map[string]any
			if json.Unmarshal(data, &event) != nil {
				t.Fatal("invalid websocket event")
			}
			if event["type"] == want {
				return event
			}
			if event["type"] == "error" {
				t.Fatal("unexpected websocket error")
			}
		}
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "model": "synthetic-model", "input": []any{}, "generate": false}); err != nil {
		t.Fatal(err)
	}
	warmed := read("response.completed")
	if warmed["request_id"] != nil {
		t.Fatal("prewarm fabricated a recorded request ID")
	}
	if calls.Load() != 0 {
		t.Fatal("prewarm made a generation request")
	}
	previous := warmed["response"].(map[string]any)["id"]
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "previous_response_id": previous, "input": []any{}}); err != nil {
		t.Fatal(err)
	}
	completed := read("response.completed")
	id, ok := completed["request_id"].(string)
	if !ok || !strings.HasPrefix(id, "req_") {
		t.Fatal("missing turn correlation", completed)
	}
	if calls.Load() != 1 {
		t.Fatal("generation was not forwarded")
	}
	if _, err := fixture.keys.Revoke(context.Background(), fixture.userID, fixture.keyID); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"type": "response.create", "previous_response_id": "resp_test", "input": []any{}}); err != nil {
		t.Fatal(err)
	}
	rejected := read("error")
	if rejected["request_id"] != nil {
		t.Fatal("unrecorded turn reused previous correlation")
	}
	detail := rejected["error"].(map[string]any)
	if detail["code"] != "invalid_api_key" || calls.Load() != 1 {
		t.Fatal("revoked key started another turn")
	}
	found := false
	for _, record := range buffer.records(t) {
		if record["msg"] == "Gateway request rejected" {
			found = true
			if record["stage"] != "authenticate" || record["connection_id"] != response.Header.Get("X-Request-ID") || record["request_id"] != nil || record["error_code"] != "invalid_api_key" {
				t.Fatal("unrecorded rejection reused a turn log ID or lost its stage", record)
			}
		}
	}
	if !found {
		t.Fatal("revoked key rejection was not logged")
	}
}

func TestUploadsShareBudgetAcrossTransports(t *testing.T) {
	f := newForwardFixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("overloaded request reached upstream") })
	budget := &BodyBudget{}
	server := httptest.NewServer(New(Options{Keys: f.keys, Gateway: f.forwarding, BodyBudget: budget}))
	defer server.Close()
	other := httptest.NewServer(New(Options{Keys: f.keys, Gateway: f.forwarding, BodyBudget: budget}))
	defer other.Close()
	headers := http.Header{"Authorization": {"Bearer " + f.secret}, "Content-Type": {"application/json"}}
	conn, _, err := websocket.DefaultDialer.Dial(strings.Replace(other.URL, "http://", "ws://", 1)+"/v1/responses", headers)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	reader, writer := io.Pipe()
	defer writer.Close()
	r := httptest.NewRequest("POST", "/v1/responses", reader)
	r.Header = headers.Clone()
	r.ContentLength = f.forwarding.MaxRequestBody()
	done := make(chan struct{})
	go func() { defer close(done); server.Config.Handler.ServeHTTP(httptest.NewRecorder(), r) }()
	if _, err = writer.Write([]byte("{")); err != nil {
		t.Fatal(err)
	}
	small := httptest.NewRequest("POST", "/v1/responses", strings.NewReader("{"))
	small.Header = headers.Clone()
	reply := httptest.NewRecorder()
	other.Config.Handler.ServeHTTP(reply, small)
	if reply.Code != 400 {
		t.Errorf("large upload starved small requests: %d", reply.Code)
	}
	large := strings.Repeat(" ", 128<<10) + "{"
	chunked := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(large))
	chunked.ContentLength = -1
	chunked.Header = headers.Clone()
	w := httptest.NewRecorder()
	other.Config.Handler.ServeHTTP(w, chunked)
	if w.Code != 429 || !strings.Contains(w.Body.String(), "gateway_busy") {
		t.Errorf("chunked request: %d", w.Code)
	}
	if err = conn.WriteMessage(websocket.TextMessage, []byte(large)); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(data), "gateway_busy") {
		t.Error("websocket ignored concurrent upload", err)
	}
	writer.CloseWithError(io.ErrUnexpectedEOF)
	<-done
	if err = conn.WriteMessage(websocket.TextMessage, []byte(large)); err != nil {
		t.Fatal(err)
	}
	_, data, err = conn.ReadMessage()
	if err != nil || strings.Contains(string(data), "gateway_busy") {
		t.Error("failed upload leaked budget", err)
	}
}
