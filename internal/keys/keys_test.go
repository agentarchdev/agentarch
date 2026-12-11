package keys

import "testing"

func TestCanonical(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "sk-abc123", want: "sk-abc123"},
		{in: "sk_usr_abc123", want: "sk-abc123"},
		{in: "sk_run_abc123", want: "sk-abc123"},
		{in: "sk_usr", want: "sk-"},
		{in: "not-a-key", want: "not-a-key"},
		{in: "", want: ""},
	}

	for _, tt := range tests {
		if got := Canonical(tt.in); got != tt.want {
			t.Errorf("Canonical(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestIsVirtual(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{in: "sk-abc123", want: true},
		{in: "sk_usr_abc123", want: true},
		{in: "sk_run_abc123", want: true},
		{in: "ask-me", want: false},
		{in: "", want: false},
	}

	for _, tt := range tests {
		if got := IsVirtual(tt.in); got != tt.want {
			t.Errorf("IsVirtual(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}
