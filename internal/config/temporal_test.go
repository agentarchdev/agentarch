package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/client"
)

func clearTemporalTLSEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"TEMPORAL_TLS",
		"TEMPORAL_TLS_SERVER_NAME",
		"TEMPORAL_TLS_CA_FILE",
		"TEMPORAL_TLS_CERT_FILE",
		"TEMPORAL_TLS_KEY_FILE",
		"TEMPORAL_API_KEY",
		"TEMPORAL_API_KEY_FILE",
	} {
		t.Setenv(name, "")
	}
}

type testPKI struct {
	caCert        *x509.Certificate
	caKey         *ecdsa.PrivateKey
	caPEM         []byte
	serverCert    tls.Certificate
	serverCertPEM []byte
	serverKeyPEM  []byte
	clientCert    tls.Certificate
	clientCertPEM []byte
	clientKeyPEM  []byte
}

func newTestPKI(t *testing.T) testPKI {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "agentarch-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	issue := func(cn string, dnsNames []string, ips []net.IP, usages []x509.ExtKeyUsage, serial int64) (tls.Certificate, []byte, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate %s key: %v", cn, err)
		}
		template := &x509.Certificate{
			SerialNumber:          big.NewInt(serial),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             now.Add(-time.Hour),
			NotAfter:              now.Add(time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:           usages,
			BasicConstraintsValid: true,
			DNSNames:              dnsNames,
			IPAddresses:           ips,
		}
		der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
		if err != nil {
			t.Fatalf("create %s certificate: %v", cn, err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			t.Fatalf("marshal %s key: %v", cn, err)
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
		cert, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatalf("parse %s key pair: %v", cn, err)
		}
		return cert, certPEM, keyPEM
	}

	serverCert, serverCertPEM, serverKeyPEM := issue(
		"temporal.test",
		[]string{"temporal.test", "localhost"},
		[]net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
		[]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		2,
	)
	clientCert, clientCertPEM, clientKeyPEM := issue(
		"agentarch-control-plane",
		nil,
		nil,
		[]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		3,
	)
	return testPKI{
		caCert:        caCert,
		caKey:         caKey,
		caPEM:         caPEM,
		serverCert:    serverCert,
		serverCertPEM: serverCertPEM,
		serverKeyPEM:  serverKeyPEM,
		clientCert:    clientCert,
		clientCertPEM: clientCertPEM,
		clientKeyPEM:  clientKeyPEM,
	}
}

func writeTestFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestTemporalTLSFromEnvValidation(t *testing.T) {
	pki := newTestPKI(t)
	other := newTestPKI(t)
	dir := t.TempDir()
	caPath := writeTestFile(t, dir, "ca.crt", pki.caPEM)
	certPath := writeTestFile(t, dir, "tls.crt", pki.clientCertPEM)
	keyPath := writeTestFile(t, dir, "tls.key", pki.clientKeyPEM)
	badCA := writeTestFile(t, dir, "bad-ca.crt", []byte("not a certificate"))
	badCert := writeTestFile(t, dir, "bad.crt", []byte("not a certificate"))
	otherKey := writeTestFile(t, dir, "other.key", other.clientKeyPEM)
	apiKeyFile := writeTestFile(t, dir, "api-key", []byte("file-api-key\n"))
	emptyKeyFile := writeTestFile(t, dir, "empty-key", []byte("  \n"))
	missing := filepath.Join(dir, "missing")

	t.Run("defaults to plaintext without API key", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		cfg, err := TemporalTLSFromEnv()
		if err != nil {
			t.Fatalf("TemporalTLSFromEnv() unexpected error: %v", err)
		}
		if cfg.Enabled || cfg.APIKeyConfigured() || cfg.ClientCertificateConfigured() {
			t.Fatalf("default config = %+v, want all disabled", cfg)
		}
	})

	t.Run("false is accepted", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "false")
		if _, err := TemporalTLSFromEnv(); err != nil {
			t.Fatalf("TemporalTLSFromEnv() unexpected error: %v", err)
		}
	})

	t.Run("invalid boolean names TEMPORAL_TLS", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "yes")
		_, err := TemporalTLSFromEnv()
		if err == nil || !strings.Contains(err.Error(), "TEMPORAL_TLS") {
			t.Fatalf("error = %v, want error naming TEMPORAL_TLS", err)
		}
	})

	t.Run("certificate and key must be set together", func(t *testing.T) {
		for _, tt := range []struct {
			name     string
			certFile string
			keyFile  string
		}{
			{name: "cert only", certFile: certPath},
			{name: "key only", keyFile: keyPath},
		} {
			t.Run(tt.name, func(t *testing.T) {
				clearTemporalTLSEnv(t)
				t.Setenv("TEMPORAL_TLS", "true")
				t.Setenv("TEMPORAL_TLS_CERT_FILE", tt.certFile)
				t.Setenv("TEMPORAL_TLS_KEY_FILE", tt.keyFile)
				_, err := TemporalTLSFromEnv()
				if err == nil {
					t.Fatal("TemporalTLSFromEnv() accepted a half-configured mTLS pair")
				}
				for _, want := range []string{"TEMPORAL_TLS_CERT_FILE", "TEMPORAL_TLS_KEY_FILE"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q does not name %s", err, want)
					}
				}
			})
		}
	})

	t.Run("TLS fields require TEMPORAL_TLS=true", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS_SERVER_NAME", "temporal.example")
		_, err := TemporalTLSFromEnv()
		if err == nil || !strings.Contains(err.Error(), "TEMPORAL_TLS") {
			t.Fatalf("error = %v, want error naming TEMPORAL_TLS", err)
		}
	})

	t.Run("missing CA file names TEMPORAL_TLS_CA_FILE", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "true")
		t.Setenv("TEMPORAL_TLS_CA_FILE", missing)
		_, err := TemporalTLSFromEnv()
		if err == nil || !strings.Contains(err.Error(), "TEMPORAL_TLS_CA_FILE") {
			t.Fatalf("error = %v, want error naming TEMPORAL_TLS_CA_FILE", err)
		}
	})

	t.Run("invalid CA file names TEMPORAL_TLS_CA_FILE", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "true")
		t.Setenv("TEMPORAL_TLS_CA_FILE", badCA)
		_, err := TemporalTLSFromEnv()
		if err == nil || !strings.Contains(err.Error(), "TEMPORAL_TLS_CA_FILE") {
			t.Fatalf("error = %v, want error naming TEMPORAL_TLS_CA_FILE", err)
		}
	})

	t.Run("missing certificate file names TEMPORAL_TLS_CERT_FILE", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "true")
		t.Setenv("TEMPORAL_TLS_CERT_FILE", missing)
		t.Setenv("TEMPORAL_TLS_KEY_FILE", keyPath)
		_, err := TemporalTLSFromEnv()
		if err == nil || !strings.Contains(err.Error(), "TEMPORAL_TLS_CERT_FILE") {
			t.Fatalf("error = %v, want error naming TEMPORAL_TLS_CERT_FILE", err)
		}
	})

	t.Run("invalid certificate and key pair names both", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "true")
		t.Setenv("TEMPORAL_TLS_CERT_FILE", badCert)
		t.Setenv("TEMPORAL_TLS_KEY_FILE", keyPath)
		_, err := TemporalTLSFromEnv()
		if err == nil {
			t.Fatal("TemporalTLSFromEnv() accepted an invalid certificate")
		}
		for _, want := range []string{"TEMPORAL_TLS_CERT_FILE", "TEMPORAL_TLS_KEY_FILE"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not name %s", err, want)
			}
		}
	})

	t.Run("mismatched key pair names both without key material", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "true")
		t.Setenv("TEMPORAL_TLS_CERT_FILE", certPath)
		t.Setenv("TEMPORAL_TLS_KEY_FILE", otherKey)
		_, err := TemporalTLSFromEnv()
		if err == nil {
			t.Fatal("TemporalTLSFromEnv() accepted a mismatched key pair")
		}
		for _, want := range []string{"TEMPORAL_TLS_CERT_FILE", "TEMPORAL_TLS_KEY_FILE"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not name %s", err, want)
			}
		}
	})

	t.Run("valid TLS, mTLS, server name, and direct API key", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "true")
		t.Setenv("TEMPORAL_TLS_SERVER_NAME", "temporal.example")
		t.Setenv("TEMPORAL_TLS_CA_FILE", caPath)
		t.Setenv("TEMPORAL_TLS_CERT_FILE", certPath)
		t.Setenv("TEMPORAL_TLS_KEY_FILE", keyPath)
		t.Setenv("TEMPORAL_API_KEY", "direct-api-key")
		cfg, err := TemporalTLSFromEnv()
		if err != nil {
			t.Fatalf("TemporalTLSFromEnv() unexpected error: %v", err)
		}
		if !cfg.Enabled || !cfg.APIKeyConfigured() || !cfg.ClientCertificateConfigured() {
			t.Fatalf("config = %+v, want TLS, API key, and client cert configured", cfg)
		}
		if cfg.ServerName != "temporal.example" {
			t.Fatalf("ServerName = %q", cfg.ServerName)
		}
	})

	t.Run("API key file is supported", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "true")
		t.Setenv("TEMPORAL_API_KEY_FILE", apiKeyFile)
		cfg, err := TemporalTLSFromEnv()
		if err != nil {
			t.Fatalf("TemporalTLSFromEnv() unexpected error: %v", err)
		}
		if cfg.apiKey != "file-api-key" {
			t.Fatalf("loaded API key did not trim the file newline")
		}
	})

	t.Run("both API key env and file are rejected", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_API_KEY", "direct-api-key")
		t.Setenv("TEMPORAL_API_KEY_FILE", apiKeyFile)
		_, err := TemporalTLSFromEnv()
		if err == nil {
			t.Fatal("TemporalTLSFromEnv() accepted both API key sources")
		}
		for _, want := range []string{"TEMPORAL_API_KEY", "TEMPORAL_API_KEY_FILE"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not name %s", err, want)
			}
		}
	})

	t.Run("missing API key file names TEMPORAL_API_KEY_FILE", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_API_KEY_FILE", missing)
		_, err := TemporalTLSFromEnv()
		if err == nil || !strings.Contains(err.Error(), "TEMPORAL_API_KEY_FILE") {
			t.Fatalf("error = %v, want error naming TEMPORAL_API_KEY_FILE", err)
		}
	})

	t.Run("empty API key file names TEMPORAL_API_KEY_FILE", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_API_KEY_FILE", emptyKeyFile)
		_, err := TemporalTLSFromEnv()
		if err == nil || !strings.Contains(err.Error(), "TEMPORAL_API_KEY_FILE") {
			t.Fatalf("error = %v, want error naming TEMPORAL_API_KEY_FILE", err)
		}
	})

	t.Run("whitespace in API key is rejected without echoing", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		const secret = "do-not-print-this-key"
		t.Setenv("TEMPORAL_API_KEY", secret+" extra")
		_, err := TemporalTLSFromEnv()
		if err == nil {
			t.Fatal("TemporalTLSFromEnv() accepted an API key with whitespace")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error echoed the API key: %v", err)
		}
		if !strings.Contains(err.Error(), "TEMPORAL_API_KEY") {
			t.Fatalf("error %q does not name TEMPORAL_API_KEY", err)
		}
	})
}

func TestTemporalClientOptions(t *testing.T) {
	pki := newTestPKI(t)
	dir := t.TempDir()
	caPath := writeTestFile(t, dir, "ca.crt", pki.caPEM)
	certPath := writeTestFile(t, dir, "tls.crt", pki.clientCertPEM)
	keyPath := writeTestFile(t, dir, "tls.key", pki.clientKeyPEM)

	load := func(t *testing.T, env map[string]string) TemporalTLS {
		t.Helper()
		clearTemporalTLSEnv(t)
		for name, value := range env {
			t.Setenv(name, value)
		}
		cfg, err := TemporalTLSFromEnv()
		if err != nil {
			t.Fatalf("TemporalTLSFromEnv() unexpected error: %v", err)
		}
		return cfg
	}

	t.Run("plaintext leaves connection TLS and credentials nil", func(t *testing.T) {
		cfg := load(t, nil)
		opts, err := cfg.ClientOptions("temporal-frontend:7233", "default")
		if err != nil {
			t.Fatalf("ClientOptions() unexpected error: %v", err)
		}
		if opts.HostPort != "temporal-frontend:7233" || opts.Namespace != "default" {
			t.Fatalf("HostPort/Namespace = %q/%q", opts.HostPort, opts.Namespace)
		}
		if opts.ConnectionOptions.TLS != nil {
			t.Fatal("ConnectionOptions.TLS is non-nil for plaintext config")
		}
		if opts.Credentials != nil {
			t.Fatal("Credentials is non-nil without an API key")
		}
	})

	t.Run("TLS without CA file uses system roots and server name", func(t *testing.T) {
		cfg := load(t, map[string]string{
			"TEMPORAL_TLS":             "true",
			"TEMPORAL_TLS_SERVER_NAME": "temporal.example",
		})
		opts, err := cfg.ClientOptions("temporal.example:7233", "default")
		if err != nil {
			t.Fatalf("ClientOptions() unexpected error: %v", err)
		}
		tlsConfig := opts.ConnectionOptions.TLS
		if tlsConfig == nil {
			t.Fatal("ConnectionOptions.TLS is nil with TEMPORAL_TLS=true")
		}
		if tlsConfig.MinVersion != tls.VersionTLS12 {
			t.Fatalf("MinVersion = %x, want TLS 1.2", tlsConfig.MinVersion)
		}
		if tlsConfig.ServerName != "temporal.example" {
			t.Fatalf("ServerName = %q", tlsConfig.ServerName)
		}
		if tlsConfig.RootCAs != nil {
			t.Fatal("RootCAs is non-nil without TEMPORAL_TLS_CA_FILE; system roots should apply")
		}
		if len(tlsConfig.Certificates) != 0 {
			t.Fatal("Certificates configured without cert/key env")
		}
	})

	t.Run("CA file is added to roots and mTLS certificate is loaded", func(t *testing.T) {
		cfg := load(t, map[string]string{
			"TEMPORAL_TLS":             "true",
			"TEMPORAL_TLS_SERVER_NAME": "temporal.test",
			"TEMPORAL_TLS_CA_FILE":     caPath,
			"TEMPORAL_TLS_CERT_FILE":   certPath,
			"TEMPORAL_TLS_KEY_FILE":    keyPath,
		})
		opts, err := cfg.ClientOptions("temporal.test:7233", "default")
		if err != nil {
			t.Fatalf("ClientOptions() unexpected error: %v", err)
		}
		tlsConfig := opts.ConnectionOptions.TLS
		if tlsConfig == nil || tlsConfig.RootCAs == nil {
			t.Fatal("ConnectionOptions.TLS/RootCAs is nil with TEMPORAL_TLS_CA_FILE set")
		}
		leaf, err := x509.ParseCertificate(pki.serverCert.Certificate[0])
		if err != nil {
			t.Fatalf("parse server cert: %v", err)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{
			Roots:     tlsConfig.RootCAs,
			DNSName:   "temporal.test",
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err != nil {
			t.Fatalf("server certificate does not verify against RootCAs: %v", err)
		}
		if len(tlsConfig.Certificates) != 1 {
			t.Fatalf("Certificates = %d, want 1", len(tlsConfig.Certificates))
		}
		if opts.Credentials != nil {
			t.Fatal("Credentials is non-nil without an API key")
		}
	})

	t.Run("API key and mTLS coexist", func(t *testing.T) {
		cfg := load(t, map[string]string{
			"TEMPORAL_TLS":           "true",
			"TEMPORAL_TLS_CA_FILE":   caPath,
			"TEMPORAL_TLS_CERT_FILE": certPath,
			"TEMPORAL_TLS_KEY_FILE":  keyPath,
			"TEMPORAL_API_KEY":       "test-api-key",
		})
		opts, err := cfg.ClientOptions("temporal.test:7233", "default")
		if err != nil {
			t.Fatalf("ClientOptions() unexpected error: %v", err)
		}
		if opts.Credentials == nil {
			t.Fatal("Credentials is nil with TEMPORAL_API_KEY set")
		}
		if opts.ConnectionOptions.TLS == nil || len(opts.ConnectionOptions.TLS.Certificates) != 1 {
			t.Fatal("mTLS certificate missing when API key and mTLS coexist")
		}
		// NewLazyClient must accept the combined options without connecting.
		temporalClient, err := client.NewLazyClient(opts)
		if err != nil {
			t.Fatalf("NewLazyClient() rejected options: %v", err)
		}
		temporalClient.Close()
	})

	t.Run("API key without TEMPORAL_TLS still supplies credentials", func(t *testing.T) {
		cfg := load(t, map[string]string{
			"TEMPORAL_API_KEY": "test-api-key",
		})
		opts, err := cfg.ClientOptions("temporal.test:7233", "default")
		if err != nil {
			t.Fatalf("ClientOptions() unexpected error: %v", err)
		}
		if opts.Credentials == nil {
			t.Fatal("Credentials is nil with TEMPORAL_API_KEY set")
		}
		if opts.ConnectionOptions.TLS != nil {
			t.Fatal("ConnectionOptions.TLS should stay nil so the SDK's API-key TLS default applies")
		}
		temporalClient, err := client.NewLazyClient(opts)
		if err != nil {
			t.Fatalf("NewLazyClient() rejected options: %v", err)
		}
		temporalClient.Close()
	})
}

func startTLSHandshakeServer(t *testing.T, tlsConfig *tls.Config) (string, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	tlsListener := tls.NewListener(listener, tlsConfig)
	addr := listener.Addr().String()
	errCh := make(chan error, 1)
	go func() {
		defer listener.Close()
		conn, err := tlsListener.Accept()
		if err != nil {
			errCh <- err
			return
		}
		defer conn.Close()
		errCh <- conn.(*tls.Conn).Handshake()
	}()
	return addr, errCh
}

func TestTemporalTLSHandshakeWithGeneratedCertificates(t *testing.T) {
	pki := newTestPKI(t)
	other := newTestPKI(t)
	dir := t.TempDir()
	caPath := writeTestFile(t, dir, "ca.crt", pki.caPEM)
	otherCAPath := writeTestFile(t, dir, "other-ca.crt", other.caPEM)
	certPath := writeTestFile(t, dir, "tls.crt", pki.clientCertPEM)
	keyPath := writeTestFile(t, dir, "tls.key", pki.clientKeyPEM)

	serverRoots := x509.NewCertPool()
	serverRoots.AddCert(pki.caCert)
	serverTLS := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{pki.serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    serverRoots,
	}

	t.Run("mTLS handshake succeeds", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "true")
		t.Setenv("TEMPORAL_TLS_SERVER_NAME", "temporal.test")
		t.Setenv("TEMPORAL_TLS_CA_FILE", caPath)
		t.Setenv("TEMPORAL_TLS_CERT_FILE", certPath)
		t.Setenv("TEMPORAL_TLS_KEY_FILE", keyPath)
		cfg, err := TemporalTLSFromEnv()
		if err != nil {
			t.Fatalf("TemporalTLSFromEnv(): %v", err)
		}
		opts, err := cfg.ClientOptions("temporal.test:7233", "default")
		if err != nil {
			t.Fatalf("ClientOptions(): %v", err)
		}
		if opts.ConnectionOptions.TLS == nil {
			t.Fatal("TLS config is nil")
		}
		addr, serverErr := startTLSHandshakeServer(t, serverTLS)
		conn, err := tls.DialWithDialer(
			&net.Dialer{Timeout: 5 * time.Second},
			"tcp",
			addr,
			opts.ConnectionOptions.TLS.Clone(),
		)
		if err != nil {
			t.Fatalf("mTLS handshake failed: %v", err)
		}
		state := conn.ConnectionState()
		conn.Close()
		if len(state.PeerCertificates) == 0 {
			t.Fatal("handshake exposed no server certificate")
		}
		select {
		case err := <-serverErr:
			if err != nil {
				t.Fatalf("server-side mTLS handshake failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("server did not finish handshake")
		}
	})

	t.Run("wrong CA fails the handshake", func(t *testing.T) {
		clearTemporalTLSEnv(t)
		t.Setenv("TEMPORAL_TLS", "true")
		t.Setenv("TEMPORAL_TLS_SERVER_NAME", "temporal.test")
		t.Setenv("TEMPORAL_TLS_CA_FILE", otherCAPath)
		t.Setenv("TEMPORAL_TLS_CERT_FILE", certPath)
		t.Setenv("TEMPORAL_TLS_KEY_FILE", keyPath)
		cfg, err := TemporalTLSFromEnv()
		if err != nil {
			t.Fatalf("TemporalTLSFromEnv(): %v", err)
		}
		opts, err := cfg.ClientOptions("temporal.test:7233", "default")
		if err != nil {
			t.Fatalf("ClientOptions(): %v", err)
		}
		addr, serverErr := startTLSHandshakeServer(t, serverTLS)
		conn, err := tls.DialWithDialer(
			&net.Dialer{Timeout: 5 * time.Second},
			"tcp",
			addr,
			opts.ConnectionOptions.TLS.Clone(),
		)
		if err == nil {
			conn.Close()
			t.Fatal("handshake succeeded with an unrelated CA")
		}
		select {
		case <-serverErr:
		case <-time.After(5 * time.Second):
			t.Fatal("server did not finish failed handshake")
		}
	})
}

// TestSystemRootsHonorSSLCertFile confirms Go's standard TLS roots trust a CA
// supplied through SSL_CERT_FILE, both for an HTTPS HTTP client and for a
// Temporal TLS config that leaves RootCAs nil (system roots). The check runs
// in a child process because Go caches the loaded system roots per process.
func TestSystemRootsHonorSSLCertFile(t *testing.T) {
	if os.Getenv("AGENTARCH_TEST_SSL_TRUST_CHILD") == "1" {
		target := os.Getenv("AGENTARCH_TEST_SSL_TRUST_URL")
		httpClient := &http.Client{Timeout: 5 * time.Second}
		resp, err := httpClient.Get(target)
		if err != nil {
			t.Fatalf("HTTPS GET with SSL_CERT_FILE failed: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("HTTPS GET status = %d, want 200", resp.StatusCode)
		}

		cfg := TemporalTLS{Enabled: true}
		opts, err := cfg.ClientOptions("temporal.test:7233", "default")
		if err != nil {
			t.Fatalf("ClientOptions(): %v", err)
		}
		if opts.ConnectionOptions.TLS == nil || opts.ConnectionOptions.TLS.RootCAs != nil {
			t.Fatal("expected Temporal TLS config with nil RootCAs (system roots)")
		}
		parsed, err := url.Parse(target)
		if err != nil {
			t.Fatalf("parse target URL: %v", err)
		}
		conn, err := tls.DialWithDialer(
			&net.Dialer{Timeout: 5 * time.Second},
			"tcp",
			parsed.Host,
			opts.ConnectionOptions.TLS,
		)
		if err != nil {
			t.Fatalf("TLS dial with system roots from SSL_CERT_FILE failed: %v", err)
		}
		conn.Close()
		return
	}

	pki := newTestPKI(t)
	dir := t.TempDir()
	caPath := writeTestFile(t, dir, "ca-bundle.crt", pki.caPEM)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{pki.serverCert},
	}
	server.StartTLS()
	defer server.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestSystemRootsHonorSSLCertFile$")
	cmd.Env = append(os.Environ(),
		"AGENTARCH_TEST_SSL_TRUST_CHILD=1",
		"AGENTARCH_TEST_SSL_TRUST_URL="+server.URL,
		"SSL_CERT_FILE="+caPath,
		"SSL_CERT_DIR=",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child SSL_CERT_FILE check failed: %v\n%s", err, out)
	}
}
