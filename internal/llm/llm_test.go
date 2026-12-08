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
