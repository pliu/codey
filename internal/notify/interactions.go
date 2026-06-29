package notify

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
)

// Discord interaction and response type tags (from the Discord API).
const (
	interactionPing    = 1 // PING (endpoint verification handshake)
	interactionCommand = 2 // APPLICATION_COMMAND (a slash command)

	responsePong    = 1 // PONG (reply to a PING)
	responseMessage = 4 // CHANNEL_MESSAGE_WITH_SOURCE

	ephemeralFlag = 1 << 6 // message flag: only the invoking user sees it
)

// Interactions is the inbound counterpart to the outbound Discord webhook: an
// HTTP handler for Discord's Interactions endpoint that lets a slash command
// act on codey. It currently handles "/rerun session:<id>", wired to the
// manager's Rerun. Unlike the outbound webhook (a channel webhook URL), this
// requires a Discord *application* whose Interactions Endpoint URL points at
// POST /discord/interactions and whose public key is supplied here so requests
// can be verified.
type Interactions struct {
	publicKey ed25519.PublicKey
	rerun     func(sessionID string) error
}

var _ http.Handler = (*Interactions)(nil)

// NewInteractions builds the handler from the application's hex-encoded Ed25519
// public key (Discord Developer Portal → your app → General Information →
// Public Key) and a callback invoked with the session id from a /rerun command.
func NewInteractions(publicKeyHex string, rerun func(sessionID string) error) (*Interactions, error) {
	key, err := hex.DecodeString(strings.TrimSpace(publicKeyHex))
	if err != nil {
		return nil, fmt.Errorf("discord public key: %w", err)
	}
	if len(key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("discord public key: want %d bytes, got %d", ed25519.PublicKeySize, len(key))
	}
	return &Interactions{publicKey: ed25519.PublicKey(key), rerun: rerun}, nil
}

func (in *Interactions) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body", http.StatusBadRequest)
		return
	}
	// Discord signs (timestamp + body) with the application's key; reject
	// anything that doesn't verify (Discord requires this, and rejects an
	// endpoint that doesn't enforce it).
	if !in.verify(r.Header.Get("X-Signature-Ed25519"), r.Header.Get("X-Signature-Timestamp"), body) {
		http.Error(w, "invalid request signature", http.StatusUnauthorized)
		return
	}

	var i struct {
		Type int `json:"type"`
		Data struct {
			Name    string `json:"name"`
			Options []struct {
				Name  string          `json:"name"`
				Value json.RawMessage `json:"value"`
			} `json:"options"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &i); err != nil {
		http.Error(w, "invalid interaction", http.StatusBadRequest)
		return
	}

	switch i.Type {
	case interactionPing:
		writeInteraction(w, responsePong, "")
	case interactionCommand:
		id := ""
		for _, o := range i.Data.Options {
			if o.Name == "session" {
				_ = json.Unmarshal(o.Value, &id)
			}
		}
		writeInteraction(w, responseMessage, in.command(i.Data.Name, strings.TrimSpace(id)))
	default:
		writeInteraction(w, responseMessage, "Unsupported interaction.")
	}
}

// command runs a slash command and returns the message to show the user.
func (in *Interactions) command(name, sessionID string) string {
	if name != "rerun" {
		return "Unknown command."
	}
	if sessionID == "" {
		return "Usage: `/rerun session:<session-id>`"
	}
	if err := in.rerun(sessionID); err != nil {
		return "Rerun failed: " + err.Error()
	}
	return "Rerunning session `" + sessionID + "`."
}

func (in *Interactions) verify(sigHex, timestamp string, body []byte) bool {
	if sigHex == "" || timestamp == "" {
		return false
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(in.publicKey, append([]byte(timestamp), body...), sig)
}

func writeInteraction(w http.ResponseWriter, typ int, content string) {
	resp := map[string]any{"type": typ}
	if content != "" {
		resp["data"] = map[string]any{"content": content, "flags": ephemeralFlag}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("notify: discord interaction response: %v", err)
	}
}
