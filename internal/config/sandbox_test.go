package config

import (
	"strings"
	"testing"
)

func TestSandboxInitImage(t *testing.T) {
	const digest = "ghcr.io/agentarchdev/agentarch/egress-settle@sha256:" +
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tests := []struct {
		name    string
		env     string
		want    string
		wantErr bool
	}{
		{name: "unset keeps default", env: "", want: "busybox:1.36"},
		{name: "blank keeps default", env: "   ", want: "busybox:1.36"},
		{name: "tagged override", env: "registry.example:5000/busybox:1.37", want: "registry.example:5000/busybox:1.37"},
		{name: "digest pinned override", env: digest, want: digest},
		{name: "surrounding space is trimmed", env: " " + digest + " ", want: digest},
		{name: "bare name is rejected", env: "busybox", wantErr: true},
		{name: "short digest is rejected", env: "busybox@sha256:abcd", wantErr: true},
		{name: "non-sha256 digest is rejected", env: "busybox@sha512:" + strings.Repeat("a", 64), wantErr: true},
		{name: "whitespace inside is rejected", env: "busybox:1.36 bad", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SANDBOX_INIT_IMAGE", tt.env)
			got, err := SandboxInitImage()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("SandboxInitImage() with SANDBOX_INIT_IMAGE=%q = %q, want error", tt.env, got)
				}
				if !strings.Contains(err.Error(), "SANDBOX_INIT_IMAGE") {
					t.Fatalf("error %q does not name SANDBOX_INIT_IMAGE", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("SandboxInitImage() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("SandboxInitImage() = %q, want %q", got, tt.want)
			}
		})
	}
}
