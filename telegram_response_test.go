package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type tgReplyTransport func(*http.Request) (*http.Response, error)

func (f tgReplyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type tgBrokenBody struct{ sent bool }

func (r *tgBrokenBody) Read(p []byte) (int, error) {
	if r.sent {
		return 0, errors.New("broken reply")
	}
	r.sent = true
	return copy(p, `{"ok":true,"result":[{"update_id":30}]}`), nil
}
func (*tgBrokenBody) Close() error { return nil }

func TestTelegramRejectsInvalidResponses(t *testing.T) {
	old := tgClient
	defer func() { tgClient = old }()
	for _, tc := range []struct {
		name, body string
		status     int
		broken     bool
	}{
		{"api rejection", `{"ok":false,"description":"unauthorized","result":[{"update_id":30}]}`, 200, false},
		{"invalid json", `{"ok":true,"result":[{"update_id":30}]} junk`, 200, false},
		{"http failure", `{"ok":true,"result":[{"update_id":30}]}`, 500, false},
		{"oversize", `{"ok":true,"result":[]}` + strings.Repeat(" ", 4<<20), 200, false},
		{"read failure", "", 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tgClient = &http.Client{Transport: tgReplyTransport(func(*http.Request) (*http.Response, error) {
				var body io.ReadCloser = io.NopCloser(strings.NewReader(tc.body))
				if tc.broken {
					body = &tgBrokenBody{}
				}
				return &http.Response{StatusCode: tc.status, Body: body, Header: http.Header{}}, nil
			})}
			for _, poll := range []bool{false, true} {
				b := &TGBot{token: "dummy", offset: 7}
				var err error
				if poll {
					_, err = b.getUpdates()
				} else {
					_, err = b.apiCall("sendMessage", nil)
				}
				if err == nil {
					t.Errorf("poll=%v accepted invalid reply", poll)
				}
				if b.offset != 7 {
					t.Errorf("cursor advanced on error to %d", b.offset)
				}
			}
		})
	}
}
