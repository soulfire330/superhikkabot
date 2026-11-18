package digest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/markusmobius/go-trafilatura"

	"github.com/soulfire330/superhikkabot/internal/pdftext"
)

const (
	browserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxPageBytes     = 5 << 20
	maxPDFBytes      = 25 << 20
	minWebContent    = 150
	minPDFContent    = 80
)

// webpage достаёт текст по ссылке: PDF читаем текстовым слоем, страницу —
// сначала trafilatura, потом Firecrawl. Второй результат — был ли это PDF.
func (c *Client) webpage(ctx context.Context, source string) (string, bool, error) {
	body, contentType, localErr := c.fetch(ctx, source)
	isPDF := localErr == nil && looksLikePDF(source, contentType, body)

	var content string
	if localErr == nil {
		if isPDF {
			content, localErr = pdftext.Extract(body)
			if localErr != nil {
				localErr = fmt.Errorf("pdf: %w", localErr)
			}
		} else {
			content, localErr = trafilaturaText(body)
		}
	}

	minContent := minWebContent
	if isPDF {
		minContent = minPDFContent
	}
	if localErr == nil && len(strings.TrimSpace(content)) >= minContent {
		return content, isPDF, nil
	}

	if c.firecrawl != nil && c.firecrawl.Enabled() {
		scraped, err := c.firecrawl.Scrape(ctx, source)
		if err == nil && len(strings.TrimSpace(scraped)) >= minContent {
			return scraped, isPDF, nil
		}
		if err != nil {
			return "", isPDF, fmt.Errorf("page: extraction (%v), firecrawl (%v)", localErr, err)
		}
	}

	if localErr != nil {
		return "", isPDF, fmt.Errorf("page: %w", localErr)
	}
	return "", isPDF, fmt.Errorf("page has almost no text (less than %d characters)", minContent)
}

// fetch скачивает HTML или PDF. Лимит чтения — под PDF, страницу потом режем сами.
func (c *Client) fetch(ctx context.Context, source string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, "", fmt.Errorf("page request: %w", err)
	}
	req.Header.Set("User-Agent", browserUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/pdf;q=0.9,*/*;q=0.8")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("page request: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, "", fmt.Errorf("page not found")
	case http.StatusForbidden, http.StatusUnauthorized:
		return nil, "", fmt.Errorf("page is closed (HTTP %d)", resp.StatusCode)
	default:
		return nil, "", fmt.Errorf("page returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPDFBytes))
	if err != nil {
		return nil, "", fmt.Errorf("reading page: %w", err)
	}
	return body, resp.Header.Get("Content-Type"), nil
}

// looksLikePDF узнаёт PDF по заголовку, сигнатуре файла или расширению.
func looksLikePDF(source, contentType string, body []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "application/pdf") {
		return true
	}
	if bytes.HasPrefix(body, []byte("%PDF")) {
		return true
	}

	path := source
	if index := strings.IndexAny(path, "?#"); index >= 0 {
		path = path[:index]
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(path)), ".pdf")
}

func trafilaturaText(body []byte) (string, error) {
	if len(body) > maxPageBytes {
		body = body[:maxPageBytes]
	}

	extracted, err := trafilatura.Extract(bytes.NewReader(body), trafilatura.Options{})
	if err != nil {
		return "", fmt.Errorf("trafilatura: %w", err)
	}
	return strings.TrimSpace(extracted.ContentText), nil
}
