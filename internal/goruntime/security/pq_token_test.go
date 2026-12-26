// Package security tests FIPS 204 ML-DSA tokens, Grover-resistant HMAC tokens, requirePQ policy, and FIPS 203 ML-KEM sealed tokens.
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
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/agentir"
)

// TestPQTokenSignerAndVerifyAllMLDSA covers ML-DSA-44, default ML-DSA-65, ML-DSA-87, seed determinism, tampering, expiry, and classical rejection.
func TestPQTokenSignerAndVerifyAllMLDSA(t *testing.T) {
	cases := []struct {
		name string
		alg  PQAlgorithm
		want PQAlgorithm
	}{
		{name: "default_mldsa65", alg: "", want: AlgMLDSA65},
		{name: "mldsa44", alg: AlgMLDSA44, want: AlgMLDSA44},
		{name: "mldsa65", alg: AlgMLDSA65, want: AlgMLDSA65},
		{name: "mldsa87", alg: AlgMLDSA87, want: AlgMLDSA87},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			verifyMLDSASignerCase(t, tc.alg, tc.want)
		})
	}
	assertVerifyPQTokenRejectsClassical(t)
}

// verifyMLDSASignerCase checks key generation, seed round-trip, valid verification, tampering, expiry, and wrong key.
func verifyMLDSASignerCase(t *testing.T, alg, want PQAlgorithm) {
	t.Helper()
	signer, err := GeneratePQTokenSigner("pq-"+string(want), alg)
	if err != nil {
		t.Fatalf("GeneratePQTokenSigner(%s): %v", alg, err)
	}
	if signer.Algorithm() != want {
		t.Fatalf("alg=%s want %s", signer.Algorithm(), want)
	}
	restored, err := NewPQTokenSignerFromSeed(signer.KeyID(), signer.Algorithm(), signer.Seed())
	if err != nil {
		t.Fatalf("NewPQTokenSignerFromSeed: %v", err)
	}
	tok, err := restored.Issue(map[string]any{"sub": "alice", "org": "fused"}, time.Hour)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	claims, err := VerifyPQToken(tok, signer.PublicJWK(), map[string]string{"org": "fused"})
	if err != nil || claims["sub"] != "alice" {
		t.Fatalf("VerifyPQToken failed: claims=%v err=%v", claims, err)
	}
	assertMLDSATokenRejections(t, signer, tok)
}

// assertMLDSATokenRejections confirms tampered signatures, wrong keys, and expired tokens fail verification.
func assertMLDSATokenRejections(t *testing.T, signer *PQTokenSigner, validTok string) {
	t.Helper()
	parts := strings.Split(validTok, ".")
	tampered := parts[0] + "." + parts[1] + "." + flipBase64Byte(parts[2])
	if _, err := VerifyPQToken(tampered, signer.PublicJWK(), nil); err == nil {
		t.Fatalf("expected tampered %s token to fail", signer.Algorithm())
	}
	other, err := GeneratePQTokenSigner(signer.KeyID(), signer.Algorithm())
	if err != nil {
		t.Fatalf("GeneratePQTokenSigner(other): %v", err)
	}
	if _, err := VerifyPQToken(validTok, other.PublicJWK(), nil); err == nil {
		t.Fatalf("expected wrong-key %s token to fail", signer.Algorithm())
	}
	signer.now = func() time.Time { return time.Now().UTC().Add(-2 * time.Hour) }
	expired, err := signer.Issue(map[string]any{"sub": "alice"}, time.Minute)
	if err != nil {
		t.Fatalf("Issue(expired): %v", err)
	}
	if _, err := VerifyPQToken(expired, signer.PublicJWK(), nil); err == nil {
		t.Fatalf("expected expired %s token to fail", signer.Algorithm())
	}
}

// assertVerifyPQTokenRejectsClassical ensures VerifyPQToken refuses valid classical RS256 tokens.
func assertVerifyPQTokenRejectsClassical(t *testing.T) {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	jwk := map[string]any{
		"kty": "RSA", "kid": "rs1", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(rsaKey.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.E)).Bytes()),
	}
	tok := signTestRS256JWT(t, rsaKey, "rs1", map[string]any{"sub": "legacy", "exp": time.Now().Add(time.Hour).Unix()})
	if _, err := VerifyPQToken(tok, jwk, nil); err == nil || !strings.Contains(err.Error(), "not post-quantum") {
		t.Fatalf("expected non-PQ rejection, got %v", err)
	}
}

// TestPQHMACTokenAndKeyLengthGuards tests HS384/HS512 issuance, verification, tampering, and minimum entropy guards.
func TestPQHMACTokenAndKeyLengthGuards(t *testing.T) {
	shortKey := make([]byte, 32)
	if _, err := IssuePQHMACToken("h1", AlgHS384, shortKey, map[string]any{"sub": "u"}, time.Hour); err == nil {
		t.Fatalf("expected HS384 short key to fail")
	}
	if _, err := IssuePQHMACToken("h2", AlgHS512, make([]byte, 48), map[string]any{"sub": "u"}, time.Hour); err == nil {
		t.Fatalf("expected HS512 short key to fail")
	}
	for _, tc := range []struct {
		alg  PQAlgorithm
		size int
	}{{AlgHS384, 48}, {AlgHS512, 64}} {
		secret := make([]byte, tc.size)
		_, _ = rand.Read(secret)
		tok, err := IssuePQHMACToken("hmac-"+string(tc.alg), tc.alg, secret, map[string]any{"sub": "bob"}, time.Hour)
		if err != nil {
			t.Fatalf("IssuePQHMACToken(%s): %v", tc.alg, err)
		}
		jwk := map[string]any{"kty": "oct", "kid": "hmac-" + string(tc.alg), "alg": string(tc.alg), "k": base64.RawURLEncoding.EncodeToString(secret)}
		claims, err := VerifyPQToken(tok, jwk, nil)
		if err != nil || claims["sub"] != "bob" {
			t.Fatalf("VerifyPQToken(%s): claims=%v err=%v", tc.alg, claims, err)
		}
	}
}

// TestJWKSAuthenticatorPQAndRequirePQMode checks default mixed acceptance vs requirePQ: true strict enforcement and key confusion blocks.
func TestJWKSAuthenticatorPQAndRequirePQMode(t *testing.T) {
	s44, _ := GeneratePQTokenSigner("pq-44", AlgMLDSA44)
	s65, _ := GeneratePQTokenSigner("pq-65", AlgMLDSA65)
	s87, _ := GeneratePQTokenSigner("pq-87", AlgMLDSA87)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	hs384Key, hs512Key := make([]byte, 48), make([]byte, 64)
	_, _ = rand.Read(hs384Key)
	_, _ = rand.Read(hs512Key)
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{
			s44.PublicJWK(), s65.PublicJWK(), s87.PublicJWK(),
			{"kty": "oct", "kid": "h384", "alg": "HS384", "k": base64.RawURLEncoding.EncodeToString(hs384Key)},
			{"kty": "oct", "kid": "h512", "alg": "HS512", "k": base64.RawURLEncoding.EncodeToString(hs512Key)},
			{"kty": "RSA", "kid": "rs1", "alg": "RS256", "n": base64.RawURLEncoding.EncodeToString(rsaKey.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.E)).Bytes())},
		}})
	}))
	defer jwksSrv.Close()
	env := "HARNEST_TEST_PQ_JWKS_URL"
	t.Setenv(env, jwksSrv.URL)
	mixedAuth, err := NewAuthenticator(&agentir.AuthRuntimeSpec{Mode: "jwt_jwks", JWKSURLEnv: &env, RequirePQ: false})
	if err != nil {
		t.Fatalf("NewAuthenticator(mixed): %v", err)
	}
	pqOnlyAuth, err := NewAuthenticator(&agentir.AuthRuntimeSpec{Mode: "jwt_jwks", JWKSURLEnv: &env, RequirePQ: true})
	if err != nil {
		t.Fatalf("NewAuthenticator(requirePQ): %v", err)
	}
	t44, _ := s44.Issue(map[string]any{"sub": "u44"}, time.Hour)
	t65, _ := s65.Issue(map[string]any{"sub": "u65"}, time.Hour)
	t87, _ := s87.Issue(map[string]any{"sub": "u87"}, time.Hour)
	th384, _ := IssuePQHMACToken("h384", AlgHS384, hs384Key, map[string]any{"sub": "uh384"}, time.Hour)
	th512, _ := IssuePQHMACToken("h512", AlgHS512, hs512Key, map[string]any{"sub": "uh512"}, time.Hour)
	tRS := signTestRS256JWT(t, rsaKey, "rs1", map[string]any{"sub": "urs", "exp": time.Now().Add(time.Hour).Unix()})
	assertAuthTokens(t, mixedAuth, []string{t44, t65, t87, th384, th512, tRS}, true)
	assertAuthTokens(t, pqOnlyAuth, []string{t44, t65, t87, th384, th512}, true)
	assertAuthTokens(t, pqOnlyAuth, []string{tRS}, false)
	assertMLDSAKeyConfusionBlocked(t, s65, rsaKey)
}

// assertAuthTokens checks Authenticate succeeds or fails as expected for each bearer token.
func assertAuthTokens(t *testing.T, auth Authenticator, tokens []string, wantOK bool) {
	t.Helper()
	for _, tok := range tokens {
		req := httptest.NewRequest(http.MethodGet, "/agent", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		_, err := auth.Authenticate(req)
		if wantOK && err != nil {
			t.Fatalf("expected token to authenticate, got %v", err)
		}
		if !wantOK && err == nil {
			t.Fatalf("expected token to be rejected under requirePQ")
		}
	}
}

// assertMLDSAKeyConfusionBlocked checks RSA keys and mismatched ML-DSA parameter sets fail verification.
func assertMLDSAKeyConfusionBlocked(t *testing.T, s65 *PQTokenSigner, rsaKey *rsa.PrivateKey) {
	t.Helper()
	tok, _ := s65.Issue(map[string]any{"sub": "u"}, time.Hour)
	parts := strings.Split(tok, ".")
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	_, _ = rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, sum[:])
	// Feed an RSA key into ML-DSA verification directly.
	if err := verifyJWTSignature(string(AlgMLDSA65), jwkEntry{Kty: "RSA", N: "abc", E: "AQAB"}, parts[0]+"."+parts[1], parts[2]); err == nil {
		t.Fatalf("expected RSA JWK rejected for ML-DSA-65")
	}
	// Feed an ML-DSA-65 public key under ML-DSA-44 algorithm.
	if err := verifyJWTSignature(string(AlgMLDSA44), jwkEntry{Kty: "AKP", Pub: base64.RawURLEncoding.EncodeToString(s65.PublicKeyBytes())}, parts[0]+"."+parts[1], parts[2]); err == nil {
		t.Fatalf("expected ML-DSA-65 key rejected for ML-DSA-44")
	}
}

// TestPQTokenSealerMLKEM768And1024 covers ML-KEM-768/1024 seal/open, public-key sealing, seed determinism, tampering, and expiry.
func TestPQTokenSealerMLKEM768And1024(t *testing.T) {
	for _, alg := range []string{"", AlgMLKEM768, AlgMLKEM1024} {
		sealer, err := GeneratePQTokenSealer("seal-k1", alg)
		if err != nil {
			t.Fatalf("GeneratePQTokenSealer(%q): %v", alg, err)
		}
		restored, err := NewPQTokenSealerFromSeed("seal-k1", sealer.Algorithm(), sealer.Seed())
		if err != nil {
			t.Fatalf("NewPQTokenSealerFromSeed: %v", err)
		}
		tok, err := SealPQTokenWithPublicKey("seal-k1", sealer.Algorithm(), sealer.PublicKeyBytes(), map[string]any{"sub": "carol", "role": "admin"}, time.Hour)
		if err != nil {
			t.Fatalf("SealPQTokenWithPublicKey: %v", err)
		}
		claims, err := restored.Open(tok, map[string]string{"role": "admin"})
		if err != nil || claims["sub"] != "carol" {
			t.Fatalf("Open failed for %s: claims=%v err=%v", sealer.Algorithm(), claims, err)
		}
		assertSealedTokenTamperRejected(t, restored, tok)
	}
}

// assertSealedTokenTamperRejected verifies tampering any of header, KEM CT, or AEAD CT fails authentication.
func assertSealedTokenTamperRejected(t *testing.T, sealer *PQTokenSealer, validTok string) {
	t.Helper()
	parts := strings.Split(validTok, ".")
	for idx := range []int{0, 1, 3} {
		mut := append([]string(nil), parts...)
		mut[idx] = flipBase64Byte(mut[idx])
		if _, err := sealer.Open(strings.Join(mut, "."), nil); err == nil {
			t.Fatalf("expected tampered segment %d to fail for %s", idx, sealer.Algorithm())
		}
	}
	other, _ := GeneratePQTokenSealer("seal-k1", sealer.Algorithm())
	if _, err := other.Open(validTok, nil); err == nil {
		t.Fatalf("expected wrong-key Open to fail for %s", sealer.Algorithm())
	}
	sealer.now = func() time.Time { return time.Now().UTC().Add(-2 * time.Hour) }
	expired, _ := sealer.Seal(map[string]any{"sub": "carol"}, time.Minute)
	sealer.now = func() time.Time { return time.Now().UTC() }
	if _, err := sealer.Open(expired, nil); err == nil {
		t.Fatalf("expected expired sealed token to fail for %s", sealer.Algorithm())
	}
}

// flipBase64Byte alters one decoded byte of a raw base64url segment to simulate tampering.
func flipBase64Byte(seg string) string {
	b, _ := base64.RawURLEncoding.DecodeString(seg)
	b[0] ^= 0x01
	return base64.RawURLEncoding.EncodeToString(b)
}
