package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	statestore "github.com/renezander030/draftcat/internal/state"
)

// The inbound webhook STARTS a pipeline, so an attacker who can replay or
// tamper with a request can make draftcat act. A bearer token alone proves only
// that the caller once saw the token; these tests pin the body-and-time binding
// that closes that.

// newTempStateStore opens an isolated SQLite store for tests that keep one
// store handle. Short runs avoid filesystem syncs; full runs also exercise WAL.
// Tests that reopen the database or inspect its files use an explicit path.
func newTempStateStore(t *testing.T) *statestore.StateStore {
	t.Helper()
	path := ":memory:"
	if !testing.Short() {
		path = filepath.Join(t.TempDir(), "state.db")
	}
	s, err := statestore.OpenStateStore(path)
	if err != nil {
		t.Fatalf("open temp state store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func signBody(secret []byte, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
}

func TestVerifyWebhookSignature_ValidSignaturePasses(t *testing.T) {
	secret := []byte("s3cret")
	body := []byte(`{"lead":"acme"}`)
	now := time.Now()

	err := verifyWebhookSignature(signBody(secret, now.Unix(), body), body, secret, 300, now)
	if err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
}

// The whole point of signing the body: a swapped payload must not verify.
func TestVerifyWebhookSignature_TamperedBodyFails(t *testing.T) {
	secret := []byte("s3cret")
	now := time.Now()
	header := signBody(secret, now.Unix(), []byte(`{"amount":10}`))

	err := verifyWebhookSignature(header, []byte(`{"amount":100000}`), secret, 300, now)
	if err == nil {
		t.Fatal("a body swapped after signing must fail verification")
	}
}

func TestVerifyWebhookSignature_WrongSecretFails(t *testing.T) {
	now := time.Now()
	body := []byte("x")
	header := signBody([]byte("attacker-guess"), now.Unix(), body)

	if err := verifyWebhookSignature(header, body, []byte("real-secret"), 300, now); err == nil {
		t.Fatal("signature made with the wrong secret must fail")
	}
}

// Bounding the clock skew is what stops an old captured request being re-fired
// indefinitely.
func TestVerifyWebhookSignature_StaleTimestampFails(t *testing.T) {
	secret := []byte("s3cret")
	body := []byte("x")
	now := time.Now()
	old := now.Add(-30 * time.Minute).Unix()

	err := verifyWebhookSignature(signBody(secret, old, body), body, secret, 300, now)
	if err == nil {
		t.Fatal("a 30-minute-old signature must fail a 5-minute window")
	}
	if !strings.Contains(err.Error(), "window") {
		t.Errorf("error %q should explain the skew window", err)
	}
}

// A clock ahead of ours is equally suspect — the window is two-sided.
func TestVerifyWebhookSignature_FutureTimestampFails(t *testing.T) {
	secret := []byte("s3cret")
	body := []byte("x")
	now := time.Now()
	future := now.Add(30 * time.Minute).Unix()

	if err := verifyWebhookSignature(signBody(secret, future, body), body, secret, 300, now); err == nil {
		t.Fatal("a far-future signature must fail the skew window")
	}
}

func TestVerifyWebhookSignature_MissingHeaderFails(t *testing.T) {
	if err := verifyWebhookSignature("", []byte("x"), []byte("s"), 300, time.Now()); err == nil {
		t.Fatal("absent signature header must fail when a signature is demanded")
	}
}

func TestVerifyWebhookSignature_MalformedHeaderFails(t *testing.T) {
	now := time.Now()
	for _, h := range []string{
		"garbage",
		"t=123",               // no v1
		"v1=abc",              // no t
		"t=notanumber,v1=abc", // unparseable timestamp
		fmt.Sprintf("t=%d", now.Unix()),
	} {
		if err := verifyWebhookSignature(h, []byte("x"), []byte("s"), 300, now); err == nil {
			t.Errorf("malformed header %q must fail", h)
		}
	}
}

// A signature is spent once. Within the skew window a valid signature would
// otherwise stay replayable, so the second presentation must be refused.
// (Uses the package-level state store, which the handler also consults.)
func TestVerifyWebhookSignature_ReplayIsRejected(t *testing.T) {
	prev := state
	state = newTempStateStore(t)
	t.Cleanup(func() { state = prev })

	secret := []byte("s3cret")
	body := []byte(`{"a":1}`)
	now := time.Now()
	header := signBody(secret, now.Unix(), body)

	if err := verifyWebhookSignature(header, body, secret, 300, now); err != nil {
		t.Fatalf("first use of a valid signature must pass: %v", err)
	}
	err := verifyWebhookSignature(header, body, secret, 300, now)
	if err == nil {
		t.Fatal("replaying the same signature must be rejected")
	}
	if !strings.Contains(err.Error(), "replay") {
		t.Errorf("error %q should name the replay", err)
	}
}

// Without a state store the signature still authenticates — we just cannot
// promise single-use. Verify that path does not error.
func TestVerifyWebhookSignature_NoStateStoreStillVerifies(t *testing.T) {
	prev := state
	state = nil
	t.Cleanup(func() { state = prev })

	secret := []byte("s3cret")
	body := []byte("x")
	now := time.Now()

	if err := verifyWebhookSignature(signBody(secret, now.Unix(), body), body, secret, 300, now); err != nil {
		t.Fatalf("signature check must work without a state store: %v", err)
	}
}

func TestBearerMatches(t *testing.T) {
	secret := []byte("s3cret")
	for header, want := range map[string]bool{
		"Bearer s3cret":  true,
		"Bearer s3cret ": false,
		"bearer s3cret":  false,
		"s3cret":         false,
		"Bearer ":        false,
		"":               false,
	} {
		if got := bearerMatches(header, secret); got != want {
			t.Errorf("bearerMatches(%q) = %v, want %v", header, got, want)
		}
	}
}

// The hook's signer and the gate's verifier are the two sides of one format:
// what the hook sends, the gate accepts, and the signer agrees with the
// independent construction above.
func TestSignHookBodyRoundTrips(t *testing.T) {
	key, body, now := []byte("tok"), []byte(`{"tool":"x"}`), time.Unix(1_800_000_000, 0)
	h := signHookBody(key, now.Unix(), body)
	if h != signBody(key, now.Unix(), body) {
		t.Fatalf("signer drifted from the documented construction: %s", h)
	}
	if _, err := authenticateWebhookSignature(h, body, key, 300, now); err != nil {
		t.Fatalf("verifier rejects the hook's signature: %v", err)
	}
}
