package session

import (
	"errors"
	"unicode/utf8"

	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
)

var errMainCompleted = errors.New("main turn has completed")

// Steer accepts a human instruction for the next settled main request boundary,
// resolving any dismissed question only after the instruction has been accepted.
// It creates no durable position or undo checkpoint until request admission.
func (r *Runtime) Steer(input contextbuild.Input) error {
	if err := validateHumanInput(input); err != nil {
		return err
	}
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	switch r.coordinator.mainAdmission {
	case mainPreparing:
		return errors.New("observed turn is still preparing; input was restored, not steered")
	case mainCompleted:
		return errMainCompleted
	case mainClosed:
		return errors.New("main turn is not accepting steering; input was not submitted")
	}
	r.mu.Lock()
	fatal := r.fatalCompaction
	r.mu.Unlock()
	if fatal != "" {
		return errors.New("session unusable after compaction; start or load another session")
	}
	if err := r.checkMainSteeringCapacityLocked(input); err != nil {
		return err
	}
	r.steers = append(r.steers, input)
	r.resolveDismissedQuestion()
	r.signalActorLocked("main")
	return nil
}

func validateHumanInput(input contextbuild.Input) error {
	if !utf8.ValidString(input.Text) || input.Text == "" && len(input.Attachments) == 0 {
		return errors.New("input requires a UTF-8 instruction or attachment")
	}
	for _, attachment := range input.Attachments {
		if !utf8.ValidString(attachment.Path) || attachment.File == nil && (!utf8.ValidString(attachment.Kind) || !utf8.ValidString(attachment.Text)) {
			return errors.New("attachment must contain valid UTF-8")
		}
	}
	return nil
}

// CancelSteer removes and returns the newest unadmitted steering input. Admission
// and cancellation share a gate: an already admitted instruction cannot be removed.
// It creates no history entry or undo checkpoint and leaves older steers intact.
func (r *Runtime) CancelSteer() (contextbuild.Input, error) {
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	if len(r.steers) == 0 {
		return contextbuild.Input{}, errors.New("no pending steering instruction to cancel")
	}
	last := len(r.steers) - 1
	input := r.steers[last]
	r.steers[last] = contextbuild.Input{}
	r.steers = r.steers[:last]
	return input, nil
}

// SteeringPreview returns the pending count and at most limit original texts,
// oldest first. It does not copy attachments or expand model-facing messages.
func (r *Runtime) SteeringPreview(limit int) (int, []string) {
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	texts := make([]string, min(max(0, limit), len(r.steers)))
	for i := range texts {
		texts[i] = r.steers[i].Text
	}
	return len(r.steers), texts
}

func (r *Runtime) steeringMessagesLocked() []llm.Message {
	messages := make([]llm.Message, len(r.steers))
	for i, input := range r.steers {
		messages[i] = input.Message()
		// Mark before estimation and compaction fit checks, not only when
		// history commits admission. Preserve the original input for cancellation.
		messages[i].InputSource = "steer"
	}
	return messages
}
