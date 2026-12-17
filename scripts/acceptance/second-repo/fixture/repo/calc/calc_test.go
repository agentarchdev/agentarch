package calc

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestAdd(t *testing.T) {
	cases := []struct {
		a, b, want int
	}{
		{1, 2, 3},
		{-1, 4, 3},
	}
	for _, tc := range cases {
		if diff := cmp.Diff(tc.want, Add(tc.a, tc.b)); diff != "" {
			t.Fatalf("Add(%d, %d) mismatch (-want +got):\n%s", tc.a, tc.b, diff)
		}
	}
}
