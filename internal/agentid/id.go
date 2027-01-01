// Package agentid defines the public address space for named coding agents.
package agentid

import "regexp"

var child = regexp.MustCompile(`^sub:[a-zA-Z0-9_:-]{1,60}$`)

// Valid reports whether id is a subagent address, not the root or an aside.
func Valid(id string) bool { return child.MatchString(id) }

// Public maps the internal main actor to its public address.
func Public(actor string) string {
	if actor == "main" {
		return "root"
	}
	return actor
}
