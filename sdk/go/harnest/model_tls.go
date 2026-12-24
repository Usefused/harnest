// Connects models that sit behind a private certificate authority or require a client certificate.
package harnest

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"time"
)

// certifiedClient returns the default client, with the model's certificate files when it has any.
func certifiedClient(files *ModelTLS) (*http.Client, error) {
	client := &http.Client{Timeout: 5 * time.Minute}
	// Most models use public certificates.
	if files == nil {
		return client, nil
	}
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if files.CAFile != "" {
		raw, err := os.ReadFile(files.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read model CA file: %w", err)
		}
		config.RootCAs = x509.NewCertPool()
		if !config.RootCAs.AppendCertsFromPEM(raw) {
			return nil, fmt.Errorf("model CA file %s has no certificates", files.CAFile)
		}
	}
	// A client certificate is needed only when the server asks for one.
	if files.CertFile != "" || files.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(files.CertFile, files.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load model client certificate: %w", err)
		}
		config.Certificates = []tls.Certificate{cert}
	}
	client.Transport = &http.Transport{
		Proxy: http.ProxyFromEnvironment, TLSClientConfig: config, ForceAttemptHTTP2: true,
		IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second,
	}
	return client, nil
}
