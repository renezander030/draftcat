package gmail

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type brokenGmailBody struct{ sent bool }

func (b *brokenGmailBody) Read(p []byte) (int, error) {
	if b.sent {
		return 0, errors.New("broken reply")
	}
	b.sent = true
	return copy(p, `{}`), nil
}
func (*brokenGmailBody) Close() error { return nil }
func TestGmailTransportIsBounded(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(map[bool]string{false: "oversize", true: "read error"}[broken], func(t *testing.T) {
			old := http.DefaultClient.Transport
			defer func() { http.DefaultClient.Transport = old }()
			http.DefaultClient.Transport = safetyTransport(func(r *http.Request) (*http.Response, error) {
				if _, ok := r.Context().Deadline(); !ok {
					t.Error("request has no deadline")
				}
				var body io.ReadCloser = io.NopCloser(strings.NewReader(strings.Repeat(" ", 4<<20) + `{}`))
				if broken {
					body = &brokenGmailBody{}
				}
				return &http.Response{StatusCode: 200, Body: body, Header: http.Header{}}, nil
			})
			g := &GmailConnector{accessToken: "dummy", expiresAt: time.Now().Add(time.Hour)}
			if _, err := g.apiGet("messages"); err == nil {
				t.Error("GET accepted invalid response")
			}
			if _, err := g.apiPost("drafts", []byte(`{}`)); err == nil {
				t.Error("POST accepted invalid response")
			}
		})
	}
}
