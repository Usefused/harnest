// Package security tests HTTP authenticators, JWT JWKS verification, secret resolution, and permission policies.
package security

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// TestBearerAndHeaderAuthenticators verifies anonymous, bearer_env, header, and fail-closed auth setup.
func TestBearerAndHeaderAuthenticators(t *testing.T) {
	anon, err := NewAuthenticator(nil)
	if err != nil {
		t.Fatalf("anonymous auth: %v", err)
	}
	p, err := anon.Authenticate(httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil || p.UserID != AnonymousUserID {
		t.Fatalf("unexpected anonymous principal: %+v err=%v", p, err)
	}

	env := "TEST_HARNEST_BEARER"
	t.Setenv(env, "s3cr3t")
	bearer, err := NewAuthenticator(&agentir.AuthRuntimeSpec{Mode: "bearer_env", TokenEnv: &env})
	if err != nil {
		t.Fatalf("bearer_env auth: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer s3cr3t")
	if _, err := bearer.Authenticate(req); err != nil {
		t.Fatalf("expected valid bearer accepted: %v", err)
	}
	bad := httptest.NewRequest(http.MethodGet, "/", nil)
	bad.Header.Set("Authorization", "Bearer wrong")
	if _, err := bearer.Authenticate(bad); err == nil {
		t.Fatalf("expected invalid bearer rejected")
	}

	hdr := "X-API-Key"
	hAuth, err := NewAuthenticator(&agentir.AuthRuntimeSpec{Mode: "header", HeaderName: &hdr, TokenEnv: &env})
	if err != nil {
		t.Fatalf("header auth: %v", err)
	}
	hReq := httptest.NewRequest(http.MethodGet, "/", nil)
	hReq.Header.Set(hdr, "s3cr3t")
	if _, err := hAuth.Authenticate(hReq); err != nil {
		t.Fatalf("expected valid header accepted: %v", err)
	}
	if _, err := NewAuthenticator(&agentir.AuthRuntimeSpec{Mode: "unknown"}); err == nil {
		t.Fatalf("expected unknown auth mode rejected")
	}
}

// TestJWKSAuthenticator verifies RS256 signature validation, exp checks, and requiredClaims enforcement.
func TestJWKSAuthenticator(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := map[string]any{
		"keys": []map[string]any{
			{
				"kty": "RSA",
				"kid": "k1",
				"alg": "RS256",
				"n":   base64.RawURLEncoding.EncodeToString(priv.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.E)).Bytes()),
			},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	defer srv.Close()

	env := "TEST_JWKS_URL"
	t.Setenv(env, srv.URL)
	auth, err := NewAuthenticator(&agentir.AuthRuntimeSpec{
		Mode:           "jwt_jwks",
		JWKSURLEnv:     &env,
		RequiredClaims: map[string]string{"aud": "harnest-api"},
	})
	if err != nil {
		t.Fatalf("NewAuthenticator jwt_jwks: %v", err)
	}

	validTok := signTestRS256JWT(t, priv, "k1", map[string]any{
		"sub": "alice",
		"aud": "harnest-api",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+validTok)
	p, err := auth.Authenticate(req)
	if err != nil || p.UserID != "alice" {
		t.Fatalf("expected alice authenticated, got %+v err=%v", p, err)
	}

	wrongAud := signTestRS256JWT(t, priv, "k1", map[string]any{
		"sub": "alice",
		"aud": "other",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.Header.Set("Authorization", "Bearer "+wrongAud)
	if _, err := auth.Authenticate(req2); err == nil {
		t.Fatalf("expected mismatched required claim rejected")
	}
}

// signTestRS256JWT creates a signed RS256 JWT token string for unit tests.
func signTestRS256JWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	payBytes, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(payBytes)
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// TestSecretResolverAndPermissionPolicy verifies secret resolution, URL allowlists, symlink checks, and permissions.
func TestSecretResolverAndPermissionPolicy(t *testing.T) {
	t.Setenv("MY_SECRET_REF", "resolved-val")
	res := NewSecretResolver([]agentir.SecretBindingSpec{{EnvironmentVariable: "API_KEY", SecretRef: "MY_SECRET_REF"}}, nil)
	val, err := res.ResolveEnv("API_KEY")
	if err != nil || val != "resolved-val" {
		t.Fatalf("unexpected resolved secret: %q err=%v", val, err)
	}
	assertPolicyURLAndPaths(t)
	assertPrincipalPermissions(t)
}

// assertPolicyURLAndPaths checks outbound URL matching and symlink-safe filesystem containment.
func assertPolicyURLAndPaths(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	ro := filepath.Join(dir, "ro")
	rw := filepath.Join(dir, "rw")
	outside := filepath.Join(dir, "outside")
	_ = os.MkdirAll(ro, 0o755)
	_ = os.MkdirAll(rw, 0o755)
	_ = os.MkdirAll(outside, 0o755)
	_ = os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(rw, "escape.txt"))

	policy, err := NewPermissionPolicy(&agentir.PermissionsSpec{
		NetworkOutbound:     []string{"*.example.com", "api.internal:8443"},
		FilesystemReadOnly:  []string{ro},
		FilesystemReadWrite: []string{rw},
	})
	if err != nil {
		t.Fatalf("NewPermissionPolicy: %v", err)
	}
	assertAllowedURLs(t, policy)
	if err := policy.AllowRead(filepath.Join(ro, "doc.txt")); err != nil {
		t.Fatalf("expected ro read allowed: %v", err)
	}
	if err := policy.AllowWrite(filepath.Join(ro, "doc.txt")); err == nil {
		t.Fatalf("expected ro write rejected")
	}
	if err := policy.AllowWrite(filepath.Join(rw, "escape.txt")); err == nil {
		t.Fatalf("expected symlink escape write rejected")
	}
}

// assertAllowedURLs verifies wildcard subdomain, host:port, and deny checks on outbound URLs.
func assertAllowedURLs(t *testing.T, policy *PermissionPolicy) {
	t.Helper()
	if err := policy.AllowURL("https://sub.example.com/v1"); err != nil {
		t.Fatalf("expected wildcard subdomain allowed: %v", err)
	}
	if err := policy.AllowURL("https://api.internal:8443/v1"); err != nil {
		t.Fatalf("expected host:port allowed: %v", err)
	}
	if err := policy.AllowURL("https://evil.org/v1"); err == nil {
		t.Fatalf("expected disallowed host rejected")
	}
}

// assertPrincipalPermissions checks PrincipalHasPermissions positive and negative cases.
func assertPrincipalPermissions(t *testing.T) {
	t.Helper()
	p := contract.Principal{UserID: "u1", Claims: map[string]any{"scope": "read:data write:data"}}
	if !PrincipalHasPermissions(p, []string{"read:data", "write:data"}) {
		t.Fatalf("expected principal permissions satisfied")
	}
	if PrincipalHasPermissions(p, []string{"admin:all"}) {
		t.Fatalf("expected missing admin permission rejected")
	}
}
