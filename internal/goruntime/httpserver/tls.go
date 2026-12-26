// Package httpserver exposes the native Go HTTP, SSE, A2A, AG-UI, and live runtime endpoints.
package httpserver

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"

	"harnest.dev/harnest/internal/agentir"
)

// BuildTLSConfig builds a server *tls.Config supporting TLS 1.2+ and optional mTLS client auth.
func BuildTLSConfig(spec *agentir.TLSRuntimeSpec) (*tls.Config, error) {
	// Return nil config when TLS is not enabled in runtime configuration.
	if spec == nil {
		return nil, nil
	}
	cert, err := loadPairedCertificate(spec.CertFile, spec.KeyFile)
	if err != nil {
		return nil, err
	}
	clientAuth, err := parseClientAuthMode(spec.ClientAuth)
	if err != nil {
		return nil, err
	}
	caPool, err := loadOptionalCAPool(spec.CACerts)
	if err != nil {
		return nil, err
	}
	// Require a configured CA bundle whenever mutual TLS verification is mandatory.
	if clientAuth == tls.RequireAndVerifyClientCert && caPool == nil {
		return nil, fmt.Errorf("tls.caCerts is required when tls.clientAuth is %q", "required")
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
		ClientCAs:    caPool,
		ClientAuth:   clientAuth,
	}, nil
}

// loadPairedCertificate validates both cert and key paths are set and parses the X.509 key pair.
func loadPairedCertificate(certFile, keyFile string) (tls.Certificate, error) {
	if strings.TrimSpace(certFile) == "" || strings.TrimSpace(keyFile) == "" {
		return tls.Certificate{}, fmt.Errorf("tls.certFile and tls.keyFile must both be provided")
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load TLS key pair: %w", err)
	}
	return cert, nil
}

// parseClientAuthMode maps configured clientAuth string names to crypto/tls ClientAuthType values.
func parseClientAuthMode(raw string) (tls.ClientAuthType, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none":
		return tls.NoClientCert, nil
	case "optional":
		return tls.VerifyClientCertIfGiven, nil
	case "required":
		return tls.RequireAndVerifyClientCert, nil
	default:
		return tls.NoClientCert, fmt.Errorf("unsupported tls.clientAuth %q: expected none, optional, or required", raw)
	}
}

// loadOptionalCAPool reads and validates a PEM CA bundle file when caCertsPath is non-empty.
func loadOptionalCAPool(caCertsPath *string) (*x509.CertPool, error) {
	if caCertsPath == nil || strings.TrimSpace(*caCertsPath) == "" {
		return nil, nil
	}
	pemBytes, err := os.ReadFile(*caCertsPath)
	if err != nil {
		return nil, fmt.Errorf("read tls.caCerts %q: %w", *caCertsPath, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, fmt.Errorf("tls.caCerts %q contains no valid PEM certificates", *caCertsPath)
	}
	return pool, nil
}
