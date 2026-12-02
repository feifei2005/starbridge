package qqapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"starbridge/internal/config"
)

func TestClientRefreshesTokenAndSendsGroupMessage(t *testing.T) {
	var tokenCalls atomic.Int32
	var messageCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access", "expires_in": "7200"})
		case "/v2/groups/group-openid/messages":
			messageCalls.Add(1)
			if got := r.Header.Get("Authorization"); got != "QQBot access" {
				t.Fatalf("unexpected authorization header: %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "message-id", "timestamp": "2026-08-05T12:00:00+08:00"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := NewClient(config.QQConfig{
		AppID:        "app",
		ClientSecret: "secret",
		APIBase:      server.URL,
		TokenURL:     server.URL + "/token",
		Intents:      1 << 25,
	}, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		result, err := client.SendGroup(context.Background(), "group-openid", SendRequest{MsgType: 0, Content: "hello"})
		if err != nil {
			t.Fatal(err)
		}
		if result.ID != "message-id" {
			t.Fatalf("unexpected message id: %s", result.ID)
		}
	}
	if tokenCalls.Load() != 1 || messageCalls.Load() != 2 {
		t.Fatalf("unexpected call counts: token=%d message=%d", tokenCalls.Load(), messageCalls.Load())
	}
}

func TestDecodeAPIError(t *testing.T) {
	err := decodeAPIResponse(400, http.Header{"X-Tps-Trace-Id": []string{"trace-header"}}, []byte(`{"err_code":40054010,"message":"url not allowed"}`), nil)
	apiErr, ok := err.(*APIError)
	if !ok {
		t.Fatalf("expected APIError, got %T", err)
	}
	if apiErr.Code != 40054010 || apiErr.TraceID != "trace-header" {
		t.Fatalf("unexpected api error: %#v", apiErr)
	}
}
