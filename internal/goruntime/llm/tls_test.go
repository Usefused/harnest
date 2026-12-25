// Verifies connections to models behind a private certificate authority.
package llm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// writePEM stores one PEM block and returns its path.
func writePEM(t *testing.T, name, kind string, der []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// clientCertificate creates a self-signed client certificate and returns its files and the pool that trusts it.
func clientCertificate(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "agent"}, NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return writePEM(t, "client.pem", "CERTIFICATE", der), writePEM(t, "client.key", "EC PRIVATE KEY", keyDER), pool
}

// TestModelUsesItsCertificateFiles checks that only the model with the files reaches a server that demands them.
func TestModelUsesItsCertificateFiles(t *testing.T) {
	certFile, keyFile, clients := clientCertificate(t)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\ndata: [DONE]\n\n")
	}))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()
	caFile := writePEM(t, "ca.pem", "CERTIFICATE", server.Certificate().Raw)
	ask := func(files *TLSFiles) (string, error) {
		res, err := NewHTTPClient(nil).Stream(context.Background(), StreamRequest{
			Model:    ModelConfig{Provider: "openai_compatible", Model: "m", APIStyle: APIStyleChatCompletions, BaseURL: server.URL, APIKey: "k", MaxAttempts: 1, TLS: files},
			Messages: []contract.Message{{Role: "user", Content: []contract.ContentPart{{Type: "text", Text: "hi"}}}},
		}, nil)
		return res.Text, err
	}
	if text, err := ask(&TLSFiles{CAFile: caFile, CertFile: certFile, KeyFile: keyFile}); err != nil || text != "hello" {
		t.Fatalf("with files: %q %v", text, err)
	}
	if _, err := ask(nil); err == nil {
		t.Fatal("the server's certificate must not be trusted without the CA file")
	}
	if _, err := ask(&TLSFiles{CAFile: caFile}); err == nil {
		t.Fatal("the server must refuse a client without a certificate")
	}
	if _, err := ask(&TLSFiles{CAFile: keyFile}); err == nil || !strings.Contains(err.Error(), "no certificates") {
		t.Fatalf("a wrong file must be named: %v", err)
	}
}
