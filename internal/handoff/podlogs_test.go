package handoff

import (
	"errors"
	"strings"
	"testing"
)

func TestTailTextKeepsTheLastBytes(t *testing.T) {
	got, truncated, err := tailText(strings.NewReader("0123456789"), 4)
	if err != nil {
		t.Fatalf("tailText() unexpected error: %v", err)
	}
	if got != "6789" {
		t.Fatalf("tailText() = %q, want the last four bytes", got)
	}
	if !truncated {
		t.Fatal("tailText() truncated = false, want true")
	}
}

func TestTailTextKeepsAShortLogWhole(t *testing.T) {
	got, truncated, err := tailText(strings.NewReader("short"), 16)
	if err != nil {
		t.Fatalf("tailText() unexpected error: %v", err)
	}
	if got != "short" {
		t.Fatalf("tailText() = %q, want short", got)
	}
	if truncated {
		t.Fatal("tailText() truncated = true, want false")
	}
}

func TestHeadTextReturnsTheFirstBytesAndReportsMore(t *testing.T) {
	got, truncated, err := headText(strings.NewReader("0123456789"), 4)
	if err != nil {
		t.Fatalf("headText() unexpected error: %v", err)
	}
	if got != "0123" {
		t.Fatalf("headText() = %q, want the first four bytes", got)
	}
	if !truncated {
		t.Fatal("headText() truncated = false, want true")
	}
}

func TestHeadTextReturnsAShortLogWhole(t *testing.T) {
	got, truncated, err := headText(strings.NewReader("short"), 16)
	if err != nil {
		t.Fatalf("headText() unexpected error: %v", err)
	}
	if got != "short" {
		t.Fatalf("headText() = %q, want short", got)
	}
	if truncated {
		t.Fatal("headText() truncated = true, want false")
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("broken stream") }

func TestTailTextReportsAReadFailure(t *testing.T) {
	if _, _, err := tailText(failingReader{}, 16); err == nil {
		t.Fatal("tailText() error = nil, want the read failure")
	}
}

func TestHeadTextReportsAReadFailure(t *testing.T) {
	if _, _, err := headText(failingReader{}, 16); err == nil {
		t.Fatal("headText() error = nil, want the read failure")
	}
}

func TestPodLogsRequiresAClient(t *testing.T) {
	if _, err := (PodLogs{}).Tail(t.Context(), "run-1", MaxArtifactLogBytes); err == nil {
		t.Fatal("PodLogs.Tail() error = nil, want a configuration error")
	}
	if _, err := (PodLogs{}).Head(t.Context(), "run-1", MaxArtifactTraceBytes); err == nil {
		t.Fatal("PodLogs.Head() error = nil, want a configuration error")
	}
}
