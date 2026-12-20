// Package security implements FIPS 204 (ML-DSA) signed JWTs, Grover-resistant HMAC JWTs, and FIPS 203 (ML-KEM) sealed tokens.
package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha3"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"strings"
	"time"
)

// PQAlgorithm identifies a supported post-quantum JWT signature or MAC algorithm.
type PQAlgorithm string

const (
	// AlgMLDSA44 selects NIST FIPS 204 ML-DSA-44.
	AlgMLDSA44 PQAlgorithm = "ML-DSA-44"
	// AlgMLDSA65 selects NIST FIPS 204 ML-DSA-65 (recommended default).
	AlgMLDSA65 PQAlgorithm = "ML-DSA-65"
	// AlgMLDSA87 selects NIST FIPS 204 ML-DSA-87.
	AlgMLDSA87 PQAlgorithm = "ML-DSA-87"
	// AlgHS384 selects Grover-resistant HMAC-SHA-384 (requires >= 48-byte key).
	AlgHS384 PQAlgorithm = "HS384"
	// AlgHS512 selects Grover-resistant HMAC-SHA-512 (requires >= 64-byte key).
	AlgHS512 PQAlgorithm = "HS512"
	// DefaultPQAlgorithm is the default algorithm used for all Harnest-minted signed tokens.
	DefaultPQAlgorithm PQAlgorithm = AlgMLDSA65

	// AlgMLKEM768 selects NIST FIPS 203 ML-KEM-768 key encapsulation (default).
	AlgMLKEM768 = "ML-KEM-768"
	// AlgMLKEM1024 selects NIST FIPS 203 ML-KEM-1024 key encapsulation.
	AlgMLKEM1024 = "ML-KEM-1024"
	// DefaultPQSealAlgorithm is the default algorithm used for all Harnest-minted sealed tokens.
	DefaultPQSealAlgorithm = AlgMLKEM768

	pqSealEnc  = "A256GCM"
	pqSealKDF  = "HKDF-SHA3-256"
	pqSealTyp  = "HARNEST-PQT"
	pqNonceLen = 12
)

// PQTokenSigner mints compact post-quantum JWTs signed with FIPS 204 ML-DSA.
type PQTokenSigner struct {
	kid  string
	alg  PQAlgorithm
	priv *mldsa.PrivateKey
	now  func() time.Time
}

// GeneratePQTokenSigner generates a new ML-DSA signer, defaulting empty alg to ML-DSA-65.
func GeneratePQTokenSigner(kid string, alg PQAlgorithm) (*PQTokenSigner, error) {
	resolved, params, err := resolveMLDSAParams(alg)
	if err != nil {
		return nil, err
	}
	priv, err := mldsa.GenerateKey(params)
	if err != nil {
		return nil, fmt.Errorf("generate %s key: %w", resolved, err)
	}
	return newPQTokenSigner(kid, resolved, priv), nil
}

// NewPQTokenSignerFromSeed restores an ML-DSA signer deterministically from a 32-byte FIPS 204 seed.
func NewPQTokenSignerFromSeed(kid string, alg PQAlgorithm, seed []byte) (*PQTokenSigner, error) {
	resolved, params, err := resolveMLDSAParams(alg)
	if err != nil {
		return nil, err
	}
	priv, err := mldsa.NewPrivateKey(params, seed)
	if err != nil {
		return nil, fmt.Errorf("load %s seed: %w", resolved, err)
	}
	return newPQTokenSigner(kid, resolved, priv), nil
}

// newPQTokenSigner initializes a PQTokenSigner with a wall-clock timestamp helper.
func newPQTokenSigner(kid string, alg PQAlgorithm, priv *mldsa.PrivateKey) *PQTokenSigner {
	return &PQTokenSigner{
		kid:  strings.TrimSpace(kid),
		alg:  alg,
		priv: priv,
		now:  func() time.Time { return time.Now().UTC() },
	}
}

// resolveMLDSAParams maps empty or ML-DSA algorithm names to FIPS 204 parameter sets.
func resolveMLDSAParams(alg PQAlgorithm) (PQAlgorithm, mldsa.Parameters, error) {
	// Default blank algorithm selections to ML-DSA-65 for balanced PQ strength and token size.
	if alg == "" {
		alg = DefaultPQAlgorithm
	}
	switch alg {
	case AlgMLDSA44:
		return alg, mldsa.MLDSA44(), nil
	case AlgMLDSA65:
		return alg, mldsa.MLDSA65(), nil
	case AlgMLDSA87:
		return alg, mldsa.MLDSA87(), nil
	default:
		return "", mldsa.Parameters{}, fmt.Errorf("unsupported ML-DSA algorithm %q", alg)
	}
}

// Algorithm returns the signer's FIPS 204 algorithm identifier.
func (s *PQTokenSigner) Algorithm() PQAlgorithm { return s.alg }

// KeyID returns the signer's key identifier embedded in issued token headers and JWKs.
func (s *PQTokenSigner) KeyID() string { return s.kid }

// Seed returns the 32-byte FIPS 204 private key seed.
func (s *PQTokenSigner) Seed() []byte { return s.priv.Bytes() }

// PublicKeyBytes returns the raw FIPS 204 public key encoding.
func (s *PQTokenSigner) PublicKeyBytes() []byte { return s.priv.PublicKey().Bytes() }

// PublicJWK returns the IETF JOSE AKP public JWK map for publishing in a JWKS endpoint.
func (s *PQTokenSigner) PublicJWK() map[string]any {
	jwk := map[string]any{
		"kty": "AKP",
		"alg": string(s.alg),
		"use": "sig",
		"pub": base64.RawURLEncoding.EncodeToString(s.PublicKeyBytes()),
	}
	// Include kid only when configured so single-key signers stay compact.
	if s.kid != "" {
		jwk["kid"] = s.kid
	}
	return jwk
}

// JWKS returns a JWKS JSON object map containing this signer's public AKP key.
func (s *PQTokenSigner) JWKS() map[string]any {
	return map[string]any{"keys": []map[string]any{s.PublicJWK()}}
}

// Issue signs a compact post-quantum JWT containing cloned claims plus iat and optional exp.
func (s *PQTokenSigner) Issue(claims map[string]any, ttl time.Duration) (string, error) {
	signingInput, err := encodePQJWTInput(string(s.alg), s.kid, claims, s.now(), ttl)
	if err != nil {
		return "", err
	}
	sig, err := s.priv.Sign(rand.Reader, []byte(signingInput), nil)
	if err != nil {
		return "", fmt.Errorf("sign %s token: %w", s.alg, err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// IssuePQHMACToken mints a Grover-resistant HS384 (>=48B key) or HS512 (>=64B key) compact JWT.
func IssuePQHMACToken(kid string, alg PQAlgorithm, secret []byte, claims map[string]any, ttl time.Duration) (string, error) {
	newHash, minLen, err := resolvePQHMACSpec(alg)
	if err != nil {
		return "", err
	}
	// Enforce full hash-width secret entropy so symmetric tokens resist Grover's algorithm.
	if len(secret) < minLen {
		return "", fmt.Errorf("%s requires secret of at least %d bytes", alg, minLen)
	}
	signingInput, err := encodePQJWTInput(string(alg), strings.TrimSpace(kid), claims, time.Now().UTC(), ttl)
	if err != nil {
		return "", err
	}
	mac := hmac.New(newHash, secret)
	_, _ = mac.Write([]byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// resolvePQHMACSpec returns the hash constructor and minimum secret length for HS384 or HS512.
func resolvePQHMACSpec(alg PQAlgorithm) (func() hash.Hash, int, error) {
	switch alg {
	case AlgHS384:
		return sha512.New384, 48, nil
	case AlgHS512:
		return sha512.New, 64, nil
	default:
		return nil, 0, fmt.Errorf("unsupported PQ HMAC algorithm %q", alg)
	}
}

// VerifyPQToken strictly requires a post-quantum JWT algorithm, verifies it against jwk, and validates claims.
func VerifyPQToken(token string, jwk map[string]any, requiredClaims map[string]string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid jwt structure")
	}
	hdr, claims, err := parseJWTParts(parts[0], parts[1])
	if err != nil {
		return nil, err
	}
	// Reject all classical algorithms even if the caller passed a valid classical JWK.
	if !IsPQAlgorithm(hdr.Alg) {
		return nil, errors.New("jwt algorithm is not post-quantum")
	}
	entry, err := mapToJWKEntry(jwk)
	if err != nil {
		return nil, err
	}
	if err := verifyJWTSignature(hdr.Alg, entry, parts[0]+"."+parts[1], parts[2]); err != nil {
		return nil, err
	}
	if err := validateJWTClaims(claims, requiredClaims, time.Now().UTC()); err != nil {
		return nil, err
	}
	return claims, nil
}

// mapToJWKEntry converts a generic JWK map into the typed jwkEntry struct used by verifiers.
func mapToJWKEntry(raw map[string]any) (jwkEntry, error) {
	encoded, err := json.Marshal(raw)
	if err != nil {
		return jwkEntry{}, fmt.Errorf("encode jwk: %w", err)
	}
	var entry jwkEntry
	if err := json.Unmarshal(encoded, &entry); err != nil {
		return jwkEntry{}, fmt.Errorf("decode jwk: %w", err)
	}
	return entry, nil
}

// encodePQJWTInput clones claims, applies iat/exp timestamps, and encodes header.payload base64url segments.
func encodePQJWTInput(alg, kid string, claims map[string]any, now time.Time, ttl time.Duration) (string, error) {
	hdr := map[string]string{"alg": alg, "typ": "JWT"}
	if kid != "" {
		hdr["kid"] = kid
	}
	hdrBytes, err := json.Marshal(hdr)
	if err != nil {
		return "", err
	}
	payloadBytes, err := json.Marshal(prepareTokenClaims(claims, now, ttl))
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(payloadBytes), nil
}

// prepareTokenClaims clones caller claims and populates iat and optional exp timestamps.
func prepareTokenClaims(claims map[string]any, now time.Time, ttl time.Duration) map[string]any {
	out := make(map[string]any, len(claims)+2)
	for k, v := range claims {
		out[k] = v
	}
	out["iat"] = now.Unix()
	// Set exp only when callers request a positive token lifetime.
	if ttl > 0 {
		out["exp"] = now.Add(ttl).Unix()
	}
	return out
}

// PQTokenSealer seals and opens encrypted tokens using FIPS 203 ML-KEM + HKDF-SHA3-256 + AES-256-GCM.
type PQTokenSealer struct {
	kid  string
	alg  string
	dk7  *mlkem.DecapsulationKey768
	dk10 *mlkem.DecapsulationKey1024
	now  func() time.Time
}

// GeneratePQTokenSealer generates a new ML-KEM token sealer, defaulting empty alg to ML-KEM-768.
func GeneratePQTokenSealer(kid, alg string) (*PQTokenSealer, error) {
	resolved, err := normalizeKEMAlg(alg)
	if err != nil {
		return nil, err
	}
	s := &PQTokenSealer{kid: strings.TrimSpace(kid), alg: resolved, now: func() time.Time { return time.Now().UTC() }}
	if resolved == AlgMLKEM1024 {
		dk, err := mlkem.GenerateKey1024()
		if err != nil {
			return nil, fmt.Errorf("generate %s key: %w", resolved, err)
		}
		s.dk10 = dk
		return s, nil
	}
	dk, err := mlkem.GenerateKey768()
	if err != nil {
		return nil, fmt.Errorf("generate %s key: %w", resolved, err)
	}
	s.dk7 = dk
	return s, nil
}

// NewPQTokenSealerFromSeed restores an ML-KEM token sealer from a 64-byte FIPS 203 seed.
func NewPQTokenSealerFromSeed(kid, alg string, seed []byte) (*PQTokenSealer, error) {
	resolved, err := normalizeKEMAlg(alg)
	if err != nil {
		return nil, err
	}
	s := &PQTokenSealer{kid: strings.TrimSpace(kid), alg: resolved, now: func() time.Time { return time.Now().UTC() }}
	if resolved == AlgMLKEM1024 {
		dk, err := mlkem.NewDecapsulationKey1024(seed)
		if err != nil {
			return nil, fmt.Errorf("load %s seed: %w", resolved, err)
		}
		s.dk10 = dk
		return s, nil
	}
	dk, err := mlkem.NewDecapsulationKey768(seed)
	if err != nil {
		return nil, fmt.Errorf("load %s seed: %w", resolved, err)
	}
	s.dk7 = dk
	return s, nil
}

// normalizeKEMAlg resolves empty or explicit ML-KEM algorithm identifiers.
func normalizeKEMAlg(alg string) (string, error) {
	trimmed := strings.TrimSpace(alg)
	// Default empty algorithm to ML-KEM-768 as recommended by FIPS 203.
	if trimmed == "" {
		return DefaultPQSealAlgorithm, nil
	}
	if trimmed != AlgMLKEM768 && trimmed != AlgMLKEM1024 {
		return "", fmt.Errorf("unsupported ML-KEM algorithm %q", trimmed)
	}
	return trimmed, nil
}

// Algorithm returns the sealer's FIPS 203 algorithm name.
func (s *PQTokenSealer) Algorithm() string { return s.alg }

// KeyID returns the sealer's key identifier embedded in sealed token headers.
func (s *PQTokenSealer) KeyID() string { return s.kid }

// Seed returns the 64-byte FIPS 203 decapsulation seed.
func (s *PQTokenSealer) Seed() []byte {
	if s.alg == AlgMLKEM1024 {
		return s.dk10.Bytes()
	}
	return s.dk7.Bytes()
}

// PublicKeyBytes returns the raw ML-KEM encapsulation key bytes for callers to seal tokens without the private seed.
func (s *PQTokenSealer) PublicKeyBytes() []byte {
	if s.alg == AlgMLKEM1024 {
		return s.dk10.EncapsulationKey().Bytes()
	}
	return s.dk7.EncapsulationKey().Bytes()
}

// Seal encrypts claims under this sealer's ML-KEM public key.
func (s *PQTokenSealer) Seal(claims map[string]any, ttl time.Duration) (string, error) {
	return sealPQTokenAt(s.kid, s.alg, s.PublicKeyBytes(), claims, s.now(), ttl)
}

// SealPQTokenWithPublicKey encrypts claims using only the recipient's ML-KEM encapsulation key bytes.
func SealPQTokenWithPublicKey(kid, alg string, pubKey []byte, claims map[string]any, ttl time.Duration) (string, error) {
	return sealPQTokenAt(kid, alg, pubKey, claims, time.Now().UTC(), ttl)
}

// sealPQTokenAt encapsulates a fresh shared secret, derives an AES-256-GCM key via HKDF-SHA3-256, and binds header+KEM CT as AAD.
func sealPQTokenAt(kid, alg string, pubKey []byte, claims map[string]any, now time.Time, ttl time.Duration) (string, error) {
	resolved, err := normalizeKEMAlg(alg)
	if err != nil {
		return "", err
	}
	shared, kemCT, err := mlkemEncapsulate(resolved, pubKey)
	if err != nil {
		return "", err
	}
	hdr := pqSealHeader{Alg: resolved, Enc: pqSealEnc, KDF: pqSealKDF, Typ: pqSealTyp, Kid: strings.TrimSpace(kid)}
	hdrRaw, err := json.Marshal(hdr)
	if err != nil {
		return "", err
	}
	payloadRaw, err := json.Marshal(prepareTokenClaims(claims, now, ttl))
	if err != nil {
		return "", err
	}
	return encryptPQEnvelope(resolved, hdrRaw, kemCT, shared, payloadRaw)
}

// encryptPQEnvelope derives the AEAD key and returns header.kemCT.nonce.ciphertext in raw base64url.
func encryptPQEnvelope(alg string, hdrRaw, kemCT, shared, payloadRaw []byte) (string, error) {
	aead, err := newPQAead(shared, kemCT, alg)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, pqNonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	hdrB64 := base64.RawURLEncoding.EncodeToString(hdrRaw)
	kemB64 := base64.RawURLEncoding.EncodeToString(kemCT)
	aad := []byte(hdrB64 + "." + kemB64)
	ct := aead.Seal(nil, nonce, payloadRaw, aad)
	return strings.Join([]string{
		hdrB64,
		kemB64,
		base64.RawURLEncoding.EncodeToString(nonce),
		base64.RawURLEncoding.EncodeToString(ct),
	}, "."), nil
}

// Open decapsulates, authenticates, decrypts, and validates claims on a compact PQ sealed token.
func (s *PQTokenSealer) Open(token string, requiredClaims map[string]string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 4 {
		return nil, errors.New("invalid pq sealed token structure")
	}
	hdr, err := parsePQSealHeader(parts[0], s.alg, s.kid)
	if err != nil {
		return nil, err
	}
	kemCT, nonce, ct, err := decodePQSealParts(parts[1], parts[2], parts[3])
	if err != nil {
		return nil, err
	}
	shared, err := s.decapsulate(kemCT)
	if err != nil {
		return nil, err
	}
	aead, err := newPQAead(shared, kemCT, hdr.Alg)
	if err != nil {
		return nil, err
	}
	aad := []byte(parts[0] + "." + parts[1])
	plain, err := aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, errors.New("failed to authenticate pq sealed token")
	}
	return parseAndValidatePQClaims(plain, requiredClaims, s.now())
}

// pqSealHeader encodes the authenticated header fields for a compact HARNEST-PQT token.
type pqSealHeader struct {
	Alg string `json:"alg"`
	Enc string `json:"enc"`
	KDF string `json:"kdf"`
	Typ string `json:"typ"`
	Kid string `json:"kid,omitempty"`
}

// parsePQSealHeader decodes and strictly checks sealed token algorithm, cipher, KDF, type, and kid.
func parsePQSealHeader(hdrB64, wantAlg, wantKid string) (pqSealHeader, error) {
	raw, err := base64.RawURLEncoding.DecodeString(hdrB64)
	if err != nil {
		return pqSealHeader{}, fmt.Errorf("decode pq token header: %w", err)
	}
	var hdr pqSealHeader
	if err := json.Unmarshal(raw, &hdr); err != nil {
		return pqSealHeader{}, fmt.Errorf("parse pq token header: %w", err)
	}
	if hdr.Typ != pqSealTyp || hdr.Enc != pqSealEnc || hdr.KDF != pqSealKDF || hdr.Alg != wantAlg {
		return pqSealHeader{}, errors.New("unsupported or mismatched pq token header")
	}
	// Reject tokens minted for a different key identifier when both sides carry a kid.
	if wantKid != "" && hdr.Kid != "" && hdr.Kid != wantKid {
		return pqSealHeader{}, fmt.Errorf("pq token kid %q does not match %q", hdr.Kid, wantKid)
	}
	return hdr, nil
}

// decodePQSealParts base64url-decodes the KEM ciphertext, GCM nonce, and AEAD ciphertext segments.
func decodePQSealParts(kemB64, nonceB64, ctB64 string) ([]byte, []byte, []byte, error) {
	kemCT, err := base64.RawURLEncoding.DecodeString(kemB64)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("decode kem ciphertext: %w", err)
	}
	nonce, err := base64.RawURLEncoding.DecodeString(nonceB64)
	if err != nil || len(nonce) != pqNonceLen {
		return nil, nil, nil, errors.New("invalid pq token nonce")
	}
	ct, err := base64.RawURLEncoding.DecodeString(ctB64)
	if err != nil || len(ct) == 0 {
		return nil, nil, nil, errors.New("invalid pq token ciphertext")
	}
	return kemCT, nonce, ct, nil
}

// mlkemEncapsulate encapsulates a fresh 32-byte shared secret using the matching ML-KEM parameter set.
func mlkemEncapsulate(alg string, pubKey []byte) ([]byte, []byte, error) {
	if alg == AlgMLKEM1024 {
		ek, err := mlkem.NewEncapsulationKey1024(pubKey)
		if err != nil {
			return nil, nil, fmt.Errorf("parse %s public key: %w", alg, err)
		}
		shared, ct := ek.Encapsulate()
		return shared, ct, nil
	}
	ek, err := mlkem.NewEncapsulationKey768(pubKey)
	if err != nil {
		return nil, nil, fmt.Errorf("parse %s public key: %w", alg, err)
	}
	shared, ct := ek.Encapsulate()
	return shared, ct, nil
}

// decapsulate recovers the ML-KEM shared secret corresponding to kemCT.
func (s *PQTokenSealer) decapsulate(kemCT []byte) ([]byte, error) {
	if s.alg == AlgMLKEM1024 {
		return s.dk10.Decapsulate(kemCT)
	}
	return s.dk7.Decapsulate(kemCT)
}

// newPQAead derives a 256-bit AES-GCM key from the ML-KEM shared secret via HKDF-SHA3-256.
func newPQAead(shared, salt []byte, alg string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha3.New256, shared, salt, "harnest-pq-token-v1:"+alg, 32)
	if err != nil {
		return nil, fmt.Errorf("derive pq token key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// parseAndValidatePQClaims decodes decrypted JSON claims and checks exp/nbf/requiredClaims.
func parseAndValidatePQClaims(plain []byte, requiredClaims map[string]string, now time.Time) (map[string]any, error) {
	var claims map[string]any
	if err := json.Unmarshal(plain, &claims); err != nil {
		return nil, fmt.Errorf("parse pq token claims: %w", err)
	}
	if err := validateJWTClaims(claims, requiredClaims, now); err != nil {
		return nil, err
	}
	return claims, nil
}
