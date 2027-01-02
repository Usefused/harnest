// Package security tests AuthenticationError masking and RS256/PS256/ES256/EdDSA/HS256 JWKS JWT verification.
package security

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

// TestAuthenticationErrorMasking verifies Error() never leaks Cause and Unwrap() preserves errors.Is.
func TestAuthenticationErrorMasking(t *testing.T) {
	cause := errors.New("postgres password=top-secret")
	withMsg := &AuthenticationError{StatusCode: http.StatusForbidden, PublicMessage: "Token revoked", Cause: cause}
	// Error() must return only the caller-safe public message.
	if withMsg.Error() != "Token revoked" || strings.Contains(withMsg.Error(), "top-secret") {
		t.Fatalf("unexpected Error(): %q", withMsg.Error())
	}
	// Unwrap() must still allow callers to inspect Cause programmatically.
	if !errors.Is(withMsg, cause) {
		t.Fatalf("expected errors.Is to match wrapped cause")
	}
	blank := &AuthenticationError{StatusCode: http.StatusUnauthorized, PublicMessage: "   ", Cause: cause}
	// Blank public messages must fall back to generic Unauthorized text.
	if blank.Error() != "Unauthorized" {
		t.Fatalf("expected blank PublicMessage to return Unauthorized, got %q", blank.Error())
	}
	var nilErr *AuthenticationError
	// Nil receivers must stay safe without panicking or leaking text.
	if nilErr.Error() != "Unauthorized" || nilErr.Unwrap() != nil {
		t.Fatalf("unexpected nil receiver behavior: %q %v", nilErr.Error(), nilErr.Unwrap())
	}
}

// TestJWKSAllSupportedAlgorithms verifies RS256, PS256, ES256, EdDSA, and HS256 plus rejection of tampered/confused tokens.
func TestJWKSAllSupportedAlgorithms(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	// Abort if RSA key generation fails.
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	// Abort if ECDSA key generation fails.
	if err != nil {
		t.Fatal(err)
	}
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	// Abort if Ed25519 key generation fails.
	if err != nil {
		t.Fatal(err)
	}
	hsSecret := []byte("super-symmetric-test-key-32bytes")
	jwksSrv := startTestJWKSServer(t, buildAllAlgJWKS(rsaKey, ecKey, edPub, hsSecret))
	defer jwksSrv.Close()

	env := "TEST_ALL_ALG_JWKS_URL"
	t.Setenv(env, jwksSrv.URL)
	auth, err := NewAuthenticator(&agentir.AuthRuntimeSpec{Mode: "jwt_jwks", JWKSURLEnv: &env})
	// Abort if JWKS authenticator setup fails.
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	claims := map[string]any{"sub": "alice", "exp": time.Now().Add(time.Hour).Unix()}
	cases := []struct {
		name  string
		token string
	}{
		{"RS256", signTestRS256JWT(t, rsaKey, "rs1", claims)},
		{"PS256", signTestPS256JWT(t, rsaKey, "ps1", claims)},
		{"ES256", signTestES256JWT(t, ecKey, "es1", claims)},
		{"EdDSA", signTestEdDSAJWT(t, edPriv, "ed1", claims)},
		{"HS256", signTestHS256JWT(t, hsSecret, "hs1", claims)},
	}
	assertValidJWTCases(t, auth, cases)
	assertRejectedJWTCases(t, auth, rsaKey, edPriv, hsSecret, claims)
}

// buildAllAlgJWKS constructs a JWKS document covering RS256, PS256, ES256, EdDSA, and HS256 keys.
func buildAllAlgJWKS(rsaKey *rsa.PrivateKey, ecKey *ecdsa.PrivateKey, edPub ed25519.PublicKey, hsSecret []byte) map[string]any {
	return map[string]any{
		"keys": []map[string]any{
			rsaJWK("rs1", "RS256", rsaKey),
			rsaJWK("ps1", "PS256", rsaKey),
			{
				"kty": "EC", "kid": "es1", "alg": "ES256", "crv": "P-256",
				"x": base64.RawURLEncoding.EncodeToString(ecKey.X.FillBytes(make([]byte, 32))),
				"y": base64.RawURLEncoding.EncodeToString(ecKey.Y.FillBytes(make([]byte, 32))),
			},
			{
				"kty": "OKP", "kid": "ed1", "alg": "EdDSA", "crv": "Ed25519",
				"x": base64.RawURLEncoding.EncodeToString(edPub),
			},
			{
				"kty": "oct", "kid": "hs1", "alg": "HS256",
				"k": base64.RawURLEncoding.EncodeToString(hsSecret),
			},
		},
	}
}

// rsaJWK encodes an RSA public key into a JWK entry with the requested kid and alg.
func rsaJWK(kid, alg string, key *rsa.PrivateKey) map[string]any {
	return map[string]any{
		"kty": "RSA", "kid": kid, "alg": alg,
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

// startTestJWKSServer serves a static JWKS JSON payload over HTTP for unit tests.
func startTestJWKSServer(t *testing.T, jwks map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jwks)
	}))
}

// assertValidJWTCases verifies each signed token authenticates as alice.
func assertValidJWTCases(t *testing.T, auth Authenticator, cases []struct {
	name  string
	token string
}) {
	t.Helper()
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		p, err := auth.Authenticate(req)
		// Every legitimately signed token for a matching JWK must succeed.
		if err != nil || p.UserID != "alice" {
			t.Fatalf("%s failed: principal=%+v err=%v", tc.name, p, err)
		}
	}
}

// assertRejectedJWTCases verifies tampered signatures and algorithm-confusion attacks are rejected.
func assertRejectedJWTCases(t *testing.T, auth Authenticator, rsaKey *rsa.PrivateKey, edPriv ed25519.PrivateKey, hsSecret []byte, claims map[string]any) {
	t.Helper()
	badTokens := []struct {
		name  string
		token string
	}{
		{"tampered-ps256", tamperJWTSignature(signTestPS256JWT(t, rsaKey, "ps1", claims))},
		{"tampered-eddsa", tamperJWTSignature(signTestEdDSAJWT(t, edPriv, "ed1", claims))},
		{"tampered-hs256", tamperJWTSignature(signTestHS256JWT(t, hsSecret, "hs1", claims))},
		{"alg-confusion-hs256-on-rsa", signTestHS256JWT(t, rsaKey.N.Bytes(), "rs1", claims)},
	}
	for _, tc := range badTokens {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		// Reject every tampered or algorithm-confused token fail-closed.
		if _, err := auth.Authenticate(req); err == nil {
			t.Fatalf("expected %s to be rejected", tc.name)
		}
	}
}

// tamperJWTSignature flips a signature character before trailing base64url padding bits.
func tamperJWTSignature(token string) string {
	idx := len(token) - 5
	// Replace the chosen base64url character with a distinct valid symbol to guarantee bit changes.
	if token[idx] == 'A' {
		return token[:idx] + "B" + token[idx+1:]
	}
	return token[:idx] + "A" + token[idx+1:]
}

// encodeJWTInput builds the base64url-encoded header.payload signing input.
func encodeJWTInput(alg, kid string, claims map[string]any) string {
	hdrBytes, _ := json.Marshal(map[string]string{"alg": alg, "typ": "JWT", "kid": kid})
	payBytes, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(payBytes)
}

// signTestPS256JWT creates a signed PS256 JWT token string for unit tests.
func signTestPS256JWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	input := encodeJWTInput("PS256", kid, claims)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPSS(rand.Reader, priv, crypto.SHA256, sum[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: crypto.SHA256})
	// Fail fast if RSA-PSS signing fails.
	if err != nil {
		t.Fatalf("sign ps256: %v", err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// signTestES256JWT creates a signed ES256 JWT token string with fixed-width R||S encoding.
func signTestES256JWT(t *testing.T, priv *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	input := encodeJWTInput("ES256", kid, claims)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	// Fail fast if ECDSA signing fails.
	if err != nil {
		t.Fatalf("sign es256: %v", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// signTestEdDSAJWT creates a signed Ed25519 EdDSA JWT token string over raw signing input bytes.
func signTestEdDSAJWT(t *testing.T, priv ed25519.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	input := encodeJWTInput("EdDSA", kid, claims)
	sig := ed25519.Sign(priv, []byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// signTestHS256JWT creates a signed HS256 JWT token string using HMAC-SHA256.
func signTestHS256JWT(t *testing.T, secret []byte, kid string, claims map[string]any) string {
	t.Helper()
	input := encodeJWTInput("HS256", kid, claims)
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
