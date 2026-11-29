package bcnacceptance

import "strings"

// AllHarnessScenarios lists the canonical 9 live harness acceptance scenarios (matching 0.3).
var AllHarnessScenarios = []string{
	"mcp-once",
	"mcp-session",
	"mcp-always",
	"bcc",
	"full-access",
	"recovery",
	"refresh",
	"background",
	"startup-recovery",
}

// ParseCSVSet splits a comma/whitespace-separated list into a normalized lowercase set.
func ParseCSVSet(raw string) map[string]bool {
	out := map[string]bool{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	}) {
		s := strings.ToLower(strings.TrimSpace(part))
		if s != "" {
			out[s] = true
		}
	}
	return out
}

// FilterScenarios removes any scenario present in skip from base, preserving order.
func FilterScenarios(base []string, skip map[string]bool) []string {
	var out []string
	for _, s := range base {
		if !skip[strings.ToLower(strings.TrimSpace(s))] {
			out = append(out, s)
		}
	}
	return out
}
