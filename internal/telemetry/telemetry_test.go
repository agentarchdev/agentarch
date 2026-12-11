package telemetry

import "testing"

func TestScrub(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "canonical key",
			in:   "authorization: Bearer sk-local-abc123",
			want: "authorization: Bearer [REDACTED]",
		},
		{
			name: "legacy user alias",
			in:   "key=sk_usr_abc123",
			want: "key=[REDACTED]",
		},
		{
			name: "legacy run alias",
			in:   "key=sk_run_abc123",
			want: "key=[REDACTED]",
		},
		{
			name: "multiple keys",
			in:   "sk-one and sk_two",
			want: "[REDACTED] and [REDACTED]",
		},
		{
			name: "no key is unchanged",
			in:   "task completed in 3s",
			want: "task completed in 3s",
		},
		{
			name: "word containing sk- is unchanged",
			in:   "ask-me later",
			want: "ask-me later",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Scrub(tt.in); got != tt.want {
				t.Errorf("Scrub(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
