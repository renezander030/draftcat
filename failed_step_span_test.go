package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/renezander030/draftcat/internal/obs"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// An ai step that fails after its output retries reports the model, tokens and
// cost of every attempt on its error span, as a successful step does.
func TestFailedAIStepSpanKeepsItsUsage(t *testing.T) {
	useReliabilityStore(t)
	var buf lockedBuffer
	obs.Enable(&buf)
	t.Cleanup(func() { obs.Enable(io.Discard) })
	s := &llmServer{steps: []func(http.ResponseWriter){
		completionWith(`{"score": "five"}`),
		completionWith(`{"score": "six"}`),
	}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	defer srv.Close()
	cfg, p := scorePipeline(srv.URL)
	if err := runPipeline(cfg, p, &BudgetTracker{dayStart: time.Now()}, nil, nil, nil); err == nil {
		t.Fatal("both replies are invalid, so the step fails")
	}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]interface{}
		if json.Unmarshal([]byte(line), &rec) != nil || rec["span"] != "step" || rec["name"] != "classify" {
			continue
		}
		if rec["status"] != "error" || rec["model"] != "x" || rec["tokens"] != float64(30) || rec["cost_usd"] == nil {
			t.Fatalf("the error span carries the attempts' usage: %v", rec)
		}
		return
	}
	t.Fatalf("no step span for classify in %q", buf.String())
}
