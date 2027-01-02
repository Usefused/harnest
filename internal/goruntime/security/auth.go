// Package security implements HTTP authenticators (anonymous, bearer, header, JWKS JWT) and claim verification.
package security

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"harnest.dev/harnest/internal/agentir"
	"harnest.dev/harnest/internal/goruntime/contract"
)

// AnonymousUserID is the canonical neutral principal identifier used when authentication is anonymous or disabled.
const AnonymousUserID = "_harnest_neutral"

// Callers that prove only that they know a shared secret all get one of these names.
const (
	sharedBearerUserID = "bearer-user"
	sharedHeaderUserID = "header-user"
)

// IdentifiesPerson reports whether a user ID belongs to one caller. Names that everyone shares do not.
func IdentifiesPerson(userID string) bool {
	switch strings.ToLower(strings.TrimSpace(userID)) {
	// The last two are what applications commonly return for visitors.
	case "", AnonymousUserID, sharedBearerUserID, sharedHeaderUserID, "anonymous", "default":
		return false
	default:
		return true
	}
}

// AuthenticationError represents an authentication or authorization failure carrying a caller-safe public message.
type AuthenticationError struct {
	StatusCode    int
	PublicMessage string
	Cause         error
}

// Error returns only PublicMessage (or "Unauthorized" when blank) so internal causes and secrets never leak.
func (e *AuthenticationError) Error() string {
	// Guard against nil receivers or blank messages so HTTP callers always receive a safe string.
	if e == nil || strings.TrimSpace(e.PublicMessage) == "" {
		return "Unauthorized"
	}
	return e.PublicMessage
}

// Unwrap exposes Cause for errors.Is and errors.As inspection without leaking it through Error().
func (e *AuthenticationError) Unwrap() error {
	// Avoid dereferencing a nil AuthenticationError pointer.
	if e == nil {
		return nil
	}
	return e.Cause
}

// Authenticator authenticates incoming HTTP requests into a contract.Principal.
type Authenticator interface {
	Authenticate(r *http.Request) (contract.Principal, error)
}

// AuthFunc adapts a plain function to the Authenticator interface.
type AuthFunc func(r *http.Request) (contract.Principal, error)

// Authenticate invokes the wrapped AuthFunc.
func (f AuthFunc) Authenticate(r *http.Request) (contract.Principal, error) {
	return f(r)
}

// NewAuthenticator builds an HTTP Authenticator from AuthRuntimeSpec, failing closed on invalid modes or missing env.
func NewAuthenticator(spec *agentir.AuthRuntimeSpec) (Authenticator, error) {
	// Default to anonymous access with the canonical neutral user ID when no auth specification is configured.
	if spec == nil || strings.TrimSpace(spec.Mode) == "" || strings.EqualFold(strings.TrimSpace(spec.Mode), "anonymous") {
		return AuthFunc(func(*http.Request) (contract.Principal, error) {
			return contract.Principal{UserID: AnonymousUserID}, nil
		}), nil
	}
	switch strings.ToLower(strings.TrimSpace(spec.Mode)) {
	case "bearer_env":
		return newBearerEnvAuthenticator(spec)
	case "header":
		return newHeaderAuthenticator(spec)
	case "jwt_jwks":
		return newJWKSAuthenticator(spec)
	default:
		return nil, fmt.Errorf("unsupported auth mode %q", spec.Mode)
	}
}

// newBearerEnvAuthenticator configures constant-time Bearer token comparison against an env var.
func newBearerEnvAuthenticator(spec *agentir.AuthRuntimeSpec) (Authenticator, error) {
	token, err := requireEnvValue("bearer_env", spec.TokenEnv)
	if err != nil {
		return nil, err
	}
	expected := []byte(token)
	return AuthFunc(func(r *http.Request) (contract.Principal, error) {
		raw := strings.TrimSpace(r.Header.Get("Authorization"))
		if !strings.HasPrefix(raw, "Bearer ") {
			return contract.Principal{}, errors.New("missing bearer token")
		}
		got := []byte(strings.TrimSpace(strings.TrimPrefix(raw, "Bearer ")))
		// Use constant-time comparison to avoid leaking secret prefix lengths via timing.
		if subtle.ConstantTimeCompare(got, expected) != 1 {
			return contract.Principal{}, errors.New("invalid bearer token")
		}
		return contract.Principal{UserID: sharedBearerUserID, Claims: map[string]any{"auth_mode": "bearer_env"}}, nil
	}), nil
}

// newHeaderAuthenticator authenticates via a named HTTP header, optionally checked against TokenEnv.
func newHeaderAuthenticator(spec *agentir.AuthRuntimeSpec) (Authenticator, error) {
	headerName := ""
	if spec.HeaderName != nil {
		headerName = strings.TrimSpace(*spec.HeaderName)
	}
	if headerName == "" {
		return nil, fmt.Errorf("header auth mode requires headerName")
	}
	var expected []byte
	if spec.TokenEnv != nil && strings.TrimSpace(*spec.TokenEnv) != "" {
		tok, err := requireEnvValue("header", spec.TokenEnv)
		if err != nil {
			return nil, err
		}
		expected = []byte(tok)
	}
	return AuthFunc(func(r *http.Request) (contract.Principal, error) {
		val := strings.TrimSpace(r.Header.Get(headerName))
		if val == "" {
			return contract.Principal{}, fmt.Errorf("missing auth header %q", headerName)
		}
		if len(expected) > 0 && subtle.ConstantTimeCompare([]byte(val), expected) != 1 {
			return contract.Principal{}, fmt.Errorf("invalid auth header %q", headerName)
		}
		userID := val
		if len(expected) > 0 {
			userID = sharedHeaderUserID
		}
		return contract.Principal{UserID: userID, Claims: map[string]any{"auth_mode": "header"}}, nil
	}), nil
}

// jwkEntry models the JWK fields needed for classical and post-quantum (AKP/ML-DSA, HS384/HS512) verification.
type jwkEntry struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	K   string `json:"k"`
	Pub string `json:"pub"`
}

// jwksAuthenticator validates JWT signatures against a cached JWKS endpoint and enforces required claims.
type jwksAuthenticator struct {
	jwksURL        string
	requiredClaims map[string]string
	requirePQ      bool
	client         *http.Client
	mu             sync.RWMutex
	keys           map[string]jwkEntry
	fetchedAt      time.Time
}

// newJWKSAuthenticator initializes a JWT JWKS authenticator from AuthRuntimeSpec.
func newJWKSAuthenticator(spec *agentir.AuthRuntimeSpec) (Authenticator, error) {
	jwksURL, err := requireEnvValue("jwt_jwks", spec.JWKSURLEnv)
	if err != nil {
		return nil, err
	}
	claims := make(map[string]string, len(spec.RequiredClaims))
	for k, v := range spec.RequiredClaims {
		claims[k] = v
	}
	return &jwksAuthenticator{
		jwksURL:        jwksURL,
		requiredClaims: claims,
		requirePQ:      spec.RequirePQ,
		client:         &http.Client{Timeout: 5 * time.Second},
		keys:           make(map[string]jwkEntry),
	}, nil
}

// Authenticate extracts, verifies, and checks required claims on a Bearer JWT.
func (a *jwksAuthenticator) Authenticate(r *http.Request) (contract.Principal, error) {
	token, err := extractBearerToken(r)
	if err != nil {
		return contract.Principal{}, err
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return contract.Principal{}, errors.New("invalid jwt structure")
	}
	hdr, claims, err := parseJWTParts(parts[0], parts[1])
	if err != nil {
		return contract.Principal{}, err
	}
	// Reject classical JWT algorithms before key lookup when post-quantum mode is mandated.
	if a.requirePQ && !IsPQAlgorithm(hdr.Alg) {
		return contract.Principal{}, errors.New("jwt algorithm is not post-quantum")
	}
	key, err := a.lookupKey(hdr.Kid)
	if err != nil {
		return contract.Principal{}, err
	}
	if err := verifyJWTSignature(hdr.Alg, key, parts[0]+"."+parts[1], parts[2]); err != nil {
		return contract.Principal{}, err
	}
	if err := validateJWTClaims(claims, a.requiredClaims, time.Now().UTC()); err != nil {
		return contract.Principal{}, err
	}
	sub, _ := claims["sub"].(string)
	return contract.Principal{UserID: sub, Claims: claims}, nil
}

// jwtHeader captures the algorithm and key identifier from a JWT header segment.
type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

// extractBearerToken reads the Bearer token from the Authorization header.
func extractBearerToken(r *http.Request) (string, error) {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if !strings.HasPrefix(raw, "Bearer ") {
		return "", errors.New("missing bearer token")
	}
	tok := strings.TrimSpace(strings.TrimPrefix(raw, "Bearer "))
	if tok == "" {
		return "", errors.New("empty bearer token")
	}
	return tok, nil
}

// parseJWTParts base64url-decodes JWT header and payload claims maps.
func parseJWTParts(hdrB64, payloadB64 string) (jwtHeader, map[string]any, error) {
	hdrRaw, err := base64.RawURLEncoding.DecodeString(hdrB64)
	if err != nil {
		return jwtHeader{}, nil, fmt.Errorf("decode jwt header: %w", err)
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrRaw, &hdr); err != nil {
		return jwtHeader{}, nil, fmt.Errorf("parse jwt header: %w", err)
	}
	payRaw, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return jwtHeader{}, nil, fmt.Errorf("decode jwt payload: %w", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payRaw, &claims); err != nil {
		return jwtHeader{}, nil, fmt.Errorf("parse jwt payload: %w", err)
	}
	return hdr, claims, nil
}

// lookupKey returns a cached JWK by kid, refreshing the remote JWKS on cache miss or expiry.
func (a *jwksAuthenticator) lookupKey(kid string) (jwkEntry, error) {
	a.mu.RLock()
	key, ok := a.keys[kid]
	fresh := time.Since(a.fetchedAt) < 5*time.Minute
	a.mu.RUnlock()
	if ok && fresh {
		return key, nil
	}
	if err := a.refreshKeys(); err != nil {
		return jwkEntry{}, err
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if k, found := a.keys[kid]; found {
		return k, nil
	}
	// Accept a single key when the token omits kid.
	if kid == "" && len(a.keys) == 1 {
		for _, only := range a.keys {
			return only, nil
		}
	}
	return jwkEntry{}, fmt.Errorf("jwk kid %q not found", kid)
}

// refreshKeys fetches and caches JWK entries from the configured JWKS URL.
func (a *jwksAuthenticator) refreshKeys() error {
	resp, err := a.client.Get(a.jwksURL)
	if err != nil {
		return fmt.Errorf("fetch jwks: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch jwks returned status %d", resp.StatusCode)
	}
	var doc struct {
		Keys []jwkEntry `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return fmt.Errorf("decode jwks: %w", err)
	}
	next := make(map[string]jwkEntry, len(doc.Keys))
	for _, k := range doc.Keys {
		next[k.Kid] = k
	}
	a.mu.Lock()
	a.keys = next
	a.fetchedAt = time.Now().UTC()
	a.mu.Unlock()
	return nil
}

// IsPQAlgorithm reports whether alg is a supported post-quantum JWT signature or MAC algorithm.
func IsPQAlgorithm(alg string) bool {
	switch alg {
	case string(AlgMLDSA44), string(AlgMLDSA65), string(AlgMLDSA87), string(AlgHS384), string(AlgHS512):
		return true
	default:
		return false
	}
}

// verifyJWTSignature validates PQ (ML-DSA-44/65/87, HS384, HS512) and classical JWT signatures using Go standard crypto.
func verifyJWTSignature(alg string, key jwkEntry, signingInput, sigB64 string) error {
	// Reject algorithm mismatches when the JWK explicitly pins an algorithm.
	if key.Alg != "" && key.Alg != alg {
		return fmt.Errorf("jwt alg %q does not match jwk alg %q", alg, key.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	// Reject malformed base64url signatures before invoking cryptographic verification.
	if err != nil {
		return fmt.Errorf("decode jwt signature: %w", err)
	}
	raw := []byte(signingInput)
	// Dispatch post-quantum algorithms through dedicated FIPS 204 and wide-HMAC helpers.
	if IsPQAlgorithm(alg) {
		return verifyPQJWTSignature(alg, key, raw, sig)
	}
	return verifyClassicalJWTSignature(alg, key, raw, sig)
}

// verifyPQJWTSignature verifies ML-DSA-44/65/87 (FIPS 204) and Grover-resistant HS384/HS512 signatures.
func verifyPQJWTSignature(alg string, key jwkEntry, message, sig []byte) error {
	switch alg {
	case string(AlgMLDSA44):
		return verifyMLDSA(mldsa.MLDSA44(), key, message, sig)
	case string(AlgMLDSA65):
		return verifyMLDSA(mldsa.MLDSA65(), key, message, sig)
	case string(AlgMLDSA87):
		return verifyMLDSA(mldsa.MLDSA87(), key, message, sig)
	case string(AlgHS384):
		return verifyPQHMAC(sha512.New384, 48, key, message, sig, alg)
	case string(AlgHS512):
		return verifyPQHMAC(sha512.New, 64, key, message, sig, alg)
	default:
		return fmt.Errorf("unsupported pq jwt alg %q", alg)
	}
}

// verifyClassicalJWTSignature verifies legacy RS256, PS256, ES256, EdDSA, and HS256 JWT signatures.
func verifyClassicalJWTSignature(alg string, key jwkEntry, raw, sig []byte) error {
	sum := sha256.Sum256(raw)
	// Dispatch only explicitly supported classical algorithms and fail closed on unknown values.
	switch alg {
	case "RS256":
		return verifyRS256(key, sum[:], sig)
	case "PS256":
		return verifyPS256(key, sum[:], sig)
	case "ES256":
		return verifyES256(key, sum[:], sig)
	case "EdDSA":
		return verifyEdDSA(key, raw, sig)
	case "HS256":
		return verifyHS256(key, raw, sig)
	default:
		return fmt.Errorf("unsupported jwt alg %q", alg)
	}
}

// verifyMLDSA verifies a FIPS 204 ML-DSA signature against an AKP JWK over the raw JWT signing input.
func verifyMLDSA(params mldsa.Parameters, key jwkEntry, message, sig []byte) error {
	// Require AKP key type (or blank only when alg is pinned) to block cross-algorithm key confusion.
	if key.Kty != "" && !strings.EqualFold(key.Kty, "AKP") {
		return fmt.Errorf("mldsa requires AKP jwk, got %q", key.Kty)
	}
	pubEnc := key.Pub
	// Accept x fallback strictly on AKP keys for compatibility with draft JWK exporters.
	if pubEnc == "" && strings.EqualFold(key.Kty, "AKP") {
		pubEnc = key.X
	}
	pubBytes, err := base64.RawURLEncoding.DecodeString(pubEnc)
	// Reject malformed or empty ML-DSA public key encodings before parsing.
	if err != nil || len(pubBytes) == 0 {
		return errors.New("invalid ML-DSA public key encoding")
	}
	pub, err := mldsa.NewPublicKey(params, pubBytes)
	if err != nil {
		return fmt.Errorf("parse ML-DSA public key: %w", err)
	}
	if err := mldsa.Verify(pub, message, sig, nil); err != nil {
		return errors.New("invalid ML-DSA signature")
	}
	return nil
}

// verifyPQHMAC verifies HS384 or HS512 MAC signatures with minimum post-quantum key length checks.
func verifyPQHMAC(newHash func() hash.Hash, minKeyBytes int, key jwkEntry, message, sig []byte, alg string) error {
	// Require symmetric oct key type so asymmetric JWKs can never be abused as HMAC secrets.
	if !strings.EqualFold(key.Kty, "oct") {
		return fmt.Errorf("%s requires oct jwk", alg)
	}
	secret, err := base64.RawURLEncoding.DecodeString(key.K)
	// Reject secrets shorter than the hash width to preserve post-quantum security margins.
	if err != nil || len(secret) < minKeyBytes {
		return fmt.Errorf("%s requires oct jwk secret of at least %d bytes", alg, minKeyBytes)
	}
	mac := hmac.New(newHash, secret)
	_, _ = mac.Write(message)
	// Use constant-time comparison to avoid leaking HMAC prefix lengths via timing.
	if subtle.ConstantTimeCompare(mac.Sum(nil), sig) != 1 {
		return fmt.Errorf("invalid %s signature", alg)
	}
	return nil
}

// parseRSAPublicKey decodes an RSA JWK modulus and exponent into *rsa.PublicKey.
func parseRSAPublicKey(key jwkEntry) (*rsa.PublicKey, error) {
	// Refuse non-RSA keys to prevent cross-algorithm key confusion.
	if key.Kty != "" && !strings.EqualFold(key.Kty, "RSA") {
		return nil, fmt.Errorf("jwk kty %q is not RSA", key.Kty)
	}
	nBytes, err := base64.RawURLEncoding.DecodeString(key.N)
	// Reject missing or invalid RSA modulus encodings.
	if err != nil || len(nBytes) == 0 {
		return nil, errors.New("invalid RSA modulus")
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(key.E)
	// Reject missing or invalid RSA exponent encodings.
	if err != nil || len(eBytes) == 0 {
		return nil, errors.New("invalid RSA exponent")
	}
	exp := int(new(big.Int).SetBytes(eBytes).Int64())
	// Reject non-positive exponents that cannot form a valid RSA public key.
	if exp <= 0 {
		return nil, errors.New("invalid RSA exponent")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: exp}, nil
}

// verifyRS256 checks an RSASSA-PKCS1-v1_5 SHA-256 signature against an RSA JWK.
func verifyRS256(key jwkEntry, digest, sig []byte) error {
	pub, err := parseRSAPublicKey(key)
	// Abort if the JWK does not decode to a valid RSA public key.
	if err != nil {
		return err
	}
	return rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest, sig)
}

// verifyPS256 checks an RSASSA-PSS SHA-256 signature against an RSA JWK.
func verifyPS256(key jwkEntry, digest, sig []byte) error {
	pub, err := parseRSAPublicKey(key)
	// Abort if the JWK does not decode to a valid RSA public key.
	if err != nil {
		return err
	}
	opts := &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthAuto, Hash: crypto.SHA256}
	return rsa.VerifyPSS(pub, crypto.SHA256, digest, sig, opts)
}

// verifyES256 checks an ECDSA P-256 SHA-256 signature encoded as raw R||S bytes.
func verifyES256(key jwkEntry, digest, sig []byte) error {
	// Refuse non-EC or non-P-256 keys to prevent curve/key confusion.
	if (key.Kty != "" && !strings.EqualFold(key.Kty, "EC")) || (key.Crv != "" && key.Crv != "P-256") {
		return errors.New("invalid EC P-256 jwk")
	}
	// ES256 raw IEEE P1363 signatures must be exactly 64 bytes (32-byte R || 32-byte S).
	if len(sig) != 64 {
		return errors.New("invalid ES256 signature length")
	}
	xBytes, err := base64.RawURLEncoding.DecodeString(key.X)
	// Reject malformed X coordinate encoding.
	if err != nil {
		return err
	}
	yBytes, err := base64.RawURLEncoding.DecodeString(key.Y)
	// Reject malformed Y coordinate encoding.
	if err != nil {
		return err
	}
	pub := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(xBytes),
		Y:     new(big.Int).SetBytes(yBytes),
	}
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	// Reject signatures that fail ECDSA verification over the SHA-256 digest.
	if !ecdsa.Verify(pub, digest, r, s) {
		return errors.New("invalid ES256 signature")
	}
	return nil
}

// verifyEdDSA checks an Ed25519 signature against an OKP JWK over the raw JWT signing input.
func verifyEdDSA(key jwkEntry, message, sig []byte) error {
	// Require OKP key type with Ed25519 curve to prevent key-type confusion.
	if !strings.EqualFold(key.Kty, "OKP") || key.Crv != "Ed25519" {
		return errors.New("invalid Ed25519 jwk")
	}
	xBytes, err := base64.RawURLEncoding.DecodeString(key.X)
	// Ed25519 public keys must decode cleanly to exactly 32 bytes.
	if err != nil || len(xBytes) != ed25519.PublicKeySize {
		return errors.New("invalid Ed25519 public key")
	}
	// Ed25519 signatures must be exactly 64 bytes.
	if len(sig) != ed25519.SignatureSize {
		return errors.New("invalid Ed25519 signature length")
	}
	// Reject signatures that fail Ed25519 verification over the raw signing input.
	if !ed25519.Verify(ed25519.PublicKey(xBytes), message, sig) {
		return errors.New("invalid EdDSA signature")
	}
	return nil
}

// verifyHS256 checks an HMAC-SHA256 JWT signature against a symmetric oct JWK using constant-time comparison.
func verifyHS256(key jwkEntry, message, sig []byte) error {
	// Require symmetric oct key type so asymmetric JWKs can never be abused as HMAC secrets.
	if !strings.EqualFold(key.Kty, "oct") {
		return errors.New("HS256 requires oct jwk")
	}
	secret, err := base64.RawURLEncoding.DecodeString(key.K)
	// Reject empty or malformed symmetric key material.
	if err != nil || len(secret) == 0 {
		return errors.New("invalid oct jwk secret")
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(message)
	// Use constant-time comparison to avoid leaking HMAC prefix lengths via timing.
	if subtle.ConstantTimeCompare(mac.Sum(nil), sig) != 1 {
		return errors.New("invalid HS256 signature")
	}
	return nil
}

// validateJWTClaims enforces exp/nbf timestamps and exact matches against requiredClaims.
func validateJWTClaims(claims map[string]any, required map[string]string, now time.Time) error {
	unixNow := float64(now.Unix())
	if exp, ok := claims["exp"].(float64); ok && unixNow >= exp {
		return errors.New("jwt token expired")
	}
	if nbf, ok := claims["nbf"].(float64); ok && unixNow < nbf {
		return errors.New("jwt token not yet valid")
	}
	for key, want := range required {
		got, exists := claims[key]
		if !exists || fmt.Sprint(got) != want {
			return fmt.Errorf("jwt missing or mismatched required claim %q", key)
		}
	}
	return nil
}

// requireEnvValue resolves a mandatory env variable reference for auth setup.
func requireEnvValue(mode string, envRef *string) (string, error) {
	if envRef == nil || strings.TrimSpace(*envRef) == "" {
		return "", fmt.Errorf("auth mode %q requires env var reference", mode)
	}
	name := strings.TrimSpace(*envRef)
	val := strings.TrimSpace(os.Getenv(name))
	if val == "" {
		return "", fmt.Errorf("auth mode %q requires non-empty env var %s", mode, name)
	}
	return val, nil
}
