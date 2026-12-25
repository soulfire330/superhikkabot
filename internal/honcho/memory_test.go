package honcho

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCardOnlyPeerCard(t *testing.T) {
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(PeerContext{
			PeerID:         "bot",
			TargetID:       "42",
			Representation: "## Выводы\n- обсуждал танцы в Nine Sols",
			PeerCard:       []string{"живёт в Тбилиси", "любит парирование"},
		})
	}))
	defer server.Close()

	spool := filepath.Join(t.TempDir(), "spool.jsonl")
	if err := os.WriteFile(spool, []byte(
		`{"kind":"human","peer_id":"42","name":"You","text":"бро самые динамичные танцы","created_at":"2026-12-25T16:52:25Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	chat := &chatMemory{
		client:   NewClient(server.URL, "key", "ws", server.Client(), nil),
		recorder: &Recorder{spool: spool},
		botPeer:  "bot",
		names:    make(map[string]peerInfo),
	}
	m := &Memory{chats: map[int64]*chatMemory{1: chat}}

	got := m.Card(context.Background(), 1, PeerRef{ID: "42", Label: "You"})
	if !strings.Contains(query, "target=42") {
		t.Errorf("query = %q, нет target=42", query)
	}
	if strings.Contains(query, "search_query") || strings.Contains(query, "max_conclusions") {
		t.Errorf("карточка не должна искать по вопросу: query = %q", query)
	}
	for _, want := range []string{"Сведения об участнике You", "живёт в Тбилиси", "любит парирование", "справочно"} {
		if !strings.Contains(got, want) {
			t.Errorf("в карточке нет %q: %q", want, got)
		}
	}
	for _, unwanted := range []string{"обсуждал танцы", "самые динамичные танцы", "16:52"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("в карточку попал разговор/выводы (%q): %q", unwanted, got)
		}
	}
	if card := m.Card(context.Background(), 1, PeerRef{ID: "bot", Label: "bot"}); card != "" {
		t.Errorf("карточка бота должна быть пустой: %q", card)
	}
}
