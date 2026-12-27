package dograh

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTriggerRequiresRunConfirmation(t *testing.T) {
	for _, body := range []string{`{}`, `{"workflow_run_id":0}`, `{"workflow_run_id":-1}`, `{"workflow_run_id":1.5}`, `{"workflow_run_id":1e3}`, `{"workflow_run_id":" "}`, `{"workflow_run_id":[]}`, `{"workflow_run_id":null}`, `{"workflow_run_id":""}`, `{"workflow_run_id":{}}`, `{"workflow_run_id":true}`, `{"workflow_run_id":"partial"} junk`} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
			defer srv.Close()
			id, err := DograhTriggerRun(Config{StagingURL: srv.URL}, nil, map[string]interface{}{"workflow_uuid": "test"})
			if err == nil || id != "" {
				t.Fatalf("unconfirmed run accepted: id=%q err=%v", id, err)
			}
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"workflow_run_id":9007199254740993}`) }))
	defer srv.Close()
	id, err := DograhTriggerRun(Config{StagingURL: srv.URL}, nil, map[string]interface{}{"workflow_uuid": "test"})
	if err != nil || id != "9007199254740993" {
		t.Fatalf("exact run id lost: %q %v", id, err)
	}
}
