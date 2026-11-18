// Package pdftext достаёт текстовый слой из PDF: без OCR, только то, что
// записано в файле. Сканы вернут пустую строку — это нормально.
package pdftext

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/ledongthuc/pdf"
)

// Extract собирает текст всех страниц PDF в одну строку.
func Extract(data []byte) (text string, err error) {
	if len(data) == 0 {
		return "", fmt.Errorf("empty PDF")
	}

	// Библиотека паникует на битых файлах — превращаем это в обычную ошибку.
	defer func() {
		if recovered := recover(); recovered != nil {
			text, err = "", fmt.Errorf("broken PDF: %v", recovered)
		}
	}()

	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", fmt.Errorf("reading PDF: %w", err)
	}

	var buf strings.Builder
	for page := 1; page <= reader.NumPage(); page++ {
		p := reader.Page(page)
		if p.V.IsNull() {
			continue
		}

		content, pageErr := p.GetPlainText(nil)
		if pageErr != nil {
			// Одна битая страница не должна стоить всего документа.
			continue
		}
		content = strings.TrimSpace(content)
		if content == "" {
			continue
		}
		if buf.Len() > 0 {
			buf.WriteString("\n\n")
		}
		buf.WriteString(content)
	}

	text = strings.TrimSpace(buf.String())
	if text == "" {
		return "", fmt.Errorf("PDF has no text layer")
	}
	return text, nil
}
