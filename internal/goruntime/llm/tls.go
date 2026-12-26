// Connects models that sit behind a private certificate authority or require a client certificate.
package llm

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

// TLSFiles names the certificate files for one model connection.
type TLSFiles struct {
	CAFile   string
	CertFile string
	KeyFile  string
}

// RebasableTransport is a transport wrapper that can move its checks onto another connection.
type RebasableTransport interface {
	http.RoundTripper
	WithBase(base http.RoundTripper) http.RoundTripper
}

// tlsTransports keeps one connection pool for each set of certificate files.
var tlsTransports sync.Map

// tlsClient returns a client that uses the model's certificates and keeps the shared client's checks.
func tlsClient(shared *http.Client, files TLSFiles) (*http.Client, error) {
	transport, err := tlsTransport(files)
	if err != nil {
		return nil, err
	}
	out := *shared
	out.Transport = transport
	// The outbound URL policy wraps the shared transport and must also guard this one.
	if wrapper, ok := shared.Transport.(RebasableTransport); ok {
		out.Transport = wrapper.WithBase(transport)
	}
	return &out, nil
}

// tlsTransport reads the certificate files once and reuses the connection pool.
func tlsTransport(files TLSFiles) (http.RoundTripper, error) {
	if cached, ok := tlsTransports.Load(files); ok {
		return cached.(http.RoundTripper), nil
	}
	config, err := files.config()
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       config,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	actual, _ := tlsTransports.LoadOrStore(files, transport)
	return actual.(http.RoundTripper), nil
}

// config loads the files into a TLS configuration that still verifies the server.
func (f TLSFiles) config() (*tls.Config, error) {
	out := &tls.Config{MinVersion: tls.VersionTLS12}
	// Without a private authority, the system roots verify the server.
	if f.CAFile != "" {
		raw, err := os.ReadFile(f.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read model CA file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(raw) {
			return nil, fmt.Errorf("model CA file %s has no certificates", f.CAFile)
		}
		out.RootCAs = pool
	}
	// A client certificate is needed only when the server asks for one.
	if f.CertFile != "" || f.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(f.CertFile, f.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load model client certificate: %w", err)
		}
		out.Certificates = []tls.Certificate{cert}
	}
	return out, nil
}
