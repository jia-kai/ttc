package session

import (
	"context"
	"errors"
	"fmt"

	contextbuild "ttc/internal/context"
	"ttc/internal/llm"
)

const maxMainSteeringInputs = 128
const maxMainSteeringBytes = 1 << 20
const maxMainSteeringTokens = 16384

// Only a normal terminal decision permits a new prompt before private settlement.
// Distinguish it from a closed gate during preparation or interruption while
// holding the same lock as the steering attempt.
type mainAdmissionState uint8

const (
	mainClosed mainAdmissionState = iota
	mainPreparing
	mainAccepting
	mainCompleted
)

func (r *Runtime) openMainAdmission(ctx context.Context) {
	r.orderMu.Lock()
	r.coordinator.mainAdmission = mainClosed
	if ctx.Err() == nil {
		r.coordinator.mainAdmission = mainAccepting
	}
	r.orderMu.Unlock()
}
func (r *Runtime) sealMainAdmission() {
	r.orderMu.Lock()
	if r.coordinator.mainAdmission != mainCompleted {
		r.coordinator.mainAdmission = mainClosed
	}
	r.orderMu.Unlock()
}

// finishMainIfIdle arbitrates the final decision with steering admission. New
// notices after sealing remain pending for another turn; late human steering
// receives the completed result and is reclassified by the coordinator.
func (r *Runtime) finishMainIfIdle() bool {
	r.orderMu.Lock()
	defer r.orderMu.Unlock()
	if r.notifications.len() != 0 || len(r.steers) != 0 {
		return false
	}
	if r.coordinator.mainAdmission == mainAccepting {
		r.coordinator.mainAdmission = mainCompleted
	}
	return true
}

// checkMainSteeringCapacityLocked bounds retained human payloads, not historical
// context. Full request fit/compaction remains the admission engine's decision.
// The estimate scans at most 128 retained units, keeping accounting simple and
// correct across cancellation and admission.
func (r *Runtime) checkMainSteeringCapacityLocked(next contextbuild.Input) error {
	if len(r.steers) >= maxMainSteeringInputs {
		return errors.New("pending steering input count is full; input was not accepted")
	}
	bytes, tokens := 0, 0
	measure := func(input contextbuild.Input) error {
		bytes += len(input.Text) + len(input.Source)
		for _, a := range input.Attachments {
			bytes += len(a.Path) + len(a.Kind) + len(a.Text)
			if a.File != nil {
				bytes += len(a.File.Path) + len(a.File.SHA256) + len(a.File.MIMEType)
			}
		}
		if bytes > maxMainSteeringBytes {
			return fmt.Errorf("pending steering payload exceeds %d bytes; input was not accepted", maxMainSteeringBytes)
		}
		estimate := contextbuild.Tokens([]llm.Message{input.Message()})
		if estimate < 0 {
			return errors.New("pending steering input has invalid token metadata")
		}
		tokens += estimate
		return nil
	}
	for _, input := range r.steers {
		if err := measure(input); err != nil {
			return err
		}
	}
	if err := measure(next); err != nil {
		return err
	}
	budget := r.CurrentSelection().Model.Budget
	limit := min(maxMainSteeringTokens, max(1, budget.NextTurnInputReserve, budget.ContextLimit/4), max(1, budget.ContextLimit-budget.OutputAllowance-budget.EstimationMargin))
	if tokens > limit {
		return fmt.Errorf("pending steering exceeds its %d-token retained-input budget; input was not accepted", limit)
	}
	return nil
}
