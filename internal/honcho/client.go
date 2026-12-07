// Package honcho — клиент Honcho v3, фоновая запись переписки и чтение памяти.
package honcho

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxResponseBytes = 8 << 20
	defaultTimeout   = 30 * time.Second
)

// PeerConfig — настройки peer'а в сессии Honcho.
type PeerConfig struct {
	ObserveMe     bool `json:"observe_me"`
	ObserveOthers bool `json:"observe_others"`
}

// Message — сообщение для загрузки в Honcho.
type Message struct {
	ID        string         `json:"id,omitempty"`
	PeerID    string         `json:"peer_id"`
	Content   string         `json:"content"`
	CreatedAt string         `json:"created_at,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// PeerContext — то, что Honcho знает о target с точки зрения observer'а.
type PeerContext struct {
	PeerID         string   `json:"peer_id"`
	TargetID       string   `json:"target_id"`
	Representation string   `json:"representation"`
	PeerCard       []string `json:"peer_card"`
}

// APIError — ответ Honcho с не-2xx статусом.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("honcho: HTTP %d: %s", e.Status, e.Body)
}

// IsNotFound сообщает, что Honcho ответил 404.
func IsNotFound(err error) bool {
	apiErr, ok := err.(*APIError)
	return ok && apiErr.Status == http.StatusNotFound
}

// Client — REST-клиент Honcho с workspace-scoped JWT.
type Client struct {
	baseURL   string
	apiKey    string
	workspace string
	http      *http.Client
	logger    *log.Logger
}

// NewClient собирает клиент. Таймаут задаётся контекстом вызова.
func NewClient(baseURL, apiKey, workspace string, httpClient *http.Client, logger *log.Logger) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Client{
		baseURL:   strings.TrimRight(baseURL, "/"),
		apiKey:    apiKey,
		workspace: workspace,
		http:      httpClient,
		logger:    logger,
	}
}

func (c *Client) path(parts ...string) string {
	p := "/v3/workspaces/" + url.PathEscape(c.workspace)
	for _, part := range parts {
		p += "/" + url.PathEscape(part)
	}
	return p
}

func (c *Client) logf(format string, args ...any) {
	if c.logger != nil {
		c.logger.Printf(format, args...)
	}
}

// do выполняет запрос. Если у контекста нет дедлайна, ставит defaultTimeout.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("honcho: marshal: %w", err)
		}
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return fmt.Errorf("honcho: request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("honcho: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("honcho: чтение ответа: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &APIError{Status: resp.StatusCode, Body: truncate(strings.TrimSpace(string(raw)), 500)}
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("honcho: разбор ответа: %w", err)
	}
	return nil
}

// EnsureSession создаёт сессию с настройками peer'ов. Повторный вызов безопасен.
func (c *Client) EnsureSession(ctx context.Context, sessionID string, peers map[string]PeerConfig) error {
	body := map[string]any{"id": sessionID, "peers": peers}
	return c.do(ctx, http.MethodPost, c.path("sessions"), body, nil)
}

// AddPeers добавляет peer'ов в существующую сессию.
func (c *Client) AddPeers(ctx context.Context, sessionID string, peers map[string]PeerConfig) error {
	return c.do(ctx, http.MethodPost, c.path("sessions", sessionID, "peers"), peers, nil)
}

// CreateMessages загружает сообщения в сессию.
func (c *Client) CreateMessages(ctx context.Context, sessionID string, messages []Message) ([]Message, error) {
	var out []Message
	err := c.do(ctx, http.MethodPost, c.path("sessions", sessionID, "messages"), map[string]any{"messages": messages}, &out)
	return out, err
}

type messagePage struct {
	Items []Message `json:"items"`
}

// Peer — краткая запись peer'а из списка workspace.
type Peer struct {
	ID       string         `json:"id"`
	Metadata map[string]any `json:"metadata"`
}

type peerPage struct {
	Items []Peer `json:"items"`
}

// ListPeers возвращает peer'ов workspace (до 100).
func (c *Client) ListPeers(ctx context.Context) ([]Peer, error) {
	var out peerPage
	path := c.path("peers", "list") + "?size=100"
	err := c.do(ctx, http.MethodPost, path, map[string]any{}, &out)
	return out.Items, err
}

// FindMessages ищет сообщения сессии по filters (например, metadata).
func (c *Client) FindMessages(ctx context.Context, sessionID string, filters map[string]any) ([]Message, error) {
	var out messagePage
	path := c.path("sessions", sessionID, "messages", "list") + "?size=100"
	err := c.do(ctx, http.MethodPost, path, map[string]any{"filters": filters}, &out)
	return out.Items, err
}

// PeerContext возвращает представление target'а с точки зрения observer'а.
func (c *Client) PeerContext(ctx context.Context, observer, target, query string, maxConclusions int) (PeerContext, error) {
	q := url.Values{}
	q.Set("target", target)
	if query != "" {
		q.Set("search_query", query)
	}
	if maxConclusions > 0 {
		q.Set("max_conclusions", strconv.Itoa(maxConclusions))
	}

	var out PeerContext
	path := c.path("peers", observer, "context") + "?" + q.Encode()
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// PeerChat — диалектика Honcho: ответ о target'е с точки зрения observer'а.
func (c *Client) PeerChat(ctx context.Context, observer, target, query, reasoning string) (string, error) {
	body := map[string]any{"query": query, "target": target}
	if reasoning != "" {
		body["reasoning_level"] = reasoning
	}
	var out struct {
		Content string `json:"content"`
	}
	if err := c.do(ctx, http.MethodPost, c.path("peers", observer, "chat"), body, &out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.Content), nil
}

// WorkspaceChat — диалектика по всему workspace.
func (c *Client) WorkspaceChat(ctx context.Context, query, reasoning string) (string, error) {
	body := map[string]any{"query": query}
	if reasoning != "" {
		body["reasoning_level"] = reasoning
	}
	var out struct {
		Content string `json:"content"`
	}
	if err := c.do(ctx, http.MethodPost, c.path("chat"), body, &out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.Content), nil
}

// UpdatePeer обновляет метаданные peer'а.
func (c *Client) UpdatePeer(ctx context.Context, peerID string, metadata map[string]any) error {
	return c.do(ctx, http.MethodPut, c.path("peers", peerID), map[string]any{"metadata": metadata}, nil)
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "…"
}
