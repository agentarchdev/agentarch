// Package config reads platform configuration from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
)

// DefaultControlPlanePort is the control-plane HTTP port when PORT is unset.
const DefaultControlPlanePort = 8080

// DefaultMetaAgentPort is the meta-agent HTTP port when PORT is unset.
const DefaultMetaAgentPort = 8081

// Port returns the HTTP port from PORT, or def when PORT is unset or empty.
// It rejects values that are not a usable TCP port.
func Port(def int) (int, error) {
	raw := os.Getenv("PORT")
	if raw == "" {
		return def, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid PORT %q: must be an integer between 1 and 65535", raw)
	}
	return port, nil
}
