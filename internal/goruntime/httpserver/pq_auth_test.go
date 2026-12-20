// Package httpserver verifies end-to-end HTTP authentication with post-quantum ML-DSA and HS384/HS512 tokens.
package httpserver

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/security"
)

// TestHTTPE2EPQTokensAndRequirePQ confirms ML-DSA and wide HMAC tokens pass over HTTP while classical tokens fail under RequirePQ.
func TestHTTPE2EPQTokensAndRequirePQ(t *testing.T) {
	s44, _ := security.GeneratePQTokenSigner("pq-44", security.AlgMLDSA44)
	s65, _ := security.GeneratePQTokenSigner("pq-65", security.AlgMLDSA65)
	s87, _ := security.GeneratePQTokenSigner("pq-87", security.AlgMLDSA87)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	hs384Key, hs512Key := make([]byte, 48), make([]byte, 64)
	_, _ = rand.Read(hs384Key)
	_, _ = rand.Read(hs512Key)
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{
			s44.PublicJWK(), s65.PublicJWK(), s87.PublicJWK(),
			{"kty": "oct", "kid": "h384", "alg": "HS384", "k": base64.RawURLEncoding.EncodeToString(hs384Key)},
			{"kty": "oct", "kid": "h512", "alg": "HS512", "k": base64.RawURLEncoding.EncodeToString(hs512Key)},
			{"kty": "RSA", "kid": "rs-pq", "alg": "RS256", "n": base64.RawURLEncoding.EncodeToString(rsaKey.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.E)).Bytes())},
		}})
	}))
	defer jwksSrv.Close()
	env := "TEST_HTTP_E2E_PQ_JWKS_URL"
	t.Setenv(env, jwksSrv.URL)
	auth, err := security.NewAuthenticator(&agentir.AuthRuntimeSpec{Mode: "jwt_jwks", JWKSURLEnv: &env, RequirePQ: true})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	srv, _ := New(Config{
		Document: newTestDoc(false, false, false),
		Runnable: &fakeRunnable{},
		Auth:     auth.Authenticate,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	t44, _ := s44.Issue(map[string]any{"sub": "pq-user"}, time.Hour)
	t65, _ := s65.Issue(map[string]any{"sub": "pq-user"}, time.Hour)
	t87, _ := s87.Issue(map[string]any{"sub": "pq-user"}, time.Hour)
	th384, _ := security.IssuePQHMACToken("h384", security.AlgHS384, hs384Key, map[string]any{"sub": "pq-user"}, time.Hour)
	th512, _ := security.IssuePQHMACToken("h512", security.AlgHS512, hs512Key, map[string]any{"sub": "pq-user"}, time.Hour)
	expired := signHTTPTestRS256(rsaKey, "rs-pq", map[string]any{"sub": "legacy", "exp": time.Now().Add(time.Hour).Unix()})
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", t44, http.StatusOK)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", t65, http.StatusOK)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", t87, http.StatusOK)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", th384, http.StatusOK)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", th512, http.StatusOK)
	assertJWTHTTPStatus(t, ts.Client(), ts.URL+"/agent", expired, http.StatusUnauthorized)
}
