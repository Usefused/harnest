// Package mcp implements secret-preserving persistence codecs and optional AES-256-GCM encryption at rest for OAuth state.
package mcp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// MCPOAuthEncryptionKeyEnv names the optional environment variable supplying an AES-256-GCM key for OAuth storage.
const MCPOAuthEncryptionKeyEnv = "HARNEST_MCP_OAUTH_ENCRYPTION_KEY"

const encryptedOAuthPayloadPrefix = "enc:v1:"

// storedOAuthTokenJSON explicitly serializes OAuth secrets only inside persistent storage layers.
type storedOAuthTokenJSON struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	ClientSecret string    `json:"client_secret,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	ClientID     string    `json:"client_id,omitempty"`
	TokenURL     string    `json:"token_url,omitempty"`
	RevokeURL    string    `json:"revoke_url,omitempty"`
	Resource     string    `json:"resource,omitempty"`
	AuthMethod   string    `json:"auth_method,omitempty"`
}

// storedOAuthFlowJSON explicitly serializes PKCE handshake verifiers only inside persistent storage layers.
type storedOAuthFlowJSON struct {
	State        string    `json:"state"`
	UserID       string    `json:"user_id"`
	ServerID     string    `json:"server_id"`
	CodeVerifier string    `json:"code_verifier"`
	RedirectURI  string    `json:"redirect_uri"`
	ReturnURL    string    `json:"return_url,omitempty"`
	Resource     string    `json:"resource,omitempty"`
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret,omitempty"`
	AuthMethod   string    `json:"auth_method,omitempty"`
	TokenURL     string    `json:"token_url"`
	RevokeURL    string    `json:"revoke_url,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// oauthPayloadCodec marshals OAuth tokens and pending PKCE flows with optional AES-256-GCM encryption at rest.
type oauthPayloadCodec struct {
	aead cipher.AEAD
}

// newOAuthPayloadCodecFromEnv creates a storage codec encrypted when HARNEST_MCP_OAUTH_ENCRYPTION_KEY is set.
func newOAuthPayloadCodecFromEnv() (*oauthPayloadCodec, error) {
	return newOAuthPayloadCodec(os.Getenv(MCPOAuthEncryptionKeyEnv))
}

// newOAuthPayloadCodec builds a plain JSON codec when rawKey is blank, or an AES-256-GCM codec when non-empty.
func newOAuthPayloadCodec(rawKey string) (*oauthPayloadCodec, error) {
	trimmed := strings.TrimSpace(rawKey)
	// Leave encryption disabled when no key was configured so local SQLite development works zero-config.
	if trimmed == "" {
		return &oauthPayloadCodec{}, nil
	}
	key := deriveOAuthEncryptionKey(trimmed)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("init mcp oauth cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init mcp oauth gcm: %w", err)
	}
	return &oauthPayloadCodec{aead: aead}, nil
}

// deriveOAuthEncryptionKey decodes an exact 32-byte base64/hex key or hashes an arbitrary passphrase via SHA-256.
func deriveOAuthEncryptionKey(raw string) []byte {
	// Accept 64-char hex keys directly without rehashing.
	if b, err := hex.DecodeString(raw); err == nil && len(b) == 32 {
		return b
	}
	// Accept standard or URL-safe base64 encodings of a 32-byte key directly.
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(raw); err == nil && len(b) == 32 {
			return b
		}
	}
	sum := sha256.Sum256([]byte(raw))
	return sum[:]
}

// encodeToken serializes tok and optionally encrypts it with AES-256-GCM.
func (c *oauthPayloadCodec) encodeToken(tok *OAuthToken) (string, error) {
	// Guard against nil token records before serializing.
	if tok == nil {
		return "", fmt.Errorf("cannot encode nil oauth token")
	}
	raw, err := json.Marshal(storedOAuthTokenJSON{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ClientSecret: tok.ClientSecret,
		TokenType:    tok.TokenType,
		Scope:        tok.Scope,
		ExpiresAt:    tok.ExpiresAt.UTC(),
		ClientID:     tok.ClientID,
		TokenURL:     tok.TokenURL,
		RevokeURL:    tok.RevokeURL,
		Resource:     tok.Resource,
		AuthMethod:   tok.AuthMethod,
	})
	if err != nil {
		return "", err
	}
	return c.seal(raw)
}

// decodeToken decrypts (when encrypted) and deserializes a stored OAuthToken payload.
func (c *oauthPayloadCodec) decodeToken(stored string) (*OAuthToken, error) {
	plain, err := c.open(stored)
	if err != nil {
		return nil, err
	}
	var wire storedOAuthTokenJSON
	if err := json.Unmarshal(plain, &wire); err != nil {
		return nil, fmt.Errorf("decode stored mcp oauth token: %w", err)
	}
	return &OAuthToken{
		AccessToken:  wire.AccessToken,
		RefreshToken: wire.RefreshToken,
		ClientSecret: wire.ClientSecret,
		TokenType:    wire.TokenType,
		Scope:        wire.Scope,
		ExpiresAt:    wire.ExpiresAt,
		ClientID:     wire.ClientID,
		TokenURL:     wire.TokenURL,
		RevokeURL:    wire.RevokeURL,
		Resource:     wire.Resource,
		AuthMethod:   wire.AuthMethod,
	}, nil
}

// encodeFlow serializes a pending PKCE flow and optionally encrypts it with AES-256-GCM.
func (c *oauthPayloadCodec) encodeFlow(flow contract.MCPOAuthPendingFlow) (string, error) {
	raw, err := json.Marshal(storedOAuthFlowJSON{
		State:        flow.State,
		UserID:       flow.UserID,
		ServerID:     flow.ServerID,
		CodeVerifier: flow.CodeVerifier,
		RedirectURI:  flow.RedirectURI,
		ReturnURL:    flow.ReturnURL,
		Resource:     flow.Resource,
		ClientID:     flow.ClientID,
		ClientSecret: flow.ClientSecret,
		AuthMethod:   flow.AuthMethod,
		TokenURL:     flow.TokenURL,
		RevokeURL:    flow.RevokeURL,
		Scopes:       append([]string(nil), flow.Scopes...),
		ExpiresAt:    flow.ExpiresAt.UTC(),
	})
	if err != nil {
		return "", err
	}
	return c.seal(raw)
}

// decodeFlow decrypts (when encrypted) and deserializes a stored pending PKCE flow payload.
func (c *oauthPayloadCodec) decodeFlow(stored string) (*contract.MCPOAuthPendingFlow, error) {
	plain, err := c.open(stored)
	if err != nil {
		return nil, err
	}
	var wire storedOAuthFlowJSON
	if err := json.Unmarshal(plain, &wire); err != nil {
		return nil, fmt.Errorf("decode stored mcp oauth flow: %w", err)
	}
	return &contract.MCPOAuthPendingFlow{
		State:        wire.State,
		UserID:       wire.UserID,
		ServerID:     wire.ServerID,
		CodeVerifier: wire.CodeVerifier,
		RedirectURI:  wire.RedirectURI,
		ReturnURL:    wire.ReturnURL,
		Resource:     wire.Resource,
		ClientID:     wire.ClientID,
		ClientSecret: wire.ClientSecret,
		AuthMethod:   wire.AuthMethod,
		TokenURL:     wire.TokenURL,
		RevokeURL:    wire.RevokeURL,
		Scopes:       wire.Scopes,
		ExpiresAt:    wire.ExpiresAt,
	}, nil
}

// seal returns plain JSON when no cipher is configured, or an authenticated AES-256-GCM envelope.
func (c *oauthPayloadCodec) seal(plain []byte) (string, error) {
	// Return plain JSON when encryption at rest was not enabled.
	if c == nil || c.aead == nil {
		return string(plain), nil
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate mcp oauth nonce: %w", err)
	}
	sealed := c.aead.Seal(nonce, nonce, plain, nil)
	return encryptedOAuthPayloadPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// open unwraps an optional AES-256-GCM envelope, failing closed if encrypted data lacks a valid key.
func (c *oauthPayloadCodec) open(stored string) ([]byte, error) {
	encoded, encrypted := strings.CutPrefix(stored, encryptedOAuthPayloadPrefix)
	// Allow reading unencrypted rows transparently when a deployment later enables encryption.
	if !encrypted {
		return []byte(stored), nil
	}
	// Fail closed when encrypted payloads are read without an active decryption key.
	if c == nil || c.aead == nil {
		return nil, fmt.Errorf("stored mcp oauth payload is encrypted; set %s", MCPOAuthEncryptionKeyEnv)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode encrypted mcp oauth payload: %w", err)
	}
	nonceSize := c.aead.NonceSize()
	// Reject truncated ciphertexts before slicing out the GCM nonce.
	if len(raw) < nonceSize {
		return nil, fmt.Errorf("corrupt encrypted mcp oauth payload")
	}
	plain, err := c.aead.Open(nil, raw[:nonceSize], raw[nonceSize:], nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt mcp oauth payload failed (verify %s)", MCPOAuthEncryptionKeyEnv)
	}
	return plain, nil
}
