package history

import "ttc/internal/llm"

// ToolExecution identifies an admitted tool intent and the model capabilities
// frozen at its owning request. EntryID is the latest physical intent copy,
// including archived sessions; call IDs are globally unique.
type ToolExecution struct {
	EntryID   int64
	RequestID int64
	Selection llm.Selection
}
