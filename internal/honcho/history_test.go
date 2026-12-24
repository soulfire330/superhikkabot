package honcho

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalSearchMessages(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "spool.jsonl")
	content := `{"kind":"human","peer_id":"1","name":"kyo!","text":"упадок этики это стать человеком который вырос в интернете","created_at":"2026-12-23T23:53:00Z"}
{"kind":"human","peer_id":"1","name":"kyo!","text":"смотри https://tiktok.com/x тут ссылка","created_at":"2026-12-24T01:00:00Z"}
{"kind":"human","peer_id":"1","name":"kyo!","text":"по итогам дебатов пришли к выводу что телочку мне не найти","created_at":"2026-12-24T03:49:00Z"}
{"kind":"human","peer_id":"2","name":"tako","text":"обсуждали этики и мораль","created_at":"2026-12-24T02:00:00Z"}
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	chat := &chatMemory{recorder: &Recorder{spool: path}}

	got := localSearchMessages(chat, "1", "этики", 5)
	if !strings.Contains(got, "упадок этики") {
		t.Fatalf("не нашёл сообщение kyo: %q", got)
	}
	if strings.Contains(got, "tako") {
		t.Fatalf("попал другой участник: %q", got)
	}
	if got := localSearchMessages(chat, "1", "tiktok", 5); strings.Contains(got, "tiktok") {
		t.Fatalf("ссылка не вырезана: %q", got)
	}
	if got := localSearchMessages(chat, "1", "выводы", 5); !strings.Contains(got, "к выводу") {
		t.Fatalf("префиксная форма не нашлась: %q", got)
	}
	if got := localSearchMessages(chat, "", "этики", 5); !strings.Contains(got, "tako") {
		t.Fatalf("поиск по всему чату не нашёл tako: %q", got)
	}
}

func TestLocalPeerMessagesSkipsLinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "spool.jsonl")
	content := `{"kind":"human","peer_id":"1","text":"https://tiktok.com/x","created_at":"2026-12-24T01:00:00Z"}
{"kind":"human","peer_id":"1","text":"нормальная мысль","created_at":"2026-12-24T02:00:00Z"}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	chat := &chatMemory{recorder: &Recorder{spool: path}}
	got := localPeerMessages(chat, "1", 5)
	if strings.Contains(got, "http") {
		t.Fatalf("ссылка в последних сообщениях: %q", got)
	}
	if !strings.Contains(got, "нормальная мысль") {
		t.Fatalf("потеряно сообщение: %q", got)
	}
}
