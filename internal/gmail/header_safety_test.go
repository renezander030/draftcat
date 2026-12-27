package gmail

import (
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestReplyRejectsHeaderInjection(t *testing.T) {
	old := http.DefaultClient.Transport
	defer func() { http.DefaultClient.Transport = old }()
	calls := 0
	http.DefaultClient.Transport = safetyTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}}, nil
	})
	g := &GmailConnector{accessToken: "dummy", expiresAt: time.Now().Add(time.Hour)}
	for i := 0; i < 4; i++ {
		for _, bad := range []string{"\r\nBcc: extra@example.com", "\nBcc: extra@example.com", "\rBcc: extra@example.com"} {
			fields := []string{"to@example.com", "subject", "<id>", "<ref>"}
			fields[i] += bad
			if raw := BuildReplyRaw(fields[0], fields[1], fields[2], fields[3], "body"); raw != "" {
				t.Errorf("raw reply accepted field %d", i)
			}
			if err := g.CreateDraft(fields[0], fields[1], fields[2], fields[3], "thread", "body"); err == nil {
				t.Errorf("draft accepted field %d", i)
			}
			if err := g.SendReply(fields[0], fields[1], fields[2], fields[3], "thread", "body"); err == nil {
				t.Errorf("send accepted field %d", i)
			}
		}
	}
	if calls != 0 {
		t.Errorf("sent %d injected requests", calls)
	}
	if err := g.CreateDraft("to@example.com", "subject", "<id>", "<ref>", "thread", "body\r\nBcc: body text"); err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.URLEncoding.DecodeString(BuildReplyRaw("to@example.com", "subject", "<id>", "<ref>", "body"))
	if !strings.Contains(string(raw), "Subject: Re: subject") {
		t.Fatal(string(raw))
	}
}
