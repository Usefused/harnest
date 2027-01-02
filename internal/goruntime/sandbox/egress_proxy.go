// File egress_proxy.go implements an embedded loopback HTTP/CONNECT egress proxy enforcing SandboxNetworkPolicy.
package sandbox

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
)

// egressProxy listens on a loopback TCP port and proxies HTTP/CONNECT traffic only to policy-approved destinations.
type egressProxy struct {
	policy   contract.SandboxNetworkPolicy
	listener net.Listener
	server   *http.Server
	dialer   *net.Dialer
}

// startEgressProxy starts an ephemeral loopback HTTP proxy enforcing policy on every request.
func startEgressProxy(policy contract.SandboxNetworkPolicy) (*egressProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("start sandbox egress proxy: %w", err)
	}
	p := &egressProxy{
		policy:   policy,
		listener: ln,
		dialer:   &net.Dialer{Timeout: 10 * time.Second},
	}
	p.server = &http.Server{Handler: http.HandlerFunc(p.handle)}
	go func() {
		_ = p.server.Serve(ln)
	}()
	return p, nil
}

// URL returns the HTTP proxy base URL (for HTTP_PROXY/HTTPS_PROXY environment variables).
func (p *egressProxy) URL() string {
	if p == nil || p.listener == nil {
		return ""
	}
	return "http://" + p.listener.Addr().String()
}

// Close shuts down the egress proxy listener cleanly.
func (p *egressProxy) Close() error {
	if p == nil || p.server == nil {
		return nil
	}
	return p.server.Close()
}

// handle routes HTTPS CONNECT tunnels and plain HTTP proxy requests through ValidateDestination checks.
func (p *egressProxy) handle(w http.ResponseWriter, r *http.Request) {
	host, port, err := extractProxyTarget(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Fail closed before dialing any destination rejected by allowlist or block_private_networks.
	if err := ValidateDestination(p.policy, host, port); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r, addr)
		return
	}
	p.handleHTTP(w, r, addr)
}

// handleConnect tunnels raw bytes after validating destination host and port.
func (p *egressProxy) handleConnect(w http.ResponseWriter, r *http.Request, addr string) {
	upstream, err := p.dialer.DialContext(r.Context(), "tcp", addr)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "proxy hijacking unavailable", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()
	_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	go func() {
		_, _ = io.Copy(upstream, clientConn)
	}()
	_, _ = io.Copy(clientConn, upstream)
}

// handleHTTP forwards a validated plain HTTP request upstream and relays the response back.
func (p *egressProxy) handleHTTP(w http.ResponseWriter, r *http.Request, addr string) {
	req := r.Clone(r.Context())
	req.RequestURI = ""
	if req.URL.Scheme == "" {
		req.URL.Scheme = "http"
	}
	if req.URL.Host == "" {
		req.URL.Host = addr
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// extractProxyTarget parses hostname and integer port from a CONNECT or HTTP proxy request.
func extractProxyTarget(r *http.Request) (string, int, error) {
	raw := strings.TrimSpace(r.Host)
	if r.URL != nil && r.URL.Host != "" {
		raw = strings.TrimSpace(r.URL.Host)
	}
	if raw == "" {
		return "", 0, fmt.Errorf("missing proxy destination host")
	}
	if host, portStr, err := net.SplitHostPort(raw); err == nil {
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil {
			return "", 0, fmt.Errorf("invalid proxy port %q", portStr)
		}
		return host, port, nil
	}
	defaultPort := 80
	if r.Method == http.MethodConnect || (r.URL != nil && strings.EqualFold(r.URL.Scheme, "https")) {
		defaultPort = 443
	}
	return raw, defaultPort, nil
}
