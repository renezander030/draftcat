package gmail

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type safetyTransport func(*http.Request) (*http.Response, error)

func (f safetyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func gmailSafetyClient(t *testing.T, status int, body string) {
	t.Helper()
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = safetyTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = old })
}
func TestOAuthRejectsInvalidReplies(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"status", `{"access_token":"new","expires_in":3600}`, 500},
		{"malformed", `{"access_token":"new","expires_in":3600} junk`, 200},
		{"empty", `{}`, 200}, {"expiry", `{"access_token":"new","expires_in":0}`, 200},
		{"null", `null`, 200},
		{"negative expiry", `{"access_token":"new","expires_in":-1}`, 200},
		{"overflow expiry", `{"access_token":"new","expires_in":9223372037}`, 200},
		{"blank token", `{"access_token":" ","expires_in":3600}`, 200},
		{"provider error", `{"access_token":"new","expires_in":3600,"error":"invalid_grant"}`, 200},
		{"oversize", `{"access_token":"new","expires_in":3600}` + strings.Repeat(" ", 4<<20), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gmailSafetyClient(t, tc.status, tc.body)
			for _, exchange := range []bool{false, true} {
				p := filepath.Join(t.TempDir(), "token.json")
				original := []byte(`{"token":"old"}`)
				if err := os.WriteFile(p, original, 0600); err != nil {
					t.Fatal(err)
				}
				g := &GmailConnector{tokenPath: p, accessToken: "old", token: GmailToken{Token: "old", TokenURI: "https://oauth.example/token"}}
				var err error
				if exchange {
					err = g.ExchangeCode("dummy", 8080)
				} else {
					err = g.refreshAccessToken()
				}
				got, _ := os.ReadFile(p)
				if err == nil || g.accessToken != "old" || string(got) != string(original) {
					t.Errorf("exchange=%v accepted or changed invalid credentials: err=%v token=%s file=%s", exchange, err, g.accessToken, got)
				}
			}
		})
	}
}

func TestOAuthAcceptsValidReplies(t *testing.T) {
	for _, exchange := range []bool{false, true} {
		t.Run(map[bool]string{false: "refresh", true: "exchange"}[exchange], func(t *testing.T) {
			gmailSafetyClient(t, 200, `{"access_token":"new","expires_in":3600,"refresh_token":"renewed","scope":"gmail.readonly"}`)
			p := filepath.Join(t.TempDir(), "token.json")
			if err := os.WriteFile(p, []byte(`{"custom":"preserved"}`), 0600); err != nil {
				t.Fatal(err)
			}
			g := &GmailConnector{tokenPath: p, token: GmailToken{TokenURI: "https://oauth.example/token", RefreshToken: "old-refresh"}}
			var err error
			if exchange {
				err = g.ExchangeCode("code", 8080)
			} else {
				err = g.refreshAccessToken()
			}
			if err != nil || g.accessToken != "new" || !g.expiresAt.After(time.Now()) {
				t.Fatalf("valid token rejected: %v", err)
			}
			saved, err := os.ReadFile(p)
			if err != nil || !strings.Contains(string(saved), `"custom": "preserved"`) {
				t.Fatalf("saved fields lost: %s %v", saved, err)
			}
			if exchange && (g.token.RefreshToken != "renewed" || len(g.token.Scopes) != 1) {
				t.Fatalf("exchange fields lost: %+v", g.token)
			}
		})
	}
}
