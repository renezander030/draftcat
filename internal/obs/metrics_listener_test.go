package obs

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPrometheusReturnsBindError(t *testing.T) {
	occupied, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	closer, err := ServePrometheus(occupied.Addr().String(), "/metrics")
	if closer != nil {
		defer closer.Close()
	}
	if err == nil {
		t.Fatal("an occupied metrics port must return a startup error")
	}
	if closer != nil {
		t.Fatal("a failed startup must not return a running exporter")
	}
}

func TestPrometheusRejectsInvalidAddress(t *testing.T) {
	closer, err := ServePrometheus("127.0.0.1:invalid-port", "/metrics")
	if closer != nil {
		defer closer.Close()
	}
	if err == nil {
		t.Fatal("an invalid metrics address must return a startup error")
	}
}

func TestPrometheusServesAndClosesListener(t *testing.T) {
	closer, err := ServePrometheus("127.0.0.1:0", "/telemetry")
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	addr := closer.(prometheusCloser).listener.Addr().String()
	client := &http.Client{Timeout: time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+"/telemetry", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("metrics response: status=%d type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	if conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(t.Context(), "tcp", addr); err == nil {
		conn.Close()
		t.Fatal("closed exporter still accepts connections")
	}
}

func TestPrometheusCanCloseImmediately(t *testing.T) {
	for range 50 {
		closer, err := ServePrometheus("127.0.0.1:0", "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		addr := closer.(prometheusCloser).listener.Addr().String()
		if err := closer.Close(); err != nil {
			t.Fatal(err)
		}
		rebound, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
		if err != nil {
			t.Fatalf("Close must release the listener even before serving starts: %v", err)
		}
		rebound.Close()
	}
}
