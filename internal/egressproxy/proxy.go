// Package egressproxy is the run pod's only path to the internet.
//
// A coding run holds a repository write token and runs model-generated
// commands, so the platform promises it reaches only GitHub (and the Go module
// proxy the harness needs). A NetworkPolicy cannot match a hostname, so it
// narrows the pod to this proxy and the proxy decides which hosts are
// reachable.
//
// The proxy accepts HTTP CONNECT and forwards the tunnel byte for byte: it
// never terminates TLS, so a token or a request body never reaches it in the
// clear. A plain HTTP request is forwarded for completeness. Every request
// whose host is not on the allow-list is refused with a 403 that names the
// host, so a failing run says why and not just "connection refused".
package egressproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	defaultDialTimeout = 10 * time.Second
	// maxHeaderBytes bounds a proxy request header. A CONNECT authority is
	// short; anything larger is not a client this platform runs.
	maxHeaderBytes = 16 << 10
)

// DialFunc opens the upstream connection. It is injectable so the tests can
// assert what the proxy dials without binding a port.
type DialFunc func(ctx context.Context, address string) (net.Conn, error)

// Config is the proxy's wiring.
type Config struct {
	// AllowedHosts is the closed set of hostnames the proxy forwards to. A
	// host matches exactly; a subdomain or a suffix that merely ends in an
	// allowed name does not.
	AllowedHosts []string
	// ConnectPorts are the only ports a CONNECT tunnel may name. Empty uses
	// 443, the port every HTTPS client sends.
	ConnectPorts []string
	// HTTPPorts are the only ports a plain HTTP request may name. Empty uses
	// 80.
	HTTPPorts []string
	// DialTimeout bounds the upstream connect. Zero uses 10s.
	DialTimeout time.Duration
	// Dial is injectable for tests. Nil dials the address over TCP.
	Dial DialFunc
	// Logger receives one line per decision. Nil discards them.
	Logger *log.Logger
}

// Proxy is an http.Handler that forwards allow-listed hosts and refuses the
// rest.
type Proxy struct {
	allowed      map[string]struct{}
	connectPorts map[string]struct{}
	httpPorts    map[string]struct{}
	dialTimeout  time.Duration
	dial         DialFunc
	transport    *http.Transport
	logger       *log.Logger
}

// New validates the configuration and returns a Proxy.
func New(cfg Config) (*Proxy, error) {
	allowed, err := normalizeHosts(cfg.AllowedHosts)
	if err != nil {
		return nil, err
	}
	if len(allowed) == 0 {
		// Fail closed: an empty allow-list would otherwise become "allow
		// everything", the opposite of the platform's promise.
		return nil, errors.New("egressproxy: at least one allowed host is required")
	}
	connectPorts, err := normalizePorts(cfg.ConnectPorts, "443")
	if err != nil {
		return nil, err
	}
	httpPorts, err := normalizePorts(cfg.HTTPPorts, "80")
	if err != nil {
		return nil, err
	}
	timeout := cfg.DialTimeout
	if timeout <= 0 {
		timeout = defaultDialTimeout
	}
	dial := cfg.Dial
	if dial == nil {
		dialer := &net.Dialer{Timeout: timeout}
		dial = func(ctx context.Context, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", address)
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	proxy := &Proxy{
		allowed:      allowed,
		connectPorts: connectPorts,
		httpPorts:    httpPorts,
		dialTimeout:  timeout,
		dial:         dial,
		logger:       logger,
	}
	proxy.transport = &http.Transport{
		// Never re-enter the proxy: this process's own environment may name
		// it in HTTPS_PROXY while a run pod does.
		Proxy:                 nil,
		DialContext:           func(ctx context.Context, _, address string) (net.Conn, error) { return dial(ctx, address) },
		MaxIdleConns:          16,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   timeout,
		ExpectContinueTimeout: time.Second,
	}
	return proxy, nil
}

// ServeHTTP dispatches CONNECT tunnels, plain HTTP forwarding, and the local
// health endpoint.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.serveConnect(w, r)
		return
	}
	if !r.URL.IsAbs() {
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "ok")
			return
		}
		http.Error(w, "egress proxy: the request must use an absolute URL or CONNECT", http.StatusBadRequest)
		return
	}
	p.serveHTTP(w, r)
}

// serveConnect validates the authority and pipes the tunnel.
func (p *Proxy) serveConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		p.deny(w, r.Host, http.StatusBadRequest, "CONNECT requires a host:port authority")
		return
	}
	host = normalizeHost(host)
	if !p.hostAllowed(host) {
		p.deny(w, r.Host, http.StatusForbidden, fmt.Sprintf("host %q is not allow-listed", host))
		return
	}
	if _, ok := p.connectPorts[port]; !ok {
		p.deny(w, r.Host, http.StatusForbidden, fmt.Sprintf("port %s is not allowed; only %s", port, joinKeys(p.connectPorts)))
		return
	}

	upstream, err := p.dial(r.Context(), net.JoinHostPort(host, port))
	if err != nil {
		p.logf("CONNECT %s allowed but upstream dial failed: %v", r.Host, err)
		http.Error(w, "egress proxy: upstream connection failed", http.StatusBadGateway)
		return
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "egress proxy: connection cannot be tunneled", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = upstream.Close()
		_ = client.Close()
		return
	}
	p.logf("CONNECT %s allowed", r.Host)

	// buffered.Reader may already hold the first tunnel bytes (a TLS
	// ClientHello often arrives with the CONNECT), so it feeds the upstream
	// side rather than reading the connection directly.
	finished := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, buffered.Reader)
		finished <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		finished <- struct{}{}
	}()
	<-finished
	_ = client.Close()
	_ = upstream.Close()
	<-finished
}

// serveHTTP forwards a plain HTTP request. HTTPS never reaches this path: a
// client sends CONNECT instead.
func (p *Proxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Scheme != "http" {
		p.deny(w, r.URL.String(), http.StatusBadRequest, "only http:// requests may be forwarded without CONNECT")
		return
	}
	if r.URL.User != nil {
		p.deny(w, r.URL.Host, http.StatusBadRequest, "credentials in the request URL are not accepted")
		return
	}
	host := normalizeHost(r.URL.Hostname())
	if host == "" {
		p.deny(w, r.URL.String(), http.StatusBadRequest, "the request URL has no host")
		return
	}
	if !p.hostAllowed(host) {
		p.deny(w, r.URL.Host, http.StatusForbidden, fmt.Sprintf("host %q is not allow-listed", host))
		return
	}
	port := r.URL.Port()
	if port == "" {
		port = "80"
	}
	if _, ok := p.httpPorts[port]; !ok {
		p.deny(w, r.URL.Host, http.StatusForbidden, fmt.Sprintf("port %s is not allowed; only %s", port, joinKeys(p.httpPorts)))
		return
	}

	outbound := r.Clone(r.Context())
	outbound.RequestURI = ""
	outbound.Header = r.Header.Clone()
	outbound.Header.Del("Proxy-Authorization")
	outbound.Header.Del("Proxy-Connection")
	outbound.URL.Host = net.JoinHostPort(host, port)

	p.logf("%s %s allowed", r.Method, host)
	response, err := p.transport.RoundTrip(outbound)
	if err != nil {
		p.logf("%s %s upstream failed: %v", r.Method, host, err)
		http.Error(w, "egress proxy: upstream request failed", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	copyHeader(w.Header(), response.Header)
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

// deny writes a clear 403 (or 400) and logs the host. The body names the host
// so the run log explains the refusal.
func (p *Proxy) deny(w http.ResponseWriter, host string, status int, reason string) {
	p.logf("denied %s: %s", host, reason)
	http.Error(w, "egress proxy: "+reason, status)
}

func (p *Proxy) logf(format string, args ...any) {
	p.logger.Printf(format, args...)
}

func (p *Proxy) hostAllowed(host string) bool {
	_, ok := p.allowed[host]
	return ok
}

// normalizeHosts validates the allow-list and returns it as a set. An entry
// with whitespace, a path, a port, or a wildcard is refused: the list names
// hosts only, and a typo must not turn into a broader match.
func normalizeHosts(raw []string) (map[string]struct{}, error) {
	allowed := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		host := normalizeHost(entry)
		switch {
		case host == "":
			continue
		case strings.ContainsAny(host, "*/ :"):
			return nil, fmt.Errorf("egressproxy: invalid allowed host %q: name a bare hostname", entry)
		}
		allowed[host] = struct{}{}
	}
	return allowed, nil
}

// normalizePorts validates numeric ports and returns them as a set.
func normalizePorts(raw []string, fallback string) (map[string]struct{}, error) {
	if len(raw) == 0 {
		raw = []string{fallback}
	}
	ports := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		port := strings.TrimSpace(entry)
		if port == "" {
			continue
		}
		if _, err := net.LookupPort("tcp", port); err != nil {
			return nil, fmt.Errorf("egressproxy: invalid port %q", entry)
		}
		ports[port] = struct{}{}
	}
	if len(ports) == 0 {
		return nil, errors.New("egressproxy: at least one port is required")
	}
	return ports, nil
}

// normalizeHost lowercases a host and removes the root-label dot. Exact
// comparison after this is the whole matching rule: "evilgithub.com",
// "github.com.evil.net", and "sub.github.com" all stay unmatched.
func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}

func joinKeys(set map[string]struct{}) string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	// The sets are tiny; a stable-ish order keeps the log readable.
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return strings.Join(keys, ",")
}

func copyHeader(dst, src http.Header) {
	for key, values := range src {
		if isHopByHop(key) {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func isHopByHop(key string) bool {
	switch http.CanonicalHeaderKey(key) {
	case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	}
	return false
}
