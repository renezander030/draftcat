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
	for _, body := range []string{`null`, `[]`, `{"a":1,"a":2}`, `{"a":1} {}`, `{"a":`, `{"a":"` + strings.Repeat("x", 1<<20) + `"}`} {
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

func TestGateHashArgsReadsStdin(t *testing.T) {
	file := filepath.Join(t.TempDir(), "stdin.json")
	if err := os.WriteFile(file, []byte(`{"a":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; _ = f.Close() })
	var out, errOut bytes.Buffer
	if code := gateCmd([]string{"hash-args", "-"}, &out, &errOut); code != 0 {
		t.Fatalf("stdin hash failed: code=%d error=%s", code, &errOut)
	}
	var args map[string]interface{}
	if err := decodeStrictJSON([]byte(`{"a":1}`), &args); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != hashToolArgs(args) {
		t.Fatalf("stdin digest: %s", &out)
	}
}

// Every gate subcommand the dispatcher accepts is listed in the usage
// synopsis, so `draftcat gate` with no arguments shows how to call each one.
func TestGateUsageListsEverySubcommand(t *testing.T) {
	for _, sub := range []string{
		"check", "test", "hash-definition", "hash-args", "diff-definition",
		"verify-grant", "freeze", "unfreeze", "status", "hook", "install", "shadow",
	} {
		if !strings.Contains(gateUsage, "  draftcat gate "+sub+" ") {
			t.Errorf("gate usage synopsis does not list %q", sub)
		}
	}
}
