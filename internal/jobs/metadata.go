package jobs

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"ttc/internal/agentid"
	"ttc/internal/prompts"
)

// ReferenceLabel returns a bounded launch identity, preferring an explicit label,
// then a normalized command preview, then the exact job ID. Unlike Label, it
// excludes generic display defaults so unlabeled jobs remain distinguishable.
func (s Snapshot) ReferenceLabel() string {
	if s.referenceLabel != "" {
		return s.referenceLabel
	}
	return s.ID
}

// Metadata is the output-free projection used by routine job lists and runtime
// snapshots. Command is included only by an explicitly detailed job list.
type Metadata struct {
	ID                    string      `json:"job_id"`
	Kind                  string      `json:"kind"`
	Owner                 string      `json:"owner_actor_id"`
	Label                 string      `json:"label,omitempty"`
	RecordDir             string      `json:"record_dir,omitempty"`
	RecordError           string      `json:"record_error,omitempty"`
	Status                string      `json:"status"`
	StartedAt             string      `json:"started_at"`
	FinishedAt            string      `json:"finished_at,omitempty"`
	ExitCode              *int        `json:"exit_code,omitempty"`
	Signal                string      `json:"signal,omitempty"`
	Background            bool        `json:"background,omitempty"`
	Promoted              bool        `json:"promoted,omitempty"`
	TimeoutSeconds        *float64    `json:"timeout_seconds,omitempty"`
	ForegroundWaitSeconds *float64    `json:"max_fg_wait_seconds,omitempty"`
	CancellationReason    string      `json:"cancellation_reason,omitempty"`
	Command               string      `json:"command,omitempty"`
	ReadOnly              bool        `json:"read_only,omitempty"` // Access is by grant, not ownership.
	Unread                bool        `json:"unread,omitempty"`    // Terminal result awaiting acknowledgement.
	Grep                  *GrepOrigin `json:"grep_origin,omitempty"`
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	return new(*p)
}

func (s *Snapshot) cloneMetadataPointers() {
	s.TimeoutSeconds = clonePtr(s.TimeoutSeconds)
	s.ForegroundWaitSeconds = clonePtr(s.ForegroundWaitSeconds)
	s.Grep = clonePtr(s.Grep)
	s.ExitCode = clonePtr(s.ExitCode)
}

// Metadata returns an output-free snapshot without the command. A subagent
// assignment is identified by its public owner ID rather than a display label.
func (s Snapshot) Metadata() Metadata {
	s.cloneMetadataPointers()
	if s.Kind == "subagent" {
		s.Label = ""
	}
	return Metadata{
		ID: s.ID, Kind: s.Kind, Owner: agentid.Public(s.Owner), Label: s.Label,
		RecordDir: s.RecordDir, RecordError: s.RecordError,
		Status: s.Status, StartedAt: s.StartedAt, FinishedAt: s.FinishedAt,
		ExitCode: s.ExitCode, Signal: s.Signal, Grep: s.Grep,
		Background: s.Background, Promoted: s.Promoted,
		TimeoutSeconds: s.TimeoutSeconds, ForegroundWaitSeconds: s.ForegroundWaitSeconds,
		CancellationReason: s.CancellationReason,
	}
}

// compactLabel replaces controls with spaces, normalizes whitespace, and bounds
// labels to 80 Unicode code points so terminal display cannot execute escapes.
func compactLabel(label, fallback string) string {
	label = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, label)
	label = strings.Join(strings.Fields(label), " ")
	if label == "" {
		label = fallback
	}
	runes := []rune(label)
	if len(runes) > 80 {
		label = string(runes[:79]) + "…"
	}
	return label
}

// ListStates returns the state filters accepted by job_list.
func ListStates() []string { return []string{"running", "unread", "all"} }

// ListOptions selects readable jobs. The zero value lists all running jobs.
type ListOptions struct {
	IDs     map[string]struct{} // Nil selects all readable jobs matching the filters.
	Kind    string              // Empty matches every kind.
	State   string              // Defaults to running, or all when IDs are supplied.
	Details bool                // Include commands for all readable jobs.
}

// EffectiveState applies the same defaults to job and child listings.
func (opts ListOptions) EffectiveState() string {
	if opts.State != "" {
		return opts.State
	}
	if opts.IDs != nil {
		return "all"
	}
	return "running"
}

// ListMetadata returns output-free metadata, newest state change first with
// ascending ID breaking ties. Select list snapshots by explicit ID or kind.
// Every explicit ID must be readable, even when excluded by a filter.
func (m *Manager) ListMetadata(owner string, opts ListOptions) ([]Metadata, error) {
	state := opts.EffectiveState()
	if !slices.Contains(ListStates(), state) {
		return nil, errors.New(prompts.ToolJobListState)
	}
	type entry struct {
		metadata Metadata
		changed  time.Time
	}
	var entries []entry
	add := func(j *job) {
		if opts.Kind != "" && j.view.Kind != opts.Kind {
			return
		}
		running := j.view.Status == "running"
		unread := !running && !j.result.read
		if state == "running" && !running || state == "unread" && !unread {
			return
		}
		v := j.view.Metadata()
		v.Unread = unread
		v.ReadOnly = !allowed(owner, j.view.Owner)
		if opts.Details {
			v.Command = j.view.command
		}
		changed := j.startedAt
		if !running && !j.finishedAt.IsZero() {
			changed = j.finishedAt
		}
		entries = append(entries, entry{metadata: v, changed: changed})
	}
	var missing unavailableIDs
	m.mu.Lock()
	if opts.IDs == nil {
		inventory := m.active
		if state != "running" {
			inventory = m.jobs
		}
		for _, j := range inventory {
			if (j.view.Kind != "list" || opts.Kind == "list") && m.canReadLocked(owner, j) {
				add(j)
			}
		}
	} else {
		for id := range opts.IDs {
			j := m.jobs[id]
			if j == nil || !m.canReadLocked(owner, j) {
				missing.add(m, owner, id)
				continue
			}
			add(j)
		}
	}
	m.mu.Unlock()
	if err := missing.err(); err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool {
		if order := entries[i].changed.Compare(entries[j].changed); order != 0 {
			return order > 0
		}
		return entries[i].metadata.ID < entries[j].metadata.ID
	})
	out := make([]Metadata, len(entries))
	for i := range entries {
		out[i] = entries[i].metadata
	}
	return out, nil
}

// ListPage contains every running match and at most 64 finished matches.
// On overflow ListJobID names the full frozen listing, including the inline rows.
type ListPage struct {
	Jobs                     []Metadata
	OmittedCount             int
	ListJobID                string
	omittedUnreadAssignments map[string]struct{}
}

// HasUnreadAssignment checks the latest job ID of a child against the same
// frozen listing, even when its assignment fell outside the inline page.
func (p ListPage) HasUnreadAssignment(id string) bool {
	if _, ok := p.omittedUnreadAssignments[id]; ok {
		return true
	}
	for i := range p.Jobs {
		if p.Jobs[i].ID == id {
			return p.Jobs[i].Kind == "subagent" && p.Jobs[i].Unread
		}
	}
	return false
}

// ListJobs limits the inline result by finish time, preserving scheduler order.
func (m *Manager) ListJobs(ctx context.Context, owner string, opts ListOptions) (ListPage, error) {
	const maxInlineFinished = 64
	all, err := m.ListMetadata(owner, opts)
	if err != nil {
		return ListPage{}, err
	}
	page := ListPage{Jobs: all}
	if len(all) <= maxInlineFinished {
		return page, nil
	}
	remaining := maxInlineFinished
	for i := range all {
		if all[i].Status == "running" {
			continue
		}
		if remaining > 0 {
			remaining--
			continue
		}
		id, err := m.listSnapshot(ctx, owner, all)
		if err != nil {
			return ListPage{}, err
		}
		// The first omitted job may precede older, still-running matches.
		inline := make([]Metadata, i)
		copy(inline, all[:i])
		for k := i; k < len(all); k++ {
			if all[k].Status == "running" {
				inline = append(inline, all[k])
			} else if all[k].Kind == "subagent" && all[k].Unread {
				if page.omittedUnreadAssignments == nil {
					page.omittedUnreadAssignments = make(map[string]struct{})
				}
				page.omittedUnreadAssignments[all[k].ID] = struct{}{}
			}
		}
		page.Jobs, page.OmittedCount, page.ListJobID = inline, len(all)-len(inline), id
		break
	}
	return page, nil
}
