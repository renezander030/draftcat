package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A prompt Telegram refuses with 429 and retry_after is sent again after that
// wait instead of failing the approval.
func TestTelegramHonoursRetryAfter(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 3","parameters":{"retry_after":3}}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":77}}`)
	}))
	defer srv.Close()
	prevBase, prevSleep := telegramAPIBase, tgSleep
	telegramAPIBase = srv.URL
	var slept time.Duration
	tgSleep = func(d time.Duration) { slept += d }
	defer func() { telegramAPIBase, tgSleep = prevBase, prevSleep }()

	bot := &TGBot{token: "t", chatID: 1}
	id, err := bot.sendWithButtons("draft", approvalButtons())
	if err != nil || id != 77 {
		t.Fatalf("the prompt is sent after the wait: id=%d err=%v", id, err)
	}
	if slept != 3*time.Second || atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("waited %s over %d calls, want 3s over 2", slept, calls)
	}
}

// A wait longer than the bound is not waited out: the call fails as before.
func TestTelegramRetryAfterIsBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 600","parameters":{"retry_after":600}}`)
	}))
	defer srv.Close()
	prevBase, prevSleep := telegramAPIBase, tgSleep
	telegramAPIBase = srv.URL
	tgSleep = func(time.Duration) { t.Fatal("must not wait 600s") }
	defer func() { telegramAPIBase, tgSleep = prevBase, prevSleep }()
	if _, err := (&TGBot{token: "t", chatID: 1}).sendWithButtons("draft", nil); err == nil {
		t.Fatal("a long flood wait fails the send")
	}
}

// shortDuration names a button's duration the way an operator writes it.
func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{time.Hour: "1h", 90 * time.Minute: "1h30m", 30 * time.Minute: "30m",
		2 * time.Hour: "2h", 45 * time.Second: "45s", time.Hour + 30*time.Second: "1h0m30s"} {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%s) = %q, want %q", d, got, want)
		}
	}
}
