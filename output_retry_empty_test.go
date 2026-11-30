package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A provider reply that carries usage but no choices is an invalid reply like
// any other: the step asks again under output_retries, and both calls are paid
// for in the ledger.
func TestAIStepRetriesAReplyWithNoChoices(t *testing.T) {
	st := useReliabilityStore(t)
	s := &llmServer{steps: []func(http.ResponseWriter){
		ok(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":0},"model":"x"}`),
		completionWith(`{"score": 4}`),
	}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()
	cfg, p := scorePipeline(srv.URL)
	b := &BudgetTracker{dayStart: time.Now()}
	if err := b.attachStore(st); err != nil {
		t.Fatal(err)
	}
	if err := runPipeline(cfg, p, b, nil, nil, nil); err != nil {
		t.Fatalf("run failed although the second reply is valid: %v", err)
	}
	if s.hitCount() != 2 {
		t.Fatalf("provider requests = %d, want 2", s.hitCount())
	}
	if retry := promptOf(t, s.bodies[1]); !strings.Contains(retry, "no reply") {
		t.Fatalf("the retry says the previous reply was empty: %q", retry)
	}
	day, err := st.BudgetDay(context.Background(), time.Now())
	if err != nil || day.Tokens != 25 || day.Unsettled != 0 {
		t.Fatalf("both calls are settled: %+v %v", day, err)
	}
}

// With output_retries: 0 the empty reply still fails the step at once.
func TestAIStepNoChoicesWithoutRetriesFails(t *testing.T) {
	useReliabilityStore(t)
	s := &llmServer{steps: []func(http.ResponseWriter){
		ok(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":0},"model":"x"}`),
	}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()
	cfg, p := scorePipeline(srv.URL)
	zero := 0
	p.Steps[0].OutputRetries = &zero
	if err := runPipeline(cfg, p, &BudgetTracker{dayStart: time.Now()}, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "no choices") {
		t.Fatalf("the step fails on the empty reply: %v", err)
	}
}
