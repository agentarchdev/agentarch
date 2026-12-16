package config

import (
	"fmt"
	"os"
	"strings"

	"github.com/agentarchdev/agentarch/internal/sandbox/k8s"
)

// SandboxInitImage returns SANDBOX_INIT_IMAGE, the egress-settle init
// container image. An unset or empty value keeps the default busybox pin.
// The image must be digest-pinned or tagged.
func SandboxInitImage() (string, error) {
	raw := strings.TrimSpace(os.Getenv("SANDBOX_INIT_IMAGE"))
	if raw == "" {
		return k8s.DefaultEgressSettleImage, nil
	}
	if err := k8s.ValidateInitImage(raw); err != nil {
		return "", fmt.Errorf("invalid SANDBOX_INIT_IMAGE %q: %w", raw, err)
	}
	return raw, nil
}
