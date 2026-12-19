package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testTools() []Tool {
	return []Tool{
		{Name: "web_search", Parameters: json.RawMessage(`{"type":"object"}`)},
		{Name: "link_digest", Parameters: json.RawMessage(`{"type":"object"}`)},
	}
}

func TestToolCallAsText(t *testing.T) {
	c := New("", "", "", testTools()...)

	tests := []struct {
		name string
		text string
		want bool
	}{
		{
			name: "backtick pseudo-call",
			text: "`web_search``query``site:claymath.org Millennium Problems`",
			want: true,
		},
		{
			name: "html code pseudo-call",
			text: "<code>web_search</code>query<code>site:claymath.org</code>",
			want: true,
		},
		{
			name: "json tool call",
			text: `{"tool_calls":[{"function":{"name":"web_search","arguments":"{\"query\":\"site:claymath.org\"}"}}]}`,
			want: true,
		},
		{
			name: "other tool with url arg",
			text: "link_digest url https://claymath.org/millennium-problems",
			want: true,
		},
		{
			name: "normal answer",
			text: "По официальным правилам решение должно быть опубликовано.",
			want: false,
		},
		{
			name: "tool mentioned in prose",
			text: "Я проверил это через web_search с запросом про правила премии.",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := c.toolCallAsText(tt.text); got != tt.want {
				t.Fatalf("toolCallAsText(%q) = %v, хотим %v", tt.text, got, tt.want)
			}
		})
	}
}

func chatCompletionJSON(content string) string {
	raw, _ := json.Marshal(map[string]any{
		"choices": []any{map[string]any{
			"message":       map[string]any{"role": "assistant", "content": content},
			"finish_reason": "stop",
		}},
	})
	return string(raw)
}

func TestCompleteRetriesWithoutToolsWhenCallPrintedAsText(t *testing.T) {
	var calls atomic.Int32
	leaked := "`web_search``query``site:claymath.org Millennium Problems`"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		n := calls.Add(1)
		if n == 1 {
			if !strings.Contains(string(body), `"tools"`) {
				t.Errorf("первый запрос без инструментов: %s", body)
			}
		} else {
			if strings.Contains(string(body), `"tools"`) {
				t.Errorf("повторный запрос всё ещё с инструментами: %s", body)
			}
			if !strings.Contains(string(body), noToolsPrompt) {
				t.Errorf("в повторном запросе нет инструкции отвечать текстом: %s", body)
			}
		}

		answer := "По официальным правилам премия присуждается после публикации."
		if n == 1 {
			answer = leaked
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, chatCompletionJSON(answer))
	}))
	defer srv.Close()

	c := New(srv.URL, "key", "model", testTools()...)
	answer, err := c.Complete(context.Background(), "Каковы правила премии?")
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if answer != "По официальным правилам премия присуждается после публикации." {
		t.Fatalf("неожиданный ответ: %q", answer)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("запросов: %d, хотим 2", got)
	}
}

func TestSystemPromptOnlyStyledForBro(t *testing.T) {
	var gotSystem string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		gotSystem = ""
		for _, m := range req.Messages {
			if m.Role == "system" {
				gotSystem = m.Content
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, chatCompletionJSON("нормальный ответ"))
	}))
	defer srv.Close()

	c := New(srv.URL, "key", "model")

	if _, err := c.Complete(context.Background(), "вопрос"); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if gotSystem != memorySystemPrompt {
		t.Fatalf("обычный промт = %q, хотим только блок памяти %q", gotSystem, memorySystemPrompt)
	}

	if _, err := c.Complete(WithHikkaStyle(context.Background()), "вопрос"); err != nil {
		t.Fatalf("Complete с стилизацией: %v", err)
	}
	if gotSystem != hikkaSystemPrompt {
		t.Fatalf("промт «бро» = %q, хотим %q", gotSystem, hikkaSystemPrompt)
	}
	if !strings.Contains(gotSystem, "увы") || strings.Contains(gotSystem, "убы") {
		t.Fatalf("в промте «бро» должно быть «увы», а не «убы»: %q", gotSystem)
	}
}

func TestMemoryPromptKeepsAttribution(t *testing.T) {
	for _, item := range []struct {
		name   string
		prompt string
	}{
		{"open", memorySystemPrompt},
		{"бро", hikkaSystemPrompt},
	} {
		for _, phrase := range []string{
			"не сведения о тебе",
			"под чьим именем он указан",
			"не подменяй свой ответ обстоятельствами собеседника",
		} {
			if !strings.Contains(item.prompt, phrase) {
				t.Errorf("промт %s: нет правила «%s»", item.name, phrase)
			}
		}
	}
}

func TestEverySystemPromptForbidsMarkdown(t *testing.T) {
	for _, item := range []struct {
		name   string
		prompt string
	}{
		{"open", memorySystemPrompt},
		{"бро", hikkaSystemPrompt},
	} {
		for _, phrase := range []string{"parse_mode=HTML", "Markdown запрещён", "<b>", "&lt;"} {
			if !strings.Contains(item.prompt, phrase) {
				t.Errorf("промт %s: нет правила разметки «%s»", item.name, phrase)
			}
		}
		if n := strings.Count(item.prompt, "## Разметка"); n != 1 {
			t.Errorf("промт %s: блок разметки встретился %d раз, хотим 1", item.name, n)
		}
	}
}

func TestCompleteRejectsPrintedCallInPlainFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, chatCompletionJSON("`web_search``query``site:claymath.org`"))
	}))
	defer srv.Close()

	c := New(srv.URL, "key", "model", testTools()...)
	if _, err := c.Complete(context.Background(), "вопрос"); err == nil {
		t.Fatal("псевдовызов в ответе без инструментов должен быть ошибкой")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonHTTPResponse(content string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(content)),
	}
}

// Таймаут отдельной попытки не должен убивать весь запрос: следующая попытка
// получает свежий requestTimeout.
func TestPostRetriesDeadlineExceeded(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return nil, fmt.Errorf("Post %q: %w", r.URL, context.DeadlineExceeded)
		}
		return jsonHTTPResponse(chatCompletionJSON("готово")), nil
	})}

	c := New("http://llm.test/v1/chat/completions", "key", "model").WithHTTPClient(client)
	answer, err := c.Raw(context.Background(), "system", "user", false)
	if err != nil {
		t.Fatalf("Raw: %v", err)
	}
	if answer != "готово" {
		t.Fatalf("ответ: %q", answer)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("запросов: %d, хотим 2", got)
	}
}

func TestPostRetriesServerErrorThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, "overloaded")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, chatCompletionJSON("готово"))
	}))
	defer srv.Close()

	c := New(srv.URL, "key", "model")
	answer, err := c.Raw(context.Background(), "system", "user", false)
	if err != nil {
		t.Fatalf("Raw: %v", err)
	}
	if answer != "готово" {
		t.Fatalf("ответ: %q", answer)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("запросов: %d, хотим 3", got)
	}
}

func TestPostStopsAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, "bad gateway")
	}))
	defer srv.Close()

	c := New(srv.URL, "key", "model")
	if _, err := c.Raw(context.Background(), "system", "user", false); err == nil {
		t.Fatal("ошибка после всех попыток ожидалась")
	}
	if got := calls.Load(); got != maxRequestAttempts {
		t.Fatalf("запросов: %d, хотим %d", got, maxRequestAttempts)
	}
}

func TestPostDoesNotRetryClientError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, "bad prompt")
	}))
	defer srv.Close()

	c := New(srv.URL, "key", "model")
	_, err := c.Raw(context.Background(), "system", "user", false)
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("ошибка: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("запросов: %d, хотим 1", got)
	}
}

func TestPostDoesNotRetryAfterParentCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		cancel()
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, "overloaded")
	}))
	defer srv.Close()

	c := New(srv.URL, "key", "model")
	if _, err := c.Raw(ctx, "system", "user", false); err == nil {
		t.Fatal("ошибка ожидалась")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("запросов после отмены контекста: %d, хотим 1", got)
	}
}

func TestRetryDelayUsesRetryAfter(t *testing.T) {
	if got := parseRetryAfter("2"); got != 2*time.Second {
		t.Fatalf("Retry-After: %s", got)
	}
	if got := parseRetryAfter("мусор"); got != 0 {
		t.Fatalf("некорректный Retry-After: %s", got)
	}
	if got := retryDelay(0, 0); got != retryBaseDelay {
		t.Fatalf("первая пауза: %s", got)
	}
	if got := retryDelay(1, 3*time.Second); got != 3*time.Second {
		t.Fatalf("пауза по Retry-After: %s", got)
	}
	if got := retryDelay(20, 0); got != maxRetryDelay {
		t.Fatalf("пауза должна быть ограничена: %s", got)
	}
}
