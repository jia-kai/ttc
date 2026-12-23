// Package prompts exposes immutable LLM-facing text generated from prompt/ assets.
// Run make prompts after editing an asset; no prompt files are read at runtime.
package prompts

import "sort"

type toolPrompt struct {
	Description      string
	ChildDescription string
}

// ToolDescription returns the default (main) tool instructions. Missing assets
// indicate a build/programmer error; the generator also checks registry coverage.
func ToolDescription(name string) string {
	text, ok := toolPrompts[name]
	if !ok {
		panic("missing tool prompt: " + name)
	}
	return text.Description
}

// ChildToolDescription returns the coding child's variant or the registered
// description for shared tools, preserving any registration-time formatting.
func ChildToolDescription(name, registered string) string {
	if child := toolPrompts[name].ChildDescription; child != "" {
		return child
	}
	return registered
}

// ToolNames returns a sorted copy of the tools with generated instructions.
func ToolNames() []string {
	names := make([]string, 0, len(toolPrompts))
	for name := range toolPrompts {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
