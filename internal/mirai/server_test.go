package mirai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

type fakeBackend struct{}

func (fakeBackend) Execute(_ context.Context, command string, _ json.RawMessage) (any, *CommandError) {
	if command == "fail" {
		return nil, &CommandError{Code: 5, Message: "missing"}
	}
	return map[string]any{"command": command}, nil
}

func (fakeBackend) Health() map[string]any { return map[string]any{"qq_gateway_connected": true} }

func TestHTTPAuthenticationAcceptsSessionInsideJSONBody(t *testing.T) {
	server, err := NewServer(123456, "verify-key", "", fakeBackend{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()

	verifyResponse, err := http.Post(httpServer.URL+"/verify", "application/json", strings.NewReader(`{"verifyKey":"verify-key"}`))
	if err != nil {
		t.Fatal(err)
	}
	var verify map[string]any
	if err := json.NewDecoder(verifyResponse.Body).Decode(&verify); err != nil {
		t.Fatal(err)
	}
	verifyResponse.Body.Close()
	session := verify["session"].(string)

	body, _ := json.Marshal(map[string]any{"sessionKey": session, "target": 123})
	response, err := http.Post(httpServer.URL+"/groupList", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var result map[string]any
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result["code"].(float64) != 0 {
		t.Fatalf("HTTP command rejected body session: %#v", result)
	}
}

func TestWebsocketHandshakeCommandAndEvent(t *testing.T) {
	server, err := NewServer(123456, "verify-key", "", fakeBackend{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	endpoint, _ := url.Parse(httpServer.URL)
	endpoint.Scheme = "ws"
	endpoint.Path = "/all"
	query := endpoint.Query()
	query.Set("qq", "123456")
	query.Set("verifyKey", "verify-key")
	endpoint.RawQuery = query.Encode()

	conn, _, err := websocket.DefaultDialer.Dial(endpoint.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var handshake map[string]any
	if err := conn.ReadJSON(&handshake); err != nil {
		t.Fatal(err)
	}
	if handshake["syncId"] != "#" || handshake["data"].(map[string]any)["session"] == "" {
		t.Fatalf("unexpected handshake: %#v", handshake)
	}
	if err := conn.WriteJSON(map[string]any{"syncId": "request-1", "command": "groupList", "content": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	var response map[string]any
	if err := conn.ReadJSON(&response); err != nil {
		t.Fatal(err)
	}
	if response["syncId"] != "request-1" || response["data"].(map[string]any)["code"].(float64) != 0 {
		t.Fatalf("unexpected command response: %#v", response)
	}

	server.Publish(map[string]any{"type": "FriendMessage", "messageChain": []any{}, "sender": map[string]any{}})
	var event map[string]any
	if err := conn.ReadJSON(&event); err != nil {
		t.Fatal(err)
	}
	if event["data"].(map[string]any)["type"] != "FriendMessage" {
		t.Fatalf("unexpected event frame: %#v", event)
	}
}

func TestHealth(t *testing.T) {
	server, err := NewServer(123456, "verify-key", "", fakeBackend{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	data, _ := io.ReadAll(recorder.Result().Body)
	if recorder.Code != http.StatusOK || !bytes.Contains(data, []byte(`"qq_gateway_connected":true`)) {
		t.Fatalf("unexpected health response: status=%d body=%s", recorder.Code, data)
	}
}
