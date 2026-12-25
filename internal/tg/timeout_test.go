package tg

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type deadlineProbeTransport struct{ left time.Duration }

func (p *deadlineProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	deadline, ok := req.Context().Deadline()
	if ok {
		p.left = time.Until(deadline)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("{}")),
		Request:    req,
	}, nil
}

func TestDeadlineTransportPollVsSend(t *testing.T) {
	probe := &deadlineProbeTransport{}
	rt := &deadlineTransport{base: probe, poll: pollTimeout, send: sendTimeout}

	req, _ := http.NewRequest(http.MethodPost, "https://api.telegram.org/bot123/getUpdates", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if probe.left < 50*time.Second || probe.left > 70*time.Second {
		t.Fatalf("getUpdates deadline %s, хотим ~60s", probe.left)
	}

	req, _ = http.NewRequest(http.MethodPost, "https://api.telegram.org/bot123/sendVideo", nil)
	resp, err = rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if probe.left < 290*time.Second || probe.left > 310*time.Second {
		t.Fatalf("sendVideo deadline %s, хотим ~300s", probe.left)
	}
}
