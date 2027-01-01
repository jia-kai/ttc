package jobs

import "ttc/internal/managed"

func (m *Manager) scopeLocked(actor string) *managed.Scope {
	scope := m.scopes[actor]
	if scope == nil {
		scope = &managed.Scope{}
		m.scopes[actor] = scope
	}
	return scope
}

// BeginOwned opens a new assignment scope after its predecessor has been joined.
// The actor's assignment supervisor is deliberately outside this scope.
func (m *Manager) BeginOwned(actor string) {
	m.mu.Lock()
	m.scopes[actor] = &managed.Scope{}
	m.mu.Unlock()
}

// RegisterOwned admits non-job work (such as a timer) to the actor's scope.
// On rejection the caller must cancel and join outside its own locks.
func (m *Manager) RegisterOwned(actor string, cancel func(), done <-chan struct{}) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.closed && m.scopeLocked(actor).Register(cancel, done)
}

// ReleaseOwned releases registration after a resource's publication fence closes.
// Actor reuse is safe: completion channels identify registrations uniquely.
func (m *Manager) ReleaseOwned(actor string, done <-chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if scope := m.scopes[actor]; scope != nil {
		scope.Release(done)
	}
}

// RunningFinite returns one active finite job ID owned by actor, or the empty
// string. Assignment supervisors and language servers don't block completion.
func (m *Manager) RunningFinite(actor string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, j := range m.active {
		if j.view.Owner == actor && !agentJob(j.view.Kind) && j.view.Kind != "lsp" {
			return id
		}
	}
	return ""
}

// StopOwned cancels and joins managed work owned by exactly one actor. The
// assignment supervisor is not a scope member. Captures remain inspectable.
func (m *Manager) StopOwned(actor string) {
	m.mu.Lock()
	// Ensure even an empty actor scope is sealed against concurrent launches.
	scope := m.scopeLocked(actor)
	scope.Seal()
	m.mu.Unlock()
	scope.Cancel()
	scope.Join()
}
