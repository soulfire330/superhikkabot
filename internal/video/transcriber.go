package video

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/soulfire330/superhikkabot/internal/proxy"
	"github.com/soulfire330/superhikkabot/internal/transcript"
)

const (
	groqTimeout          = 60 * time.Second
	groqMaxResponseBytes = 10 << 20
	groqMaxAudioBytes    = 24 << 20
)

// Transcriber — распознавание речи через Groq Whisper.
type Transcriber struct {
	apiKey  string
	baseURL string
	model   string
	client  *http.Client
}

// NewTranscriber собирает клиент; пустой ключ делает распознавание выключенным.
// proxyURL непустой — трафик Groq идёт через прокси (Groq блокирует РФ по IP).
func NewTranscriber(apiKey, baseURL, model, proxyURL string) *Transcriber {
	if baseURL == "" {
		baseURL = "https://api.groq.com/openai/v1"
	}
	if model == "" {
		model = "whisper-large-v3"
	}

	client := &http.Client{Timeout: groqTimeout}
	if proxyURL != "" {
		transport, err := proxy.Transport(proxyURL)
		if err != nil {
			log.Printf("groq: прокси %q не поднялся: %v", proxyURL, err)
		} else {
			client.Transport = transport
		}
	}

	return &Transcriber{
		apiKey:  apiKey,
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		client:  client,
	}
}

// Enabled сообщает, настроен ли ключ.
func (t *Transcriber) Enabled() bool { return t != nil && t.apiKey != "" }

// Transcribe отправляет аудио в Whisper и возвращает речь без музыки и тишины.
func (t *Transcriber) Transcribe(ctx context.Context, audioPath string) (string, error) {
	if !t.Enabled() {
		return "", fmt.Errorf("GROQ_API_KEY is not set")
	}

	info, err := os.Stat(audioPath)
	if err != nil {
		return "", fmt.Errorf("audio file: %w", err)
	}
	if info.Size() > groqMaxAudioBytes {
		return "", fmt.Errorf("audio file is larger than %d bytes", groqMaxAudioBytes)
	}

	file, err := os.Open(audioPath)
	if err != nil {
		return "", fmt.Errorf("opening audio file: %w", err)
	}
	defer file.Close()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	part, err := writer.CreateFormFile("file", filepath.Base(audioPath))
	if err != nil {
		return "", fmt.Errorf("multipart file: %w", err)
	}
	if _, err := io.Copy(part, file); err != nil {
		return "", fmt.Errorf("reading audio file: %w", err)
	}

	for key, value := range map[string]string{
		"model":           t.model,
		"response_format": "verbose_json",
		"temperature":     "0",
	} {
		if err := writer.WriteField(key, value); err != nil {
			return "", fmt.Errorf("multipart field %s: %w", key, err)
		}
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("multipart close: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL+"/audio/transcriptions", &body)
	if err != nil {
		return "", fmt.Errorf("creating Groq request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+t.apiKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := t.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("Groq request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, groqMaxResponseBytes))
	if err != nil {
		return "", fmt.Errorf("reading Groq response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Groq returned HTTP %d: %s", resp.StatusCode, string(raw[:min(len(raw), 300)]))
	}

	var result struct {
		Text     string `json:"text"`
		Segments []struct {
			Text         string  `json:"text"`
			NoSpeechProb float64 `json:"no_speech_prob"`
			AvgLogprob   float64 `json:"avg_logprob"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("parsing Groq response: %w", err)
	}

	return joinSegments(result.Text, result.Segments), nil
}

func joinSegments(fallback string, segments []struct {
	Text         string  `json:"text"`
	NoSpeechProb float64 `json:"no_speech_prob"`
	AvgLogprob   float64 `json:"avg_logprob"`
}) string {
	if len(segments) == 0 {
		return transcript.Clean(fallback)
	}

	parts := make([]string, 0, len(segments))
	for _, segment := range segments {
		// Музыка и тишина иначе превращаются в галлюцинации вида «la la la».
		if segment.NoSpeechProb > 0.5 || segment.AvgLogprob < -1.0 {
			continue
		}
		if text := transcript.Clean(segment.Text); text != "" {
			parts = append(parts, text)
		}
	}

	return strings.TrimSpace(strings.Join(parts, " "))
}
