package gmail

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOAuthPreservesProviderErrors(t *testing.T) {
	for _, status := range []int{400, 200} {
		for _, exchange := range []bool{false, true} {
			t.Run(fmt.Sprintf("status%d/exchange%v", status, exchange), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(status)
					fmt.Fprint(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
				}))
				defer server.Close()
				path := filepath.Join(t.TempDir(), "token.json")
				original := []byte(`{"token":"previous-token"}`)
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
				g := &GmailConnector{tokenPath: path, accessToken: "previous-token", expiresAt: time.Now().Add(time.Hour), token: GmailToken{Token: "previous-token", TokenURI: server.URL}}
				savedToken, savedExpiry := g.token, g.expiresAt
				var err error
				if exchange {
					err = g.ExchangeCode("dummy-code", 8080)
				} else {
					err = g.refreshAccessToken()
				}
				if err == nil || !strings.Contains(err.Error(), "invalid_grant") || !strings.Contains(err.Error(), "Token has been expired or revoked.") {
					t.Errorf("provider reason lost: %v", err)
				}
				got, readErr := os.ReadFile(path)
				if readErr != nil || string(got) != string(original) || g.accessToken != "previous-token" || g.token.Token != savedToken.Token || !g.expiresAt.Equal(savedExpiry) {
					t.Error("provider error changed saved credentials")
				}
			})
		}
	}
}

func TestGmailPreservesProviderErrors(t *testing.T) {
	gmailSafetyClient(t, 403, `{"error":{"code":403,"message":"Insufficient permission for this operation."}}`)
	g := &GmailConnector{accessToken: "dummy-token", expiresAt: time.Now().Add(time.Hour)}
	for _, post := range []bool{false, true} {
		var err error
		if post {
			_, err = g.apiPost("drafts", []byte(`{}`))
		} else {
			_, err = g.apiGet("messages")
		}
		if err == nil || !strings.Contains(err.Error(), "gmail API 403:") || !strings.Contains(err.Error(), "Insufficient permission for this operation.") {
			t.Errorf("post=%v provider reason lost: %v", post, err)
		}
	}
}

func TestProviderErrorExcerptsRedactCredentials(t *testing.T) {
	for _, oauth := range []bool{false, true} {
		t.Run(fmt.Sprintf("oauth%v", oauth), func(t *testing.T) {
			for _, post := range []bool{false, true} {
				old := http.DefaultClient.Transport
				secrets := []string{"current-access-token", "saved-access-token", "saved-refresh-token", "client-secret-value", "returned-access-token", "returned-refresh-token"}
				detail := "permission denied " + strings.Join(secrets, " ")
				body, _ := json.Marshal(map[string]any{"error": "invalid_grant", "error_description": detail, "access_token": secrets[4], "refresh_token": secrets[5]})
				http.DefaultClient.Transport = safetyTransport(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(string(body))), Header: http.Header{}}, nil
				})
				g := &GmailConnector{accessToken: secrets[0], expiresAt: time.Now().Add(time.Hour), token: GmailToken{Token: secrets[1], RefreshToken: secrets[2], ClientSecret: secrets[3], TokenURI: "https://oauth.example/token"}}
				var err error
				if oauth {
					if post {
						err = g.ExchangeCode("dummy-code", 8080)
					} else {
						err = g.refreshAccessToken()
					}
				} else if post {
					_, err = g.apiPost("drafts", []byte(`{}`))
				} else {
					_, err = g.apiGet("messages")
				}
				http.DefaultClient.Transport = old
				if err == nil || !strings.Contains(err.Error(), "permission denied") {
					t.Errorf("provider error missing: %v", err)
					continue
				}
				for _, secret := range secrets {
					if strings.Contains(err.Error(), secret) {
						t.Errorf("credential exposed by oauth=%v post=%v", oauth, post)
					}
				}
			}
		})
	}
}

func TestGmailProviderErrorExcerptIsBounded(t *testing.T) {
	gmailSafetyClient(t, 500, "provider failure "+strings.Repeat("x", 1024))
	g := &GmailConnector{accessToken: "dummy-token", expiresAt: time.Now().Add(time.Hour)}
	for _, post := range []bool{false, true} {
		var err error
		limit := 200
		if post {
			limit = 300
			_, err = g.apiPost("drafts", []byte(`{}`))
		} else {
			_, err = g.apiGet("messages")
		}
		if err == nil || !strings.Contains(err.Error(), "provider failure") {
			t.Errorf("post=%v provider reason lost: %v", post, err)
			continue
		}
		if len(err.Error()) > len("gmail API 500: ")+limit {
			t.Errorf("post=%v unbounded error length %d", post, len(err.Error()))
		}
	}
}
