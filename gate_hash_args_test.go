package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGateHashArgsMatchesRuntimeOffline(t *testing.T) {
	for _, body := range []string{`{}`, `{"z":true,"a":{"text":"<&","n":9007199254740993}}`, `{"a":1e3}`} {
		t.Run(body, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "args.json")
			if err := os.WriteFile(file, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			var args map[string]interface{}
			if err := decodeStrictJSON([]byte(body), &args); err != nil {
				t.Fatal(err)
			}
			var out, errOut bytes.Buffer
			if code := gateCmd([]string{"hash-args", file, "--config", "missing-config.yaml"}, &out, &errOut); code != 0 {
				t.Fatalf("offline hash failed: code=%d error=%s", code, &errOut)
			}
			if got := strings.TrimSpace(out.String()); got != hashToolArgs(args) {
				t.Fatalf("hash=%q want=%q", got, hashToolArgs(args))
			}
		})
	}
}

func TestGateHashArgsRejectsAmbiguousInput(t *testing.T) {
	for _, body := range []string{`null`, `[]`, `{"a":1,"a":2}`, `{"a":1} {}`, `{"a":`} {
		file := filepath.Join(t.TempDir(), "args.json")
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		if code := gateCmd([]string{"hash-args", file}, &out, &errOut); code != 2 || out.Len() != 0 {
			t.Fatalf("input=%q code=%d out=%q err=%s", body, code, &out, &errOut)
		}
	}
}
