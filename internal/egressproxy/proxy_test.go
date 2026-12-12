package egressproxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAllowListMatching(t *testing.T) {
	proxy, err := New(Config{AllowedHosts: []string{"github.com", "api.github.com", "GitHub.COM."}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	tests := []struct {
		host string
		want bool
	}{
		{host: "github.com", want: true},
		{host: "GitHub.com", want: true},
		{host: "github.com.", want: true},
		{host: "api.github.com", want: true},
		// A suffix or a prefix that merely contains an allowed name must not
		// match: the allow-list is exact, not "ends with".
		{host: "evilgithub.com", want: false},
		{host: "github.com.evil.net", want: false},
		{host: "sub.github.com", want: false},
		{host: ".github.com", want: false},
		{host: "github.co", want: false},
		{host: "api.github.com.evil.net", want: false},
		{host: "", want: false},
	}

	for _, tt := range tests {
		if got := proxy.hostAllowed(normalizeHost(tt.host)); got != tt.want {
			t.Errorf("host %q allowed = %v, want %v", tt.host, got, tt.want)
		}
	}
}

func TestNewRejectsEmptyAndBroadEntries(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("New with no allowed hosts: want error, got nil")
	}
	for _, host := range []string{"*", "*.github.com", "github.com:443", "https://github.com", "git hub.com"} {
		if _, err := New(Config{AllowedHosts: []string{host}}); err == nil {
			t.Errorf("New with allowed host %q: want error, got nil", host)
		}
	}
}

func TestConnectTunnelsAllowedHost(t *testing.T) {
	dialed := make(chan string, 1)
	proxy, err := New(Config{
		AllowedHosts: []string{"github.com"},
		Dial: func(_ context.Context, address string) (net.Conn, error) {
			dialed <- address
			serverSide, proxySide := net.Pipe()
			go func() {
				_, _ = io.Copy(serverSide, serverSide)
				_ = serverSide.Close()
			}()
			return proxySide, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	conn := dialProxy(t, server.URL)
	defer conn.Close()
	reader := bufio.NewReader(conn)
	writeConnect(t, conn, "github.com:443")

	status, body := readConnectResponse(t, reader)
	if status != http.StatusOK {
		t.Fatalf("CONNECT status = %d, want 200 (body %q)", status, body)
	}
	if got := <-dialed; got != "github.com:443" {
		t.Fatalf("dialed %q, want github.com:443", got)
	}

	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatalf("write tunnel: %v", err)
	}
	got := make([]byte, 4)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(reader, got); err != nil {
		t.Fatalf("read tunnel: %v", err)
	}
	if string(got) != "ping" {
		t.Fatalf("tunnel echoed %q, want %q", got, "ping")
	}
}

func TestConnectRefusesHostNotOnAllowList(t *testing.T) {
	proxy, err := New(Config{
		AllowedHosts: []string{"github.com"},
		Dial: func(context.Context, string) (net.Conn, error) {
			t.Error("the proxy dialed a host it should have refused")
			return nil, fmt.Errorf("unexpected dial")
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	conn := dialProxy(t, server.URL)
	defer conn.Close()
	reader := bufio.NewReader(conn)
	writeConnect(t, conn, "evilgithub.com:443")

	status, body := readConnectResponse(t, reader)
	if status != http.StatusForbidden {
		t.Fatalf("CONNECT status = %d, want 403", status)
	}
	if !strings.Contains(body, "evilgithub.com") || !strings.Contains(body, "not allow-listed") {
		t.Fatalf("403 body = %q, want the host and the reason", body)
	}
}

func TestConnectRefusesUnexpectedPort(t *testing.T) {
	proxy, err := New(Config{AllowedHosts: []string{"github.com"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	conn := dialProxy(t, server.URL)
	defer conn.Close()
	reader := bufio.NewReader(conn)
	writeConnect(t, conn, "github.com:22")

	status, body := readConnectResponse(t, reader)
	if status != http.StatusForbidden {
		t.Fatalf("CONNECT status = %d, want 403", status)
	}
	if !strings.Contains(body, "port 22") {
		t.Fatalf("403 body = %q, want the refused port", body)
	}
}

func TestConnectRequiresHostAndPort(t *testing.T) {
	proxy, err := New(Config{AllowedHosts: []string{"github.com"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	conn := dialProxy(t, server.URL)
	defer conn.Close()
	reader := bufio.NewReader(conn)
	writeConnect(t, conn, "github.com")

	status, body := readConnectResponse(t, reader)
	if status != http.StatusBadRequest {
		t.Fatalf("CONNECT status = %d, want 400", status)
	}
	if !strings.Contains(body, "host:port") {
		t.Fatalf("400 body = %q, want the authority requirement", body)
	}
}

func TestPlainHTTPForwarding(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hello" {
			t.Errorf("backend path = %q, want /hello", r.URL.Path)
		}
		_, _ = io.WriteString(w, "from-backend")
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatalf("parse backend URL: %v", err)
	}

	proxy, err := New(Config{
		AllowedHosts: []string{backendURL.Hostname()},
		HTTPPorts:    []string{backendURL.Port()},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()
	proxyURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	response, err := client.Get(backend.URL + "/hello")
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if response.StatusCode != http.StatusOK || string(body) != "from-backend" {
		t.Fatalf("proxied response = %d %q, want 200 from-backend", response.StatusCode, body)
	}
}

func TestPlainHTTPRefusesHostNotOnAllowList(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the backend was reached through a refused proxy request")
	}))
	defer backend.Close()

	proxy, err := New(Config{AllowedHosts: []string{"github.com"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()
	proxyURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse proxy URL: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	response, err := client.Get(backend.URL)
	if err != nil {
		t.Fatalf("GET through proxy: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", response.StatusCode)
	}
	body, _ := io.ReadAll(response.Body)
	if !strings.Contains(string(body), "not allow-listed") {
		t.Fatalf("403 body = %q, want the reason", body)
	}
}

func TestHealthEndpoint(t *testing.T) {
	proxy, err := New(Config{AllowedHosts: []string{"github.com"}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	response, err := http.Get(server.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
		t.Fatalf("/healthz = %d %q, want 200 ok", response.StatusCode, body)
	}
}

func dialProxy(t *testing.T, serverURL string) net.Conn {
	t.Helper()
	address := strings.TrimPrefix(serverURL, "http://")
	conn, err := net.DialTimeout("tcp", address, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	return conn
}

func writeConnect(t *testing.T, conn net.Conn, authority string) {
	t.Helper()
	_, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", authority, authority)
	if err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
}

// readConnectResponse reads the status line and any body without consuming
// tunnel bytes that follow a 200: the caller keeps using the same reader.
func readConnectResponse(t *testing.T, reader *bufio.Reader) (int, string) {
	t.Helper()
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		t.Fatalf("malformed status line %q", line)
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("parse status %q: %v", fields[1], err)
	}
	contentLength := 0
	for {
		header, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read response header: %v", err)
		}
		if header == "\r\n" || header == "\n" {
			break
		}
		key, value, found := strings.Cut(header, ":")
		if found && strings.EqualFold(strings.TrimSpace(key), "Content-Length") {
			contentLength, err = strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				t.Fatalf("parse Content-Length %q: %v", value, err)
			}
		}
	}
	body := make([]byte, contentLength)
	if contentLength > 0 {
		if _, err := io.ReadFull(reader, body); err != nil {
			t.Fatalf("read response body: %v", err)
		}
	}
	return status, string(body)
}
