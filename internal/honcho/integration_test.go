//go:build integration

package honcho

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestIntegration гоняет реальную запись и чтение. Запуск:
//
//	HONCHO_TEST_KEY="$(cat /tmp/shbtest.jwt)" \
//	HONCHO_TEST_WORKSPACE=shbtest \
//	go test -tags integration ./internal/honcho -run TestIntegration -v
func TestIntegration(t *testing.T) {
	key := os.Getenv("HONCHO_TEST_KEY")
	if key == "" {
		t.Skip("HONCHO_TEST_KEY не задан")
	}
	base := os.Getenv("HONCHO_TEST_BASE")
	if base == "" {
		base = "http://10.20.20.74:8000"
	}
	workspace := os.Getenv("HONCHO_TEST_WORKSPACE")
	if workspace == "" {
		workspace = "shbtest"
	}

	client := NewClient(base, key, workspace, nil, nil)
	recorder, err := NewRecorder(RecorderConfig{
		ChatID:     -9001,
		Workspace:  workspace,
		BotPeer:    "bot",
		SessionGap: 6 * time.Hour,
		Dir:        t.TempDir(),
	}, client)
	if err != nil {
		t.Fatalf("NewRecorder: %v", err)
	}
	defer recorder.Close()

	suffix := fmt.Sprintf("%d", time.Now().Unix())
	alice := "it_alice_" + suffix
	bob := "it_bob_" + suffix
	now := time.Now().UTC()

	recorder.Start()
	recorder.Enqueue(Event{Kind: "human", ChatID: -9001, MessageID: 1001, PeerID: alice,
		Name: "Алиса", Username: "alice_it", Text: "Я живу в Тбилиси и люблю горные лыжи.", CreatedAt: now})
	recorder.Enqueue(Event{Kind: "human", ChatID: -9001, MessageID: 1002, PeerID: bob,
		Name: "Боб", Username: "bob_it", Text: "У меня есть кот Барсик, ему три года.", CreatedAt: now.Add(time.Minute)})
	recorder.Enqueue(Event{Kind: "bot", ChatID: -9001, MessageID: 1003, PeerID: "bot",
		Text: "Принято, запомнил.", CreatedAt: now.Add(2 * time.Minute)})

	deadline := time.Now().Add(20 * time.Second)
	for {
		recorder.stateMu.Lock()
		offset := recorder.current.Offset
		session := recorder.current.SessionID
		recorder.stateMu.Unlock()
		if offset > 0 && session != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("очередь не разобралась за 20 секунд")
		}
		time.Sleep(200 * time.Millisecond)
	}

	var representation string
	deadline = time.Now().Add(150 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		known, err := client.PeerContext(ctx, "bot", alice, "где живёт и чем увлекается", 25)
		cancel()
		if err == nil {
			representation = strings.TrimSpace(known.Representation)
			if strings.Contains(strings.ToLower(representation), "тбилиси") || strings.Contains(strings.ToLower(representation), "tbilisi") {
				break
			}
		}
		time.Sleep(5 * time.Second)
	}
	if representation == "" {
		t.Fatal("deriver не построил представление об участнике")
	}
	if !strings.Contains(strings.ToLower(representation), "тбилиси") && !strings.Contains(strings.ToLower(representation), "tbilisi") {
		t.Fatalf("в представлении нет факта о Тбилиси: %q", representation)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	answer, err := client.WorkspaceChat(ctx, "Что известно про Алису?", "minimal")
	if err != nil {
		t.Fatalf("WorkspaceChat: %v", err)
	}
	if strings.TrimSpace(answer) == "" {
		t.Fatal("Honcho Chat вернул пустой ответ")
	}

	t.Logf("representation:\n%s", representation)
	t.Logf("chat:\n%s", answer)
}
