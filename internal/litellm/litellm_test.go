package litellm

import (
	"context"
	"errors"
	"testing"
)

func TestStub(t *testing.T) {
	var client Client = Stub{}
	ctx := context.Background()

	if _, err := client.Generate(ctx, GenerateRequest{Alias: "run-1"}); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("Generate error = %v, want ErrNotImplemented", err)
	}
	if _, err := client.Info(ctx, "sk-test"); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("Info error = %v, want ErrNotImplemented", err)
	}
	if err := client.Delete(ctx, "sk-test"); !errors.Is(err, ErrNotImplemented) {
		t.Errorf("Delete error = %v, want ErrNotImplemented", err)
	}
}
