package honcho

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRosterFromSpool(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "spool.jsonl")
	content := `{"kind":"human","peer_id":"272246668","name":"Haise","text":"привет"}
{"kind":"human","peer_id":"336690994","name":"You","text":"тут"}
{"kind":"human","peer_id":"8885882980","name":"kyo!","username":"copeambassador","text":"йо"}
{"kind":"bot","peer_id":"bot","text":"ответ"}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	chat := &chatMemory{recorder: &Recorder{spool: path}, botPeer: "bot", names: make(map[string]peerInfo)}
	m := &Memory{chats: map[int64]*chatMemory{1: chat}}
	refs := m.Roster(context.Background(), 1)
	if len(refs) != 3 {
		t.Fatalf("Roster = %d участников, хотим 3: %+v", len(refs), refs)
	}
	joined := make([]string, 0, len(refs))
	for _, r := range refs {
		joined = append(joined, r.Label)
	}
	text := strings.Join(joined, " | ")
	if !strings.Contains(text, "Haise (ID 272246668)") {
		t.Fatalf("нет Haise в ростере: %q", text)
	}
	if !strings.Contains(text, "You (ID 336690994)") {
		t.Fatalf("нет You в ростере: %q", text)
	}
	if !strings.Contains(text, "kyo! (@copeambassador, ID 8885882980)") {
		t.Fatalf("нет kyo с username: %q", text)
	}
}
