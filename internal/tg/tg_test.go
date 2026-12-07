package tg

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestSeparateAdjacentCode(t *testing.T) {
	in := "<code>web_search</code><code>site:claymath.org</code>"
	want := "<code>web_search</code> <code>site:claymath.org</code>"
	if got := separateAdjacentCode(in); got != want {
		t.Fatalf("separateAdjacentCode(%q) = %q, хотим %q", in, got, want)
	}
}

func TestSplitKeepsShortText(t *testing.T) {
	chunks := split("короткий текст")
	if len(chunks) != 1 || chunks[0] != "короткий текст" {
		t.Fatalf("получили %q", chunks)
	}
}

func TestSplitByParagraphs(t *testing.T) {
	paragraph := strings.Repeat("а", 2000)
	text := strings.Join([]string{paragraph, paragraph, paragraph}, "\n")

	chunks := split(text)
	if len(chunks) < 2 {
		t.Fatalf("длинный текст не разбился: %d кусков", len(chunks))
	}

	var total int
	for _, chunk := range chunks {
		if len([]rune(chunk)) > chunkLimit {
			t.Errorf("кусок длиннее лимита: %d", len([]rune(chunk)))
		}
		total += len([]rune(strings.ReplaceAll(chunk, "\n", "")))
	}

	if want := len([]rune(strings.ReplaceAll(text, "\n", ""))); total != want {
		t.Errorf("после разбиения %d символов, было %d", total, want)
	}
}

func TestSplitHardBreaksLongLine(t *testing.T) {
	text := strings.Repeat("б", chunkLimit*2+10)

	chunks := split(text)
	if len(chunks) != 3 {
		t.Fatalf("получили %d кусков, ждали 3", len(chunks))
	}
	for _, chunk := range chunks {
		if len([]rune(chunk)) > chunkLimit {
			t.Errorf("кусок длиннее лимита: %d", len([]rune(chunk)))
		}
	}
	if total := len([]rune(strings.Join(chunks, ""))); total != len([]rune(text)) {
		t.Errorf("склеенный текст %d, исходный %d", total, len([]rune(text)))
	}
}

func TestStripHTMLAndEscape(t *testing.T) {
	if got := stripHTML("<b>жирный</b> текст"); got != "жирный текст" {
		t.Errorf("stripHTML = %q", got)
	}
	if got := Escape("a < b & c"); got != "a &lt; b &amp; c" {
		t.Errorf("Escape = %q", got)
	}
}

func TestSlideshowBlocks(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		filepath.Join(dir, "0.jpg"),
		filepath.Join(dir, "1.jpg"),
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("jpeg"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	blocks, files, err := slideshowBlocks(paths)
	if err != nil {
		t.Fatalf("slideshowBlocks: %v", err)
	}
	defer closeFiles(files)

	if len(blocks) != 2 || blocks[0].Type != models.RichBlockTypePhoto {
		t.Fatalf("ждали два фото-блока, получили %+v", blocks)
	}
	if got := blocks[1].InputRichBlockPhoto.Photo.Media; got != "attach://photo1" {
		t.Fatalf("media = %q", got)
	}

	raw, err := json.Marshal(models.InputRichMessage{Blocks: []models.InputRichBlock{{
		Type:                    models.RichBlockTypeSlideshow,
		InputRichBlockSlideshow: &models.InputRichBlockSlideshow{Blocks: blocks},
	}}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"type":"slideshow"`, `"type":"photo"`, `attach://photo0`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("в сообщении нет %s: %s", want, raw)
		}
	}
}
