package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestTelegramRetryAfterOverflow(t *testing.T) {
	oldClient, oldSleep := tgClient, tgSleep
	defer func() { tgClient, tgSleep = oldClient, oldSleep }()
	calls := 0
	var waits []time.Duration
	tgSleep = func(d time.Duration) { waits = append(waits, d) }
	tgClient = &http.Client{Transport: tgReplyTransport(func(*http.Request) (*http.Response, error) {
		calls++
		body := `{"ok":true,"result":true}`
		if calls == 1 {
			b, _ := json.Marshal(map[string]any{"ok": false, "error_code": 429, "parameters": map[string]any{"retry_after": 18446744075}})
			body = string(b)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})}
	_, err := (&TGBot{token: "dummy"}).apiCall("sendMessage", nil)
	if err == nil || calls != 1 || len(waits) != 0 {
		t.Fatalf("oversized retry must fail without sleep: err=%v calls=%d waits=%v", err, calls, waits)
	}
}
