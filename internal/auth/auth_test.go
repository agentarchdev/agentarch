package auth

import (
	"errors"
	"net/http/httptest"
	"testing"
)

func TestNewDevProductionGuard(t *testing.T) {
	tests := []struct {
		name    string
		token   string
		env     string
		wantErr bool
	}{
		{name: "no token in production is allowed", token: "", env: "production"},
		{name: "token in production is refused", token: "secret", env: "production", wantErr: true},
		{name: "token in production is refused case-insensitively", token: "secret", env: " Production ", wantErr: true},
		{name: "token in development is allowed", token: "secret", env: "development"},
		{name: "token in staging is allowed", token: "secret", env: "staging"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifier, err := NewDev(tt.token, tt.env)
			if tt.wantErr {
				if err == nil {
					t.Fatal("NewDev() succeeded, want error")
				}
				if verifier != nil {
					t.Fatal("NewDev() returned a verifier with an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("NewDev() unexpected error: %v", err)
			}
			if verifier == nil {
				t.Fatal("NewDev() returned a nil verifier")
			}
		})
	}
}

func TestDevVerifierVerify(t *testing.T) {
	verifier := NewInternal("correct-token")

	tests := []struct {
		name   string
		header string
		wantOK bool
	}{
		{name: "matching bearer token", header: "Bearer correct-token", wantOK: true},
		{name: "scheme is case-insensitive", header: "bearer correct-token", wantOK: true},
		{name: "missing header", header: ""},
		{name: "wrong token", header: "Bearer wrong-token"},
		{name: "wrong scheme", header: "Basic correct-token"},
		{name: "empty bearer token", header: "Bearer "},
		{name: "raw token without scheme", header: "correct-token"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			err := verifier.Verify(req)
			if tt.wantOK {
				if err != nil {
					t.Fatalf("Verify() = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("Verify() = %v, want ErrUnauthorized", err)
			}
		})
	}
}

func TestVerifierDisabledWithoutToken(t *testing.T) {
	verifier := NewInternal("")
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer anything")
	if err := verifier.Verify(req); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Verify() = %v, want ErrUnauthorized", err)
	}
}
