package config

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"

	"go.temporal.io/sdk/client"
)

// TemporalTLS holds the Temporal client's TLS, mTLS, and API-key settings.
// File contents and the API key are kept unexported so a caller cannot
// accidentally log them; APIKeyConfigured reports presence without the value.
type TemporalTLS struct {
	// Enabled is TEMPORAL_TLS. When true, the client builds a TLS config from
	// ServerName, CAFile, and the mTLS pair even when APIKey is unset.
	Enabled bool
	// ServerName is TEMPORAL_TLS_SERVER_NAME, the expected TLS server name.
	ServerName string
	// CAFile, CertFile, and KeyFile are the configured file paths.
	CAFile   string
	CertFile string
	KeyFile  string

	caPEM   []byte
	certPEM []byte
	keyPEM  []byte
	apiKey  string
}

// APIKeyConfigured reports whether an API key was configured without exposing
// its value.
func (t TemporalTLS) APIKeyConfigured() bool { return t.apiKey != "" }

// ClientCertificateConfigured reports whether an mTLS client certificate was
// configured.
func (t TemporalTLS) ClientCertificateConfigured() bool {
	return len(t.certPEM) > 0
}

// TemporalTLSFromEnv reads and validates the Temporal TLS/mTLS/API-key
// environment. Validation is strict and every error names the environment
// variable that must be fixed; credential values are never included.
func TemporalTLSFromEnv() (TemporalTLS, error) {
	var cfg TemporalTLS

	tlsRaw := strings.TrimSpace(os.Getenv("TEMPORAL_TLS"))
	switch strings.ToLower(tlsRaw) {
	case "", "false":
	case "true":
		cfg.Enabled = true
	default:
		return TemporalTLS{}, fmt.Errorf("invalid TEMPORAL_TLS %q: must be true or false", tlsRaw)
	}

	cfg.ServerName = strings.TrimSpace(os.Getenv("TEMPORAL_TLS_SERVER_NAME"))
	if strings.ContainsAny(cfg.ServerName, " \t\r\n") {
		return TemporalTLS{}, fmt.Errorf(
			"invalid TEMPORAL_TLS_SERVER_NAME %q: must not contain whitespace", cfg.ServerName,
		)
	}
	cfg.CAFile = strings.TrimSpace(os.Getenv("TEMPORAL_TLS_CA_FILE"))
	cfg.CertFile = strings.TrimSpace(os.Getenv("TEMPORAL_TLS_CERT_FILE"))
	cfg.KeyFile = strings.TrimSpace(os.Getenv("TEMPORAL_TLS_KEY_FILE"))

	if (cfg.CertFile == "") != (cfg.KeyFile == "") {
		return TemporalTLS{}, fmt.Errorf(
			"TEMPORAL_TLS_CERT_FILE and TEMPORAL_TLS_KEY_FILE must be set together",
		)
	}
	if !cfg.Enabled && (cfg.ServerName != "" || cfg.CAFile != "" || cfg.CertFile != "" || cfg.KeyFile != "") {
		return TemporalTLS{}, fmt.Errorf(
			"TEMPORAL_TLS must be true when TEMPORAL_TLS_SERVER_NAME, TEMPORAL_TLS_CA_FILE, TEMPORAL_TLS_CERT_FILE, or TEMPORAL_TLS_KEY_FILE is set",
		)
	}

	if cfg.CAFile != "" {
		pemBytes, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return TemporalTLS{}, fmt.Errorf("read TEMPORAL_TLS_CA_FILE %q: %w", cfg.CAFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return TemporalTLS{}, fmt.Errorf(
				"TEMPORAL_TLS_CA_FILE %q does not contain a valid PEM certificate", cfg.CAFile,
			)
		}
		cfg.caPEM = pemBytes
	}
	if cfg.CertFile != "" {
		certPEM, err := os.ReadFile(cfg.CertFile)
		if err != nil {
			return TemporalTLS{}, fmt.Errorf("read TEMPORAL_TLS_CERT_FILE %q: %w", cfg.CertFile, err)
		}
		keyPEM, err := os.ReadFile(cfg.KeyFile)
		if err != nil {
			return TemporalTLS{}, fmt.Errorf("read TEMPORAL_TLS_KEY_FILE %q: %w", cfg.KeyFile, err)
		}
		if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
			return TemporalTLS{}, fmt.Errorf(
				"load Temporal client certificate from TEMPORAL_TLS_CERT_FILE %q and TEMPORAL_TLS_KEY_FILE %q: %w",
				cfg.CertFile, cfg.KeyFile, err,
			)
		}
		cfg.certPEM, cfg.keyPEM = certPEM, keyPEM
	}

	apiKey := os.Getenv("TEMPORAL_API_KEY")
	apiKeyFile := strings.TrimSpace(os.Getenv("TEMPORAL_API_KEY_FILE"))
	if apiKey != "" && apiKeyFile != "" {
		return TemporalTLS{}, fmt.Errorf(
			"set only one of TEMPORAL_API_KEY and TEMPORAL_API_KEY_FILE",
		)
	}
	apiKeySource := "TEMPORAL_API_KEY"
	if apiKeyFile != "" {
		apiKeySource = "TEMPORAL_API_KEY_FILE"
		data, err := os.ReadFile(apiKeyFile)
		if err != nil {
			return TemporalTLS{}, fmt.Errorf("read TEMPORAL_API_KEY_FILE %q: %w", apiKeyFile, err)
		}
		apiKey = strings.TrimSpace(string(data))
		if apiKey == "" {
			return TemporalTLS{}, fmt.Errorf("TEMPORAL_API_KEY_FILE %q is empty", apiKeyFile)
		}
	}
	if apiKey != "" {
		if strings.ContainsAny(apiKey, " \t\r\n") {
			// Never echo the value: it is a credential.
			return TemporalTLS{}, fmt.Errorf("invalid %s: must not contain whitespace", apiKeySource)
		}
		cfg.apiKey = apiKey
	}
	return cfg, nil
}

// ClientOptions constructs the Temporal SDK client options for the configured
// TLS, mTLS, and API key. Without TEMPORAL_TLS_CA_FILE the TLS config leaves
// RootCAs nil, so the Go standard library's system roots apply and honor
// SSL_CERT_FILE/SSL_CERT_DIR (including a mounted CA bundle). With a CA file
// the configured certificates are appended to the system pool. An API key is
// supplied through client API-key credentials and may coexist with mTLS.
func (t TemporalTLS) ClientOptions(hostPort, namespace string) (client.Options, error) {
	opts := client.Options{HostPort: hostPort, Namespace: namespace}
	if t.Enabled {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
		if t.ServerName != "" {
			tlsConfig.ServerName = t.ServerName
		}
		if t.CAFile != "" {
			caPEM := t.caPEM
			if len(caPEM) == 0 {
				data, err := os.ReadFile(t.CAFile)
				if err != nil {
					return client.Options{}, fmt.Errorf("read TEMPORAL_TLS_CA_FILE %q: %w", t.CAFile, err)
				}
				caPEM = data
			}
			roots, err := x509.SystemCertPool()
			if err != nil || roots == nil {
				roots = x509.NewCertPool()
			}
			if !roots.AppendCertsFromPEM(caPEM) {
				return client.Options{}, fmt.Errorf(
					"TEMPORAL_TLS_CA_FILE %q does not contain a valid PEM certificate", t.CAFile,
				)
			}
			tlsConfig.RootCAs = roots
		}
		if t.CertFile != "" || t.KeyFile != "" {
			certPEM, keyPEM := t.certPEM, t.keyPEM
			if len(certPEM) == 0 || len(keyPEM) == 0 {
				if t.CertFile == "" || t.KeyFile == "" {
					return client.Options{}, fmt.Errorf(
						"TEMPORAL_TLS_CERT_FILE and TEMPORAL_TLS_KEY_FILE must be set together",
					)
				}
				var err error
				certPEM, err = os.ReadFile(t.CertFile)
				if err != nil {
					return client.Options{}, fmt.Errorf("read TEMPORAL_TLS_CERT_FILE %q: %w", t.CertFile, err)
				}
				keyPEM, err = os.ReadFile(t.KeyFile)
				if err != nil {
					return client.Options{}, fmt.Errorf("read TEMPORAL_TLS_KEY_FILE %q: %w", t.KeyFile, err)
				}
			}
			cert, err := tls.X509KeyPair(certPEM, keyPEM)
			if err != nil {
				return client.Options{}, fmt.Errorf(
					"load Temporal client certificate from TEMPORAL_TLS_CERT_FILE %q and TEMPORAL_TLS_KEY_FILE %q: %w",
					t.CertFile, t.KeyFile, err,
				)
			}
			tlsConfig.Certificates = []tls.Certificate{cert}
		}
		opts.ConnectionOptions.TLS = tlsConfig
	}
	if t.apiKey != "" {
		opts.Credentials = client.NewAPIKeyStaticCredentials(t.apiKey)
	}
	return opts, nil
}
