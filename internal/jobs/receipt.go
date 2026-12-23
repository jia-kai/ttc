package jobs

// Receipt describes the output a successful delivery would acknowledge. It
// carries no page data and does not keep a job alive. Nil means no delivery.
type Receipt struct {
	id       string
	read     bool   // Explicit job_read, not a completion preview.
	sourceID string // Finished input of a newly created grep snapshot.
	answer   *string
}

// Receipt acknowledges any delivered page of a finished job. Reading a live
// job cannot acknowledge a completion that happens later, even during delivery.
func (read *ReadResult) Receipt() *Receipt {
	if read.Status == "running" {
		return nil
	}
	return &Receipt{id: read.JobID, read: true, sourceID: read.finishedSource}
}

// CompletionReceipt covers a terminal foreground result or completion notice.
// For a child, answer must be the delivered answer, not the full capture.
func CompletionReceipt(id, status string, truncated bool, answer *string) *Receipt {
	if id == "" || truncated || (status != "completed" && status != "failed" && status != "cancelled") {
		return nil
	}
	return &Receipt{id: id, answer: answer}
}

// coversCompletion checks a finished job without applying the delivery.
func (r *Receipt) coversCompletion(j *job) bool {
	if j.view.Kind == "subagent" {
		return r.answer != nil && j.answerComplete(*r.answer)
	}
	return j.result.completePreview
}

// Acknowledge applies a committed delivery. Read grants never confer control.
func (m *Manager) Acknowledge(actor string, r *Receipt) {
	if r == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.read {
		for _, id := range [...]string{r.id, r.sourceID} {
			if id == "" {
				continue
			}
			if j := m.jobs[id]; j != nil && j.view.Status != "running" && allowed(actor, j.view.Owner) {
				m.markReadLocked(j)
			}
		}
		return
	}
	j := m.jobs[r.id]
	if j == nil || j.result.read || !allowed(actor, j.view.Owner) {
		return
	}
	if j.view.Kind == "subagent" && j.view.Status == "running" {
		if r.answer != nil {
			text := *r.answer
			j.result.pendingAnswer = &text
		}
		return
	}
	if r.coversCompletion(j) {
		m.markReadLocked(j)
	}
}
