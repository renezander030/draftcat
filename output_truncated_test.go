package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// truncatedReply is a paid reply the provider stopped at max_tokens: its JSON
// is cut off mid-object.
const truncatedReply = `{"choices":[{"message":{"content":"{\"score\": 4, \"reason\": \"strong ma"},"finish_reason":"length"}],` +
	`"usage":{"prompt_tokens":10,"completion_tokens":5},"model":"x"}`

// The decoder keeps the finish reason and reports a token-limit stop as a
// truncation error, with the usage the provider reported.
func TestCallLLMReportsATruncatedReply(t *testing.T) {
	for _, reason := range []string{"length", "max_tokens"} {
		t.Run(reason, func(t *testing.T) {
			body := strings.Replace(truncatedReply, `"length"`, `"`+reason+`"`, 1)
			s := &llmServer{steps: []func(http.ResponseWriter){ok(body)}}
			srv := httptest.NewServer(http.HandlerFunc(s.handler))
			defer srv.Close()
			resp, err := callLLM(context.Background(), llmCfg(srv.URL, "openai"), "drafter", "p")
			if !errors.Is(err, errOutputTruncated) {
				t.Fatalf("err = %v, want a truncation error", err)
			}
			if resp == nil || resp.FinishReason != reason || resp.InputTokens != 10 || resp.OutputTokens != 5 {
				t.Fatalf("the paid usage and finish reason come back with the error: %+v", resp)
			}
			if s.hitCount() != 1 {
				t.Fatalf("provider requests = %d, want 1", s.hitCount())
			}
		})
	}
}

// A complete reply keeps its finish reason and no error.
func TestCallLLMKeepsTheFinishReason(t *testing.T) {
	body := `{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1},"model":"x"}`
	s := &llmServer{steps: []func(http.ResponseWriter){ok(body)}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()
	resp, err := callLLM(context.Background(), llmCfg(srv.URL, "openai"), "drafter", "p")
	if err != nil || resp.FinishReason != "stop" || resp.Text != "hi" {
		t.Fatalf("resp = %+v, err = %v", resp, err)
	}
}

// A step whose reply is cut off at the token limit fails at once: the partial
// JSON is neither parsed nor asked for again under output_retries, and the
// one paid call is settled in the ledger.
func TestAIStepStopsOnATruncatedReply(t *testing.T) {
	st := useReliabilityStore(t)
	s := &llmServer{steps: []func(http.ResponseWriter){
		ok(truncatedReply),
		completionWith(`{"score": 4}`),
	}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()
	cfg, p := scorePipeline(srv.URL)
	b := &BudgetTracker{dayStart: time.Now()}
	if err := b.attachStore(st); err != nil {
		t.Fatal(err)
	}
	err := runPipeline(cfg, p, b, nil, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "cut off at the token limit") {
		t.Fatalf("the step fails with a truncation error: %v", err)
	}
	if s.hitCount() != 1 {
		t.Fatalf("provider requests = %d, want 1 (no output retry)", s.hitCount())
	}
	day, derr := st.BudgetDay(context.Background(), time.Now())
	if derr != nil || day.Tokens != 15 || day.Unsettled != 0 {
		t.Fatalf("the truncated call is settled: %+v %v", day, derr)
	}
}
