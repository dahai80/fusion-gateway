package middleware

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"log/slog"
	"net/http"
)

const trustedReplayHeader = "X-Fusion-Replay-Proof"

var replayProofKey = newReplayProofKey()

func newReplayProofKey() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("generate replay proof key: " + err.Error())
	}
	return key
}

func TestReplayProofHeader() string {
	return trustedReplayHeader
}

func replayProof(request *http.Request) string {
	mac := hmac.New(sha256.New, replayProofKey)
	_, _ = mac.Write([]byte(request.Header.Get("X-Request-ID") + "\x00" +
		request.Header.Get("X-Fusion-Replay-Original-Request-ID") + "\x00" +
		request.Header.Get("X-Fusion-Replay-ID")))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func MarkServerReplay(request *http.Request) {
	request.Header.Set(trustedReplayHeader, replayProof(request))
	slog.Debug("server replay proof attached", "request_id", request.Header.Get("X-Request-ID"))
}

func hasTrustedReplayProof(request *http.Request) bool {
	provided, err := base64.RawURLEncoding.DecodeString(request.Header.Get(trustedReplayHeader))
	if err != nil {
		return false
	}
	expected, err := base64.RawURLEncoding.DecodeString(replayProof(request))
	return err == nil && hmac.Equal(provided, expected)
}
