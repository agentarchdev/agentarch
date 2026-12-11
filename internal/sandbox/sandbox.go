// Package sandbox models the runtime selector for agent execution.
package sandbox

import "fmt"

// Mode selects the Kubernetes runtime that hosts agent pods.
type Mode string

const (
	// Sandbox uses kubernetes-sigs/agent-sandbox and is the v1 default.
	Sandbox Mode = "sandbox"
	// Kagent uses kagent + Agent Substrate and requires Kubernetes 1.37+.
	Kagent Mode = "kagent"
)

// Parse validates a runtime.mode value.
func Parse(raw string) (Mode, error) {
	mode := Mode(raw)
	switch mode {
	case Sandbox, Kagent:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid runtime mode %q: want %q or %q", raw, Sandbox, Kagent)
	}
}
