package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
)

// IdentityPrefix separates identity proofs from every other use of the
// auth token secret. The JWTs this server accepts are HMAC-SHA256 with the
// same secret over "<base64url header>.<base64url payload>": the prefix
// contains ':' and the nonce is hex only, so no identity proof can ever be
// a valid JWT signature.
const IdentityPrefix = "agent-identity-v1:"

// 128 to 512 bits of caller randomness.
var identityNonceFormat = regexp.MustCompile(`\A[0-9a-f]{32,128}\z`)

type identityResponse struct {
	MAC string `json:"mac"`
}

// Identity lets a caller check that this agent holds a given auth token
// secret without sending any credential: the caller sends a random nonce
// and compares the answer with IdentityMAC(secret, nonce). Nothing in the
// request or the answer can be replayed to authorize anything.
func (s *Server) Identity(w http.ResponseWriter, r *http.Request) {
	nonce := r.URL.Query().Get("nonce")

	if len(s.Config.JWTSecret) == 0 || !identityNonceFormat.MatchString(nonce) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	_ = json.NewEncoder(w).Encode(identityResponse{MAC: IdentityMAC(s.Config.JWTSecret, nonce)})
}

// IdentityMAC is hex(HMAC-SHA256(secret, IdentityPrefix + nonce)).
func IdentityMAC(secret []byte, nonce string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(IdentityPrefix + nonce))

	return hex.EncodeToString(mac.Sum(nil))
}
