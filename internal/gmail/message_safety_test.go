package gmail

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestGmailRejectsMalformedMessages(t *testing.T) {
	for _, body := range []string{`{"id":"partial","messages":[{"id":"partial"}]} junk`, `null`, `[]`} {
		t.Run(body, func(t *testing.T) {
			gmailSafetyClient(t, 200, body)
			g := &GmailConnector{accessToken: "dummy", expiresAt: time.Now().Add(time.Hour)}
			if _, err := g.FetchRecent("", 1); err == nil {
				t.Error("FetchRecent accepted invalid object")
			}
			if _, err := g.GetMessage("m"); err == nil {
				t.Error("GetMessage accepted invalid object")
			}
			if _, err := g.FetchThread("t"); err == nil {
				t.Error("FetchThread accepted invalid object")
			}
			if _, _, _, _, err := g.GetFullMessage("m"); err == nil {
				t.Error("GetFullMessage accepted invalid object")
			}
		})
	}
}

func TestRecentRejectsMalformedMessageDetail(t *testing.T) {
	old := http.DefaultClient.Transport
	defer func() { http.DefaultClient.Transport = old }()
	http.DefaultClient.Transport = safetyTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"messages":[{"id":"m"}]}`
		if strings.Contains(r.URL.Path, "/messages/") {
			body = `null`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	g := &GmailConnector{accessToken: "dummy", expiresAt: time.Now().Add(time.Hour)}
	if emails, err := g.FetchRecent("", 1); err == nil || len(emails) != 0 {
		t.Fatalf("partial fetch accepted: %v %v", emails, err)
	}
}
