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
	if !strings.Contains(text, "kyo! (@copeambassador; ID 8885882980)") {
		t.Fatalf("нет kyo с username: %q", text)
	}
}

func TestAliasesResolveAndMention(t *testing.T) {
	chat := &chatMemory{
		botPeer: "bot",
		names: map[string]peerInfo{
			"336690994": {name: "You"},
			"272246668": {name: "Haise"},
		},
		aliases: map[string][]string{
			"336690994": {"мистер ю", "ю"},
			"272246668": {"хайзе"},
		},
	}
	m := &Memory{chats: map[int64]*chatMemory{1: chat}}
	if got := m.Resolve(context.Background(), 1, "мистер ю"); got != "336690994" {
		t.Fatalf("Resolve(мистер ю) = %q, хотим 336690994", got)
	}
	if got := m.Resolve(context.Background(), 1, "хайзе"); got != "272246668" {
		t.Fatalf("Resolve(хайзе) = %q, хотим 272246668", got)
	}
	refs := m.Mentioned(1, "бро мистер ю кто такой")
	if len(refs) != 1 || refs[0].ID != "336690994" {
		t.Fatalf("Mentioned = %+v, хотим только You", refs)
	}
	if !strings.Contains(refs[0].Label, "также: мистер ю, ю") {
		t.Fatalf("в метке нет алиасов: %q", refs[0].Label)
	}
	if got := m.Mentioned(1, "лимит на юнит"); len(got) != 0 {
		t.Fatalf("ложное срабатывание алиаса: %+v", got)
	}
}
