package credscan

import (
	"strings"
	"testing"
)

func TestRedactPrivateKeyAndCertificateBlocksIncludingTruncated(t *testing.T) {
	tests := []struct {
		name    string
		patch   string
		secrets []string
	}{
		{
			name:    "complete private key",
			patch:   "@@ -0,0 +1,3 @@\n+-----BEGIN RSA PRIVATE KEY-----\n+MIIEowIBAAKCAQEAsecretbody\n+-----END RSA PRIVATE KEY-----\n+after\n",
			secrets: []string{"BEGIN RSA PRIVATE KEY", "MIIEowIBAAKCAQEAsecretbody", "END RSA PRIVATE KEY"},
		},
		{
			name:    "complete certificate",
			patch:   "@@ -0,0 +1,3 @@\n+-----BEGIN CERTIFICATE-----\n+MIIDdzCCAl+gAwIBAgIEAgAAuT\n+-----END CERTIFICATE-----\n+after\n",
			secrets: []string{"BEGIN CERTIFICATE", "MIIDdzCCAl+gAwIBAgIEAgAAuT", "END CERTIFICATE"},
		},
		{
			name:    "partial private key without end",
			patch:   "@@ -0,0 +1,4 @@\n+-----BEGIN PRIVATE KEY-----\n+MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7\n+secretbodyline2\n",
			secrets: []string{"BEGIN PRIVATE KEY", "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7", "secretbodyline2"},
		},
		{
			name:    "partial certificate without end",
			patch:   "@@ -0,0 +1,3 @@\n+-----BEGIN CERTIFICATE-----\n+MIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBa\n+bodyline2\n",
			secrets: []string{"BEGIN CERTIFICATE", "MIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBa", "bodyline2"},
		},
		{
			name:    "header alone",
			patch:   "@@ -0,0 +1 @@\n+-----BEGIN OPENSSH PRIVATE KEY-----\n",
			secrets: []string{"BEGIN OPENSSH PRIVATE KEY"},
		},
		{
			name:    "certificate body fragment without header",
			patch:   "@@ -1,2 +1,2 @@\n+MIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBa\n+secondbodyline\n",
			secrets: []string{"MIIDdzCCAl+gAwIBAgIEAgAAuTANBgkqhkiG9w0BAQUFADBa"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Redact(tt.patch)
			if !strings.Contains(got, RedactedMarker) {
				t.Fatalf("Redact() = %q, want marker", got)
			}
			for _, secret := range tt.secrets {
				if strings.Contains(got, secret) {
					t.Fatalf("Redact() left %q in %q", secret, got)
				}
			}
		})
	}
}

func TestRedactLeavesOrdinaryTextAndDetectsCredentialShapes(t *testing.T) {
	plain := "@@ -1 +1 @@\n+func loadTokenizer() {}\n+https://github.com/agentarchdev/agentarch/issues/1\n"
	if got := Redact(plain); got != plain {
		t.Fatalf("Redact(plain) = %q, want unchanged", got)
	}
	if Contains(plain) {
		t.Fatal("Contains(plain) = true, want false")
	}
	shapes := []string{
		"ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"AKIAIOSFODNN7EXAMPLE",
		"Bearer abcdefghijklmnopqrstuvwxyz0123456789",
		"https://user:secret@example.invalid/repo.git",
		"-----BEGIN CERTIFICATE-----",
	}
	for _, shape := range shapes {
		if !Contains(shape) {
			t.Fatalf("Contains(%q) = false, want true", shape)
		}
		if strings.Contains(Redact(shape), shape) {
			t.Fatalf("Redact(%q) left the shape", shape)
		}
	}
}
