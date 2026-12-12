package handoff

import (
	"errors"
	"strings"
	"testing"
)

func TestTailTextKeepsTheLastBytes(t *testing.T) {
	got, err := tailText(strings.NewReader("0123456789"), 4)
	if err != nil {
		t.Fatalf("tailText() unexpected error: %v", err)
	}
	if got != "6789" {
		t.Fatalf("tailText() = %q, want the last four bytes", got)
	}
}

func TestTailTextKeepsAShortLogWhole(t *testing.T) {
	got, err := tailText(strings.NewReader("short"), 16)
	if err != nil {
		t.Fatalf("tailText() unexpected error: %v", err)
	}
	if got != "short" {
		t.Fatalf("tailText() = %q, want short", got)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("broken stream") }

func TestTailTextReportsAReadFailure(t *testing.T) {
	if _, err := tailText(failingReader{}, 16); err == nil {
		t.Fatal("tailText() error = nil, want the read failure")
	}
}

func TestPodLogsRequiresAClient(t *testing.T) {
	if _, err := (PodLogs{}).Tail(t.Context(), "run-1", MaxArtifactLogBytes); err == nil {
		t.Fatal("PodLogs.Tail() error = nil, want a configuration error")
	}
}
