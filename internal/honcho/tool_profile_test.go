package honcho

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/soulfire330/superhikkabot/internal/llm"
)

func TestMemoryProfileTool(t *testing.T) {
	var (
		gotPath   string
		gotTarget string
		gotQuery  string
		gotLevel  string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var body struct {
			Target         string `json:"target"`
			Query          string `json:"query"`
			ReasoningLevel string `json:"reasoning_level"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		gotTarget = body.Target
		gotQuery = body.Query
		gotLevel = body.ReasoningLevel
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":"Портрет 123: любит Rust и помогает другим."}`))
	}))
	defer server.Close()

	memory, err := New(
		Options{
			BaseURL:       server.URL,
			ContextChars:  1200,
			RecallTimeout: 5 * time.Second,
			Dir:           t.TempDir(),
		},
		[]ChatOptions{{
			ChatID:    1,
			Workspace: "ws",
			APIKey:    "test-key",
			BotPeer:   "bot",
		}},
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	tools := memory.Tools()
	var profile *llm.Tool
	for i := range tools {
		if tools[i].Name == "memory_profile" {
			profile = &tools[i]
			break
		}
	}
	if profile == nil {
		t.Fatal("memory_profile tool not found")
	}

	out, err := profile.Execute(WithChat(context.Background(), 1), `{"peer":"123"}`)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "Портрет 123") {
		t.Fatalf("unexpected output: %q", out)
	}
	if gotPath != "/v3/workspaces/ws/peers/bot/chat" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotTarget != "123" {
		t.Fatalf("target = %q", gotTarget)
	}
	if gotLevel != "medium" {
		t.Fatalf("reasoning_level = %q", gotLevel)
	}
	if !strings.Contains(gotQuery, "резюме") {
		t.Fatalf("query = %q", gotQuery)
	}
}
