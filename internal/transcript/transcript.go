// Package transcript чистит расшифровки от типовых галлюцинаций Whisper.
package transcript

import (
	"regexp"
	"strings"
)

// Whisper на тишине и музыке регулярно «вспоминает» подпись автора субтитров
// DimaTorzok из обучающих данных. В ответах модели это выглядит как реальная
// фраза из видео, поэтому такие вставки вырезаем до передачи в LLM.
var hallucinations = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(?:субтитры\s+)?(?:сделал[а]?|делал[а]?|создал[а]?|создавал[а]?|подготовил[а]?|редактировал[а]?|перев[её]л[а]?)\s*:?\s*(?:dima\s*torzok|дима\s*торжок)`),
	regexp.MustCompile(`(?i)dima\s*torzok`),
	regexp.MustCompile(`(?i)дима\s*торжок`),
}

// Clean убирает известные галлюцинации и пустые после них строки.
func Clean(text string) string {
	lines := strings.Split(text, "\n")
	cleaned := make([]string, 0, len(lines))

	for _, line := range lines {
		for _, re := range hallucinations {
			line = re.ReplaceAllString(line, "")
		}

		line = strings.TrimSpace(line)
		line = strings.Trim(line, " .,!?:;-—")
		if line != "" {
			cleaned = append(cleaned, line)
		}
	}

	return strings.Join(cleaned, "\n")
}
