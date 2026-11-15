package media

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShortLinksUseMediaProxy(t *testing.T) {
	downloader := NewCLIDownloader(CLIConfig{Proxy: "http://127.0.0.1:10132"})

	transport, ok := downloader.httpClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("транспорт = %T, ждали *http.Transport", downloader.httpClient.Transport)
	}

	req, err := http.NewRequest(http.MethodGet, "https://vm.tiktok.com/ZMabc/", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}

	got, err := transport.Proxy(req)
	if err != nil {
		t.Fatalf("Proxy: %v", err)
	}
	want, _ := url.Parse("http://127.0.0.1:10132")
	if got == nil || got.String() != want.String() {
		t.Errorf("прокси = %v, ждали %v", got, want)
	}
}

func TestNoProxyKeepsDefaultTransport(t *testing.T) {
	downloader := NewCLIDownloader(CLIConfig{})
	if downloader.httpClient.Transport != nil {
		t.Errorf("без прокси транспорт = %v, ждали nil", downloader.httpClient.Transport)
	}
}

func TestIsTransientError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"reset", errors.New("curl: (35) Recv failure: Connection reset by peer"), true},
		{"timeout", errors.New("read tcp: i/o timeout"), true},
		{"http503", errors.New("HTTP Error 503: Service Unavailable"), true},
		{"tooLarge", fmt.Errorf("%w: 100 bytes", ErrTooLarge), false},
		{"blocked", errors.New("Your IP address is blocked from accessing this post"), false},
		{"unavailable", errors.New("Video unavailable"), false},
		{"unsupported", fmt.Errorf("%w: url", ErrUnsupported), false},
		{"unknown", errors.New("some parse error"), false},
		{"canceled", context.Canceled, false},
	}

	for _, tc := range cases {
		if got := isTransientError(tc.err); got != tc.want {
			t.Errorf("%s: isTransientError = %v, ждали %v", tc.name, got, tc.want)
		}
	}
}

func TestRunWithRetriesRetriesTransient(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "attempted")
	script := writeScript(t, dir, `#!/bin/sh
if [ ! -f "$MARKER" ]; then
	touch "$MARKER"
	echo "ERROR: Recv failure: Connection reset by peer" >&2
	exit 1
fi
exit 0
`)

	downloader := NewCLIDownloader(CLIConfig{Retries: 1})
	t.Setenv("MARKER", marker)

	if err := downloader.runWithRetries(context.Background(), script, nil); err != nil {
		t.Fatalf("runWithRetries: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("скрипт не запускался: %v", err)
	}
}

func TestRunWithRetriesStopsOnPermanentError(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	script := writeScript(t, dir, `#!/bin/sh
echo x >> "$COUNTER"
echo "ERROR: Unsupported URL: https://example.com" >&2
exit 1
`)

	downloader := NewCLIDownloader(CLIConfig{Retries: 3})
	t.Setenv("COUNTER", counter)

	if err := downloader.runWithRetries(context.Background(), script, nil); err == nil {
		t.Fatal("ждали ошибку")
	}
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("чтение счётчика: %v", err)
	}
	if got := strings.Count(string(data), "x"); got != 1 {
		t.Errorf("запусков = %d, ждали 1", got)
	}
}

func writeScript(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "fake.sh")
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}
