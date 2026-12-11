// Package telemetry holds the OTLP scrubbing shared by platform services.
//
// Platform OTLP traverses the OpenTelemetry Collector before fan-out. This
// package implements the last line of defence: virtual keys are redacted from
// span attributes even if a service forgets to omit them.
package telemetry

import "regexp"

// Redacted replaces any virtual key found in telemetry.
const Redacted = "[REDACTED]"

// secretPattern matches canonical sk- keys and the legacy sk_usr / sk_run
// aliases. The word boundary keeps ordinary words such as "ask-me" intact.
var secretPattern = regexp.MustCompile(`\bsk[-_][A-Za-z0-9]+(?:[._-][A-Za-z0-9]+)*`)

// Scrub replaces virtual keys in s with Redacted.
func Scrub(s string) string {
	return secretPattern.ReplaceAllString(s, Redacted)
}
