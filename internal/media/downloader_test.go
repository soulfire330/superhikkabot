package media

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		{"attemptDeadline", context.DeadlineExceeded, true},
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

func TestIsTikTokUnavailable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"region", errors.New("ERROR: [TikTok] 1: Video not available, status code 10231"), true},
		{"blocked", errors.New("ERROR: [TikTok] 1: Your IP address is blocked, status code 10204"), true},
		{"gallery", errors.New("[tiktok][error] Region locked - Try downloading with a VPN/proxy connection"), true},
		{"network", errors.New("connection reset by peer"), false},
		{"private", errors.New("status code 10216"), false},
		{"nil", nil, false},
	}

	for _, tc := range cases {
		if got := isTikTokUnavailable(tc.err); got != tc.want {
			t.Errorf("%s: isTikTokUnavailable = %v, ждали %v", tc.name, got, tc.want)
		}
	}
}

func TestTikTokFallbackDownloadsVideo(t *testing.T) {
	mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("fake video bytes"))
	}))
	defer mediaServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("url"); got != "https://www.tiktok.com/@user/video/1" {
			t.Errorf("url = %q", got)
		}
		_, _ = fmt.Fprintf(w, `{"code":0,"msg":"success","data":{"play":%q,"duration":13}}`, mediaServer.URL+"/video.mp4")
	}))
	defer apiServer.Close()

	downloader := NewCLIDownloader(CLIConfig{
		TikTokFallbackURL: apiServer.URL,
		MaxFileSize:       1 << 20,
		MaxDuration:       600,
	})
	target := Target{URL: "https://www.tiktok.com/@user/video/1", Platform: PlatformTikTok, Kind: KindVideo}

	got, err := downloader.fallbackTikTok(context.Background(), target, t.TempDir(),
		errors.New("Video not available, status code 10231"))
	if err != nil {
		t.Fatalf("fallbackTikTok: %v", err)
	}
	if got.Kind != KindVideo || got.Duration != 13 {
		t.Fatalf("получили %+v, ждали видео на 13 секунд", got)
	}
	data, err := os.ReadFile(got.VideoPath)
	if err != nil {
		t.Fatalf("чтение файла: %v", err)
	}
	if string(data) != "fake video bytes" {
		t.Errorf("содержимое = %q", data)
	}
}

func TestTikTokFallbackDisabledIsUnavailable(t *testing.T) {
	downloader := NewCLIDownloader(CLIConfig{})
	target := Target{URL: "https://www.tiktok.com/@user/video/1", Platform: PlatformTikTok, Kind: KindVideo}

	_, err := downloader.fallbackTikTok(context.Background(), target, t.TempDir(),
		errors.New("Video not available, status code 10231"))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ошибка = %v, ждали ErrUnavailable", err)
	}
}

func TestRunWithRetriesBoundsEachAttempt(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "attempted")
	script := writeScript(t, dir, `#!/bin/sh
if [ ! -f "$MARKER" ]; then
	touch "$MARKER"
	sleep 5
fi
exit 0
`)

	downloader := NewCLIDownloader(CLIConfig{Retries: 1, AttemptTimeout: 200 * time.Millisecond})
	t.Setenv("MARKER", marker)

	if err := downloader.runWithRetries(context.Background(), script, nil); err != nil {
		t.Fatalf("runWithRetries: %v", err)
	}
}

func TestRunWithRetriesStopsOnParentDeadline(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "count")
	script := writeScript(t, dir, `#!/bin/sh
echo x >> "$COUNTER"
sleep 5
`)

	downloader := NewCLIDownloader(CLIConfig{Retries: 3, AttemptTimeout: 10 * time.Second})
	t.Setenv("COUNTER", counter)

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	err := downloader.runWithRetries(ctx, script, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ошибка = %v, ждали DeadlineExceeded", err)
	}
	data, _ := os.ReadFile(counter)
	if got := strings.Count(string(data), "x"); got != 1 {
		t.Errorf("запусков = %d, ждали 1", got)
	}
}

func TestIsFallbackWorthy(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"timeout", fmt.Errorf("yt-dlp: %w: попытка дольше 90s", context.DeadlineExceeded), true},
		{"network", errors.New("yt-dlp: read tcp: i/o timeout"), true},
		{"region", errors.New("yt-dlp: status code 10231"), true},
		{"tooLarge", fmt.Errorf("%w: 100 bytes", ErrTooLarge), false},
		{"tooLong", ErrTooLong, false},
		{"noMedia", ErrNoMedia, false},
		{"canceled", context.Canceled, false},
	}
	for _, tc := range cases {
		if got := isFallbackWorthy(tc.err); got != tc.want {
			t.Errorf("%s: isFallbackWorthy = %v, ждали %v", tc.name, got, tc.want)
		}
	}
}

func TestDownloadFallsBackOnNetworkTimeout(t *testing.T) {
	mediaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("fake video bytes"))
	}))
	defer mediaServer.Close()

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"code":0,"msg":"success","data":{"play":%q,"duration":13}}`, mediaServer.URL+"/video.mp4")
	}))
	defer apiServer.Close()

	dir := t.TempDir()
	script := writeScript(t, dir, `#!/bin/sh
echo "ERROR: read tcp: i/o timeout" >&2
exit 1
`)

	downloader := NewCLIDownloader(CLIConfig{
		YTDLP:             script,
		TikTokFallbackURL: apiServer.URL,
		MaxFileSize:       1 << 20,
		MaxDuration:       600,
	})
	target := Target{URL: "https://www.tiktok.com/@user/video/1", Platform: PlatformTikTok, Kind: KindVideo}

	got, err := downloader.Download(context.Background(), target, dir)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if got.Kind != KindVideo || got.Duration != 13 {
		t.Fatalf("получили %+v, ждали видео на 13 секунд", got)
	}
}

func TestFailTextUnavailable(t *testing.T) {
	got := failText(fmt.Errorf("%w: TikTok status code 10231", ErrUnavailable))
	if !strings.Contains(got, "unavailable") {
		t.Errorf("failText = %q", got)
	}
}
