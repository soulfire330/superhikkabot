package honcho

import (
	"bufio"
	"encoding/json"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var historyURLPattern = regexp.MustCompile(`(?i)(https?://|www\.)[^\s<>"']+`)

// localPeerMessages возвращает последние текстовые сообщения участника из
// локального spool.jsonl (без ссылок). Это второй источник памяти: он не
// зависит от deriver'а и таймаутов Honcho.
func localPeerMessages(chat *chatMemory, peerID string, limit int) string {
	if chat == nil || peerID == "" || limit <= 0 {
		return ""
	}
	events := readSpoolEvents(chat.recorder.spool)

	var lines []string
	for i := len(events) - 1; i >= 0 && len(lines) < limit; i-- {
		ev := events[i]
		if ev.Kind != "human" || ev.PeerID != peerID {
			continue
		}
		text := cleanHistoryText(ev.Text)
		if text == "" {
			continue
		}
		lines = append(lines, formatHistoryLine(ev, text))
	}
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return strings.Join(lines, "\n")
}

// localSearchMessages ищет по ключевым словам в локальной истории чата
// (сырые сообщения людей, без ссылок). Если peerID пуст — по всему чату.
func localSearchMessages(chat *chatMemory, peerID, query string, limit int) string {
	if chat == nil || limit <= 0 {
		return ""
	}
	tokens := historyTokens(query)
	if len(tokens) == 0 {
		return ""
	}
	events := readSpoolEvents(chat.recorder.spool)

	type hit struct {
		ev    Event
		text  string
		score int
	}
	hits := make([]hit, 0, 8)
	for _, ev := range events {
		if ev.Kind != "human" {
			continue
		}
		if peerID != "" && ev.PeerID != peerID {
			continue
		}
		text := cleanHistoryText(ev.Text)
		if text == "" {
			continue
		}
		words := make(map[string]bool)
		for t := range historyTokens(text) {
			words[t] = true
		}
		score := 0
		for t := range tokens {
			for w := range words {
				if sameWord(t, w) {
					score++
					break
				}
			}
		}
		if score > 0 {
			hits = append(hits, hit{ev: ev, text: text, score: score})
		}
	}
	if len(hits) == 0 {
		return ""
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].ev.CreatedAt.After(hits[j].ev.CreatedAt)
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	// Выдаём в хронологическом порядке, чтобы разговор читался сверху вниз.
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].ev.CreatedAt.Before(hits[j].ev.CreatedAt) })

	lines := make([]string, 0, len(hits))
	for _, h := range hits {
		prefix := ""
		if peerID == "" {
			name := strings.TrimSpace(h.ev.Name)
			if name == "" {
				name = h.ev.PeerID
			}
			prefix = name + ": "
		}
		lines = append(lines, formatHistoryLine(h.ev, prefix+h.text))
	}
	return strings.Join(lines, "\n")
}

func formatHistoryLine(ev Event, text string) string {
	runes := []rune(text)
	if len(runes) > 360 {
		text = strings.TrimSpace(string(runes[:360])) + "…"
	}
	if ev.CreatedAt.IsZero() {
		return text
	}
	return "[" + ev.CreatedAt.Format("02.01 15:04") + "] " + text
}

func cleanHistoryText(text string) string {
	text = historyURLPattern.ReplaceAllString(text, " ")
	return strings.Join(strings.Fields(text), " ")
}

// sameWord склеивает словоформы для локального поиска: «выводы» и «к выводу»
// имеют общий префикс «вывод». Точное совпадение тоже подходит.
func sameWord(a, b string) bool {
	if a == b {
		return true
	}
	ra, rb := []rune(a), []rune(b)
	n := len(ra)
	if len(rb) < n {
		n = len(rb)
	}
	common := 0
	for i := 0; i < n && ra[i] == rb[i]; i++ {
		common++
	}
	return common >= 4
}

func historyTokens(text string) map[string]bool {
	out := make(map[string]bool)
	var b strings.Builder
	flush := func() {
		word := b.String()
		b.Reset()
		if len([]rune(word)) >= 3 {
			out[word] = true
		}
	}
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else if b.Len() > 0 {
			flush()
		}
	}
	if b.Len() > 0 {
		flush()
	}
	return out
}

func readSpoolEvents(path string) []Event {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var out []Event
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		out = append(out, ev)
	}
	return out
}
