package mathutil

import "testing"

func TestClamp(t *testing.T) {
	if got := Clamp(5, 1, 10); got != 5 {
		t.Fatalf("Clamp inside = %d", got)
	}
	if got := Clamp(-1, 1, 10); got != 1 {
		t.Fatalf("Clamp below = %d", got)
	}
	if got := Clamp(11, 1, 10); got != 10 {
		t.Fatalf("Clamp above = %d", got)
	}
}

func TestGcdPositive(t *testing.T) {
	if got := Gcd(12, 18); got != 6 {
		t.Fatalf("Gcd = %d", got)
	}
}

func TestIsPrime(t *testing.T) {
	if !IsPrime(7) {
		t.Fatal("7 should be prime")
	}
	if IsPrime(8) {
		t.Fatal("8 should not be prime")
	}
}

func TestMean(t *testing.T) {
	if got := Mean([]float64{1, 2, 3}); got != 2 {
		t.Fatalf("Mean = %v", got)
	}
}

func TestRange(t *testing.T) {
	got := Range(0, 5, 2)
	if len(got) != 3 || got[0] != 0 || got[2] != 4 {
		t.Fatalf("Range ascending = %v", got)
	}
	got = Range(5, 0, -2)
	if len(got) != 3 || got[0] != 5 || got[2] != 1 {
		t.Fatalf("Range descending = %v", got)
	}
	if got := Range(0, 5, 0); got != nil {
		t.Fatalf("Range zero step = %v", got)
	}
}
