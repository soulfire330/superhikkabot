package media

import (
	"net/http"
	"net/url"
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
