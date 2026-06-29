package notify

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// signedRequest builds an interaction request signed the way Discord signs it:
// Ed25519 over (timestamp + body).
func signedRequest(t *testing.T, priv ed25519.PrivateKey, ts, body string) *http.Request {
	t.Helper()
	sig := ed25519.Sign(priv, append([]byte(ts), []byte(body)...))
	req := httptest.NewRequest("POST", "/discord/interactions", strings.NewReader(body))
	req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
	req.Header.Set("X-Signature-Timestamp", ts)
	return req
}

func decodeInteraction(t *testing.T, body []byte) (int, string) {
	t.Helper()
	var resp struct {
		Type int `json:"type"`
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode response %q: %v", body, err)
	}
	return resp.Type, resp.Data.Content
}

func TestInteractionsRerunCommand(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	var got string
	in, err := NewInteractions(hex.EncodeToString(pub), func(id string) error { got = id; return nil })
	if err != nil {
		t.Fatal(err)
	}

	body := `{"type":2,"data":{"name":"rerun","options":[{"name":"session","value":"abc123"}]}}`
	w := httptest.NewRecorder()
	in.ServeHTTP(w, signedRequest(t, priv, "1700000000", body))

	if w.Code != http.StatusOK {
		t.Fatalf("code = %d", w.Code)
	}
	if got != "abc123" {
		t.Fatalf("rerun called with %q, want abc123", got)
	}
	typ, content := decodeInteraction(t, w.Body.Bytes())
	if typ != responseMessage || !strings.Contains(content, "abc123") {
		t.Fatalf("response = %s", w.Body.String())
	}
}

func TestInteractionsRerunReportsError(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	in, _ := NewInteractions(hex.EncodeToString(pub), func(string) error {
		return errTest
	})
	body := `{"type":2,"data":{"name":"rerun","options":[{"name":"session","value":"x"}]}}`
	w := httptest.NewRecorder()
	in.ServeHTTP(w, signedRequest(t, priv, "1", body))
	if _, content := decodeInteraction(t, w.Body.Bytes()); !strings.Contains(content, "boom") {
		t.Fatalf("expected failure surfaced, got %q", content)
	}
}

func TestInteractionsPing(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	in, _ := NewInteractions(hex.EncodeToString(pub), func(string) error { return nil })
	w := httptest.NewRecorder()
	in.ServeHTTP(w, signedRequest(t, priv, "1", `{"type":1}`))
	if typ, _ := decodeInteraction(t, w.Body.Bytes()); typ != responsePong {
		t.Fatalf("ping response type = %d, want %d", typ, responsePong)
	}
}

func TestInteractionsRejectsBadSignature(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	_, otherPriv, _ := ed25519.GenerateKey(nil)
	in, _ := NewInteractions(hex.EncodeToString(pub), func(string) error {
		t.Fatal("rerun must not run on an unverified request")
		return nil
	})
	w := httptest.NewRecorder()
	in.ServeHTTP(w, signedRequest(t, otherPriv, "1", `{"type":1}`)) // wrong key
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401", w.Code)
	}
}

func TestNewInteractionsRejectsBadKey(t *testing.T) {
	if _, err := NewInteractions("not-hex", func(string) error { return nil }); err == nil {
		t.Fatal("expected error for non-hex key")
	}
	if _, err := NewInteractions("abcd", func(string) error { return nil }); err == nil {
		t.Fatal("expected error for wrong-length key")
	}
}

var errTest = testErr("boom")

type testErr string

func (e testErr) Error() string { return string(e) }
