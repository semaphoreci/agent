package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const identityTestNonce = "0123456789abcdef0123456789abcdef"

func getIdentity(t *testing.T, s *Server, query string, headers map[string]string) (int, string) {
	req, err := http.NewRequest("GET", "/identity"+query, nil)
	require.NoError(t, err)

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	rr := httptest.NewRecorder()
	s.router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		return rr.Code, ""
	}

	body := identityResponse{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))

	return rr.Code, body.MAC
}

func expectedMAC(secret, nonce string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("agent-identity-v1:" + nonce))

	return hex.EncodeToString(m.Sum(nil))
}

func Test__Identity__AnswersWithTheSecretsMAC(t *testing.T) {
	s := NewServer(ServerConfig{JWTSecret: []byte("secret-a")})

	code, mac := getIdentity(t, s, "?nonce="+identityTestNonce, nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, expectedMAC("secret-a", identityTestNonce), mac)
	assert.Equal(t, IdentityMAC([]byte("secret-a"), identityTestNonce), mac)

	// No credential needed: the answer proves possession, nothing more.
	code, _ = getIdentity(t, s, "?nonce="+identityTestNonce, map[string]string{"Authorization": "Bearer garbage"})
	assert.Equal(t, http.StatusOK, code)
}

func Test__Identity__DifferentSecretOrNonce__DifferentMAC(t *testing.T) {
	a := NewServer(ServerConfig{JWTSecret: []byte("secret-a")})
	b := NewServer(ServerConfig{JWTSecret: []byte("secret-b")})

	_, macA := getIdentity(t, a, "?nonce="+identityTestNonce, nil)
	_, macB := getIdentity(t, b, "?nonce="+identityTestNonce, nil)
	assert.NotEqual(t, macA, macB)

	other := strings.Repeat("f", 32)
	_, macA2 := getIdentity(t, a, "?nonce="+other, nil)
	assert.NotEqual(t, macA, macA2)
}

func Test__Identity__BadNonce__400(t *testing.T) {
	s := NewServer(ServerConfig{JWTSecret: []byte("secret-a")})

	for _, query := range []string{
		"",
		"?nonce=",
		"?nonce=abc",
		"?nonce=" + strings.Repeat("a", 31),
		"?nonce=" + strings.Repeat("a", 129),
		"?nonce=" + strings.ToUpper(identityTestNonce),
		"?nonce=" + strings.Repeat("g", 32),
		"?nonce=eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30",
		"?nonce=" + identityTestNonce + "%0A",
	} {
		code, _ := getIdentity(t, s, query, nil)
		assert.Equal(t, http.StatusBadRequest, code, query)
	}
}

func Test__Identity__NoSecretConfigured__400(t *testing.T) {
	s := NewServer(ServerConfig{})

	code, _ := getIdentity(t, s, "?nonce="+identityTestNonce, nil)
	assert.Equal(t, http.StatusBadRequest, code)
}

func Test__Identity__OnlyGET(t *testing.T) {
	s := NewServer(ServerConfig{JWTSecret: []byte("secret-a")})

	req, _ := http.NewRequest("POST", "/identity?nonce="+identityTestNonce, nil)
	rr := httptest.NewRecorder()
	s.router.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
}

// The answer can never be used as a JWT signature: a JWT signing input is
// base64url.base64url, and the MAC input always starts with the prefix.
func Test__Identity__CannotMintAJWT(t *testing.T) {
	secret := "secret-a"
	s := NewServer(ServerConfig{JWTSecret: []byte(secret)})

	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{}`))

	// Whatever hex nonce is chosen, the MAC is over "agent-identity-v1:<hex>".
	_, mac := getIdentity(t, s, "?nonce="+identityTestNonce, nil)
	raw, err := hex.DecodeString(mac)
	require.NoError(t, err)

	forged := header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(raw)

	_, err = jwt.Parse(forged, func(*jwt.Token) (interface{}, error) { return []byte(secret), nil })
	assert.Error(t, err)

	// And the JWT-protected routes still need a real token.
	req, _ := http.NewRequest("GET", "/status", nil)
	req.Header.Set("Authorization", "Bearer "+forged)
	rr := httptest.NewRecorder()
	s.router.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusUnauthorized, rr.Code)
}
