package honcho

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPeerContext(t *testing.T) {
	var path, query, auth string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, query, auth = r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(PeerContext{
			PeerID:         "bot",
			TargetID:       "42",
			Representation: "## Explicit\n- живёт в Тбилиси",
			PeerCard:       []string{"живёт в Тбилиси"},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "secret", "shb_main", server.Client(), nil)
	got, err := client.PeerContext(context.Background(), "bot", "42", "где живёт", 25)
	if err != nil {
		t.Fatalf("PeerContext: %v", err)
	}
	if path != "/v3/workspaces/shb_main/peers/bot/context" {
		t.Errorf("path = %q", path)
	}
	if !strings.Contains(query, "target=42") || !strings.Contains(query, "max_conclusions=25") {
		t.Errorf("query = %q", query)
	}
	if auth != "Bearer secret" {
		t.Errorf("auth = %q", auth)
	}
	if got.Representation == "" || len(got.PeerCard) != 1 {
		t.Errorf("ответ разобран неверно: %+v", got)
	}
}

func TestCreateMessages(t *testing.T) {
	var body struct {
		Messages []Message `json:"messages"`
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/workspaces/ws/sessions/tg_1/messages" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode([]Message{{ID: "m1", PeerID: "42", Content: "привет"}})
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", "ws", server.Client(), nil)
	out, err := client.CreateMessages(context.Background(), "tg_1", []Message{{PeerID: "42", Content: "привет"}})
	if err != nil {
		t.Fatalf("CreateMessages: %v", err)
	}
	if len(body.Messages) != 1 || body.Messages[0].PeerID != "42" {
		t.Errorf("тело запроса: %+v", body)
	}
	if len(out) != 1 || out[0].ID != "m1" {
		t.Errorf("ответ: %+v", out)
	}
}

func TestAPIErrorIsNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "нет такого peer", http.StatusNotFound)
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", "ws", server.Client(), nil)
	_, err := client.PeerContext(context.Background(), "bot", "unknown", "", 0)
	if err == nil {
		t.Fatal("ожидалась ошибка")
	}
	if !IsNotFound(err) {
		t.Errorf("IsNotFound(%v) = false", err)
	}
}

func TestWorkspaceChat(t *testing.T) {
	var body map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/workspaces/ws/chat" {
			t.Errorf("path = %q", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode(map[string]string{"content": "  ответ  "})
	}))
	defer server.Close()

	client := NewClient(server.URL, "key", "ws", server.Client(), nil)
	got, err := client.WorkspaceChat(context.Background(), "что обсуждали", "minimal")
	if err != nil {
		t.Fatalf("WorkspaceChat: %v", err)
	}
	if got != "ответ" {
		t.Errorf("content = %q", got)
	}
	if body["reasoning_level"] != "minimal" {
		t.Errorf("reasoning_level = %v", body["reasoning_level"])
	}
}
