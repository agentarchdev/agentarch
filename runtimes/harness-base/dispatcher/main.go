// Command agentarch-dispatcher is the ENTRYPOINT of the generic platform
// harness base image and of every runtime image built from it.
//
// One runtime image serves both coding and verification. The platform adapter
// sets AGENTARCH_RUNNER_ROLE to "coding" or "verify" and the dispatcher execs
// the matching wrapper. A missing or unknown role is refused rather than
// guessed, because running the wrong wrapper would either edit a checkout on a
// verify run or verify a coding run.
package main

import (
	"fmt"
	"os"
	"syscall"
)

const envRunnerRole = "AGENTARCH_RUNNER_ROLE"

// wrapperForRole maps the platform-selected role to the installed wrapper
// binary. Tests replace the map values to exercise dispatch without exec.
var wrapperForRole = map[string]string{
	"coding": "/usr/local/bin/agentarch-harness",
	"verify": "/usr/local/bin/agentarch-verify",
}

func resolveRole(get func(string) string) (string, error) {
	role := get(envRunnerRole)
	switch role {
	case "coding", "verify":
		return role, nil
	case "":
		return "", fmt.Errorf("%s is not set; the platform must select coding or verify", envRunnerRole)
	default:
		return "", fmt.Errorf("%s=%q is not a runner role; want coding or verify", envRunnerRole, role)
	}
}

func main() {
	role, err := resolveRole(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentarch-dispatcher:", err)
		os.Exit(2)
	}
	binary := wrapperForRole[role]
	if binary == "" {
		fmt.Fprintf(os.Stderr, "agentarch-dispatcher: no wrapper is installed for role %q\n", role)
		os.Exit(2)
	}
	argv := append([]string{binary}, os.Args[1:]...)
	if err := syscall.Exec(binary, argv, os.Environ()); err != nil {
		fmt.Fprintf(os.Stderr, "agentarch-dispatcher: exec %s: %v\n", binary, err)
		os.Exit(1)
	}
}
